# j-cicd

A self-hosted CI/CD pipeline tool, written in Go, meant to run on any machine
(VPS, homelab box, laptop, etc). It builds a given project, runs its tests,
and pushes the resulting artifact (likely a container image) to a registry
that a target VPS can then pull from to deploy.

## Goals

- **Portable runner**: single Go binary, no heavyweight CI server required.
- **Pipeline**: clone/checkout -> build -> test -> package -> push to image
  registry.
- **Deploy-side helper**: a small companion program (`j-cicd-agent`) that
  runs on the VPS and, when the build host tells it to over SSH, pulls the
  new images and redeploys them, rolling back if they come up unhealthy.
- **Stretch goal**: on pipeline failure, automatically spin up an agent to
  investigate the failure and report findings/next steps back to the user
  (e.g. via Slack, email, or similar).

## Status

Basic CI/CD runner works end to end: `j-cicd run` loads a project's
`.cicd.yaml`, runs its shell steps in order, and builds (and optionally
pushes) a Docker image per entry in `images:` via the `docker` CLI. A
project can have multiple `images:` entries (e.g. separate frontend/backend
services, each with their own Dockerfile) — `j-cicd init` auto-detects these
by scanning for Dockerfiles rather than assuming a single one at the repo
root. Every command runs under a cancellable context with a timeout, and
images are tagged with the commit they were built from as well as `latest`.

j-cicd is also a central manager for every project it builds: projects are
registered once (`j-cicd add`) and then run by name from anywhere, every
run is recorded with its outcome and full output, and bare `j-cicd` opens
an interactive dashboard to pick a project, start or cancel a run, and
browse history and logs (live while a run is going).

Deploy works too: if `.cicd.yaml` has a `deploy:` section, the run's last
stage runs `ssh <host> j-cicd-agent deploy <project> <repo:<commit>>...`.
The agent on the VPS pulls that per-commit tag, pins it to the digest it
resolved to, recreates only the compose services whose digest changed,
waits for their healthchecks, and rolls back to the last healthy release
on failure; its exit status passes or fails the run. An optional
`pre_deploy` command in the agent's config (e.g. a database backup) runs
before any container changes, and an optional `pre_swap` command (e.g.
database migrations) then runs once inside one service's *new* image via
`docker compose run`; a failure or timeout of either aborts the deploy with
nothing changed. Projects that ship binaries instead of images (a CLI,
a systemd service) list them under `artifacts:`; the deploy sends the files
by sha256 and the agent installs them atomically, restarts their unit,
waits for it to stay up, runs a check, and rolls back the same way — on
the VPS over ssh, or on this machine with `deploy.local` (j-cicd installs
itself into `~/.local/bin` this way). `j-cicd rollback <name>` (or `R` in the
dashboard) reverts the last deploy by hand — images or files, never the
database — and is recorded in history as a `rollback` run. See [AGENT.md](AGENT.md) for the
design and VPS setup, and [docs/adr/](docs/adr/) for design decisions
(ADR 0001: the deploy state machine). Not yet implemented: the stretch-goal
failure-investigation agent.

j-cicd is project-agnostic by design: it takes a project directory and that
project's own `.cicd.yaml` as input. `simpletrack` is just the first project
pointed at it — nothing in the tool assumes a specific project, and running
it against a second or third project just means writing another config.

## Config format (`.cicd.yaml`, lives in the target project's repo)

```yaml
name: my-project       # required
branch: main           # optional release branch: build its latest commit, not the working tree
remote: origin         # optional, with branch: the remote to build it from (default: the one it tracks; none = local)
timeout: 30m            # optional, default time limit per step/docker command
steps:                 # optional list of shell commands, run in order
  - name: build
    run: go build ./...
  - name: test
    run: go test ./...
    dir: subdir         # optional, relative to the project dir
    timeout: 10m        # optional, overrides the top-level timeout
images:                 # optional list — omit if there's no docker stage
  - name: backend        # optional, just a label for logs
    repository: ghcr.io/owner/my-project-backend
    dockerfile: backend/Dockerfile   # default: Dockerfile
    context: backend                 # default: .
    tags: [latest]                   # default: [latest, <git revision>]
  - name: frontend
    repository: ghcr.io/owner/my-project-frontend
    dockerfile: frontend/Dockerfile
    context: frontend
```

Each entry in `images:` is built and (optionally) pushed independently, so
multi-service projects just list one entry per service/Dockerfile.

A project that ships files rather than images lists them as `artifacts:`
(what its steps leave behind):

```yaml
artifacts:
  - name: mini-bot          # what the agent's config calls it (files: name)
    path: dist/mini-bot     # relative to the project dir
```

After the steps each must exist (a missing one fails the run by name); its
sha256 identifies the release the way a digest does an image, and is
recorded in the run (`artifacts` in `--json`). A deploy of artifacts
sends them in the request bundle on the agent's stdin (see AGENT.md,
"Protocol"), each declared by sha256; the agent refuses any file that
doesn't hash to its ref.
A deploy sends images or artifacts, never both: with both in the config,
`deploy.images` or `deploy.artifacts` says which. Build-only runs
(`--no-push`, `b`) still build and hash them, but don't deploy.

An optional `deploy:` section hands the pushed images to the VPS:

```yaml
deploy:
  host: deploy@vps.example.com   # ssh destination or ~/.ssh/config alias
  # local: true                  # instead of host: run the agent on this machine (sh -c, no ssh)
  command: j-cicd-agent          # optional: how to invoke the agent remotely
  project: my-project            # optional, default name: — the project in the agent's config
  images: [backend]              # optional, default all images: entries (by name)
  # artifacts: [mini-bot]        # optional, the same for artifacts: entries
  timeout: 10m                   # optional, default the top-level timeout
  compose_file: deploy/compose.yaml   # optional: sent with the deploy
  verify:                        # optional: checks of the live site after the deploy
    - url: https://app.example.com/version.json
      expect_body_contains: "{{revision}}"   # default: any body
      expect_status: 200                      # default 200
      timeout: 2m                             # keep retrying this long (default 2m; 0 = once)
```

**Post-deploy verify.** The agent only knows the containers are healthy;
`verify:` asks the public site (from the build host, the way users reach it)
whether it's serving this release. After a successful deploy each check
GETs its URL (with a cache-busting query parameter and `Cache-Control:
no-cache`), retrying every 3s until the status and body match or its
timeout passes. `{{revision}}` in the url or body is the deployed
revision. A failure fails the run (recorded with `deployed: true`, since
the release *is* running) and the error names `j-cicd rollback <name>`; it
never rolls back by itself. Each passed check is reported with how many attempts and seconds it took
(the log, the concise output, and `verified` in the run's JSON). It doesn't run without a deploy (`--no-push`,
`--no-deploy`). The app must expose its commit somewhere for this to be
useful: every step and docker command gets `J_CICD_REVISION` in its
environment (the same revision the images are tagged with), so a step like
`echo "{\"commit\":\"$J_CICD_REVISION\"}" > public/version.json` before the
image build is enough. The path should be served with `Cache-Control:
no-store` so a cache can't answer for it.

Deploy sends each image's per-commit tag (`repo:<revision>`), never
`latest`; the agent turns it into a digest (`repo@sha256:...`, the
registry's content hash, which can't be moved the way a tag can) and runs
and records that. It runs only when the images were pushed in this run,
and is refused **before anything builds** if there's no per-commit tag
(not a git repo, or explicit `tags:` without the revision) or if the tree
is dirty — `--deploy-dirty` overrides the latter. Which compose service and image variable each
repository maps to lives in the agent's own config on the VPS, next to the
compose file — not here.

The config is validated strictly, because it decides what gets published to
a registry:

- **Unknown keys are an error.** A typo like `dockerFile:` or `tag:` would
  otherwise be dropped silently and the build would quietly use defaults.
- **A step must have a `run:`.** An empty one would run as `sh -c ""` and
  exit 0, which makes "no test ran" look like "tests passed".
- **Two images may not push the same `repository:tag`.** Otherwise both get
  built, both get pushed, the registry keeps only the last, and a VPS
  pulling that tag gets whichever happened to sort last.

**Tags.** When an image declares no `tags:`, it gets `latest` plus the short
git revision of the project dir (e.g. `[latest, 7fc0b4b12345]`), so every
build leaves behind an immutable handle to roll back to or to map a running
container to a commit. A tree with uncommitted changes is tagged
`<rev>-dirty`, since j-cicd builds what's on disk rather than what's
committed. Declaring `tags:` explicitly overrides all of this.

**Release remote.** With `branch:`, a run first does
`git fetch <remote> <branch>` and builds `<remote>/<branch>`, so a PR merged
on the remote ships without anyone pulling; the local branch and checkout
are never touched. The remote is `remote:` if set, else the one the local
branch tracks (`branch.<name>.remote`), so the default release is what was
merged, not what a laptop happens to hold. `remote: none`, or a branch that
tracks nothing, builds the local branch instead. A failed fetch (2 minute limit, no credential prompts)
fails the run rather than building something stale. Local commits missing
from the remote are a warning, being behind isn't. `--plan` fetches too, so
the plan names the commit a run would build. `run --commit <rev>` pins a
release run to one commit of the branch's history (what `--plan` printed),
so a run can't build something other than what was reviewed; a commit
outside the history is refused.

**Release branch.** With `branch:` set, a run never builds the project
directory as it is on disk. It resolves the branch (the remote's copy,
see **Release remote**, or the local one) to its latest commit, checks that commit out as a detached `git worktree` at
`<state root>/snapshots/<project>`, runs everything (steps, builds, push,
deploy) there with the config *committed on that branch*, and removes the
worktree afterwards. So the checked-out branch and uncommitted changes in
the project dir never block a release and never leak into one; the
revision is always the branch's clean commit, so deploys work without
`--deploy-dirty`. Build-only runs (`--no-push`, `b` in the dashboard)
build the branch too. A snapshot holds only what's committed — no
`node_modules`, `.env` or build output — so the steps must install what
they need. When the branch tracks a remote, what ships is what was pushed
or merged there; with `remote: none` or no upstream, committing locally is
enough. A missing branch, a project dir outside git, or a
branch with no committed `.cicd.yaml` fails the run with a message saying
which. Without `branch:`, the directory is built as before.

**Docker check.** A run with any `images:` first runs `docker version`,
before any step, so an unusable Docker fails the run in a second with a
one-line reason and fix as the run's error (shown in `history` and the
dashboard), not as a failed `docker build` after the steps. On failure it
probes the local socket to say which problem it is: CLI not installed,
daemon not running, user not in the socket's group, or in the group but
the session predates it (needs a reboot). A daemon that's simply stopped
is started with `systemctl start --no-ask-password docker` (Linux only);
when that needs a password, the error says to run
`sudo systemctl enable --now docker`. Remote or non-default docker
contexts get the generic message.

**Timeouts.** Each step and each docker command runs under a deadline:
`timeout:` on the step, else `timeout:` at the top level, else the runner's
built-in default (`pipeline.DefaultTimeout`, 60m). `timeout: 0` means no
limit. Steps run in their own process group, so a timeout (or Ctrl-C) kills
the whole step, not just the `sh -c` wrapper around it.

Registry auth is whatever `docker login` already has configured on the
host — j-cicd just shells out to `docker build`/`docker push`, it doesn't
manage credentials itself. ghcr.io (GitHub Container Registry) works fine
this way; see the project owner's own notes for the one-time
`docker login ghcr.io` setup.

`j-cicd init` scans the project directory for Dockerfiles (skipping
`node_modules`/`vendor`/`dist`/`build`/dotfiles, up to 4 levels deep, and
ignoring non-buildable `Dockerfile.*` files like `Dockerfile.md` or editor
backups) and generates one `images:` entry per Dockerfile found. The service
label comes from the Dockerfile's whole relative path plus any
`Dockerfile.<variant>` suffix (`services/api/Dockerfile` ->
`services-api`, `Dockerfile.dev` -> `dev`), so no two entries can collapse
onto the same generated `repository:`. If the project's git `origin` remote
points at GitHub, the generated `repository:` defaults to
`ghcr.io/<owner>/<project>-<service>`; otherwise it falls back to a
`registry.example.com/...` placeholder that needs editing by hand. Generated
configs deliberately omit `tags:` so each run applies the tag defaults above.

## Building

Plain Go, no other build tooling (Fedora is the primary dev machine; Go and
Docker come from the system packages):

- `go build -o bin/ ./cmd/...` — build `bin/j-cicd` and `bin/j-cicd-agent`.
- `GOBIN=~/.local/bin go install ./cmd/...` — install both onto `PATH`.
  Plain `go install` puts them in `~/go/bin`, which isn't on `PATH` by
  default on Fedora; `~/.local/bin` is. Re-run after pulling changes.
- `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/j-cicd-agent-linux-amd64 ./cmd/j-cicd-agent`
  — a static agent binary to copy to the VPS.
- `gofmt -l . && go vet ./... && go test ./...` — the checks.

`version` prints `-X main.version=...` if set via `-ldflags`, otherwise the
git revision Go stamps into the binary (`-dirty` for uncommitted changes),
otherwise `dev`. Go only stamps that from a regular checkout — builds from a
`git worktree` report `dev`.

## CLI

- `j-cicd` — at a terminal, opens the dashboard (same as `j-cicd ui`);
  otherwise prints usage.
- `j-cicd add [project-dir] [--name n] [--config path]` — register a
  project. The config must load; the name defaults to the config's `name:`.
- `j-cicd remove <name>` — unregister (history and files are kept).
- `j-cicd list [--json]` — projects with their latest result.
- `j-cicd run [name|project-dir] [--config path] [--no-push] [--no-deploy]
  [--deploy-dirty] [--commit rev] [--plan] [--json] [-v|--verbose] [--quiet]` —
  run a pipeline. A bare word that names a registered project runs it;
  anything path-like is a directory as before. A registered directory is
  recorded under its registered name. See **Output and agents** below for
  `--plan`, `--json`, `-v` and `--quiet`.
- `j-cicd deploy [name|project-dir] [run's flags]` — `run --plan` and
  `run --commit <planned rev>` in one call: resolves the plan once, prints
  its key lines to stderr, then runs pinned to that commit (only with
  `branch:`; without it the run builds the working tree as it is then).
  Refuses `--plan`, `--commit`, `--no-push` and `--no-deploy`; a project
  without `deploy:` is a usage error, and plan problems are `error_kind:
  "refused"` with exit 1.
- `j-cicd check [name|project-dir] [--ref commit-ish] [--config path] [--json]
  [--brief] [-v] [--quiet]` — run only the `steps:` (no docker check, images,
  artifacts or deploy), so "will this pass?" reads the same config as the
  pipeline. Without `--ref` it checks the directory as on disk, under the
  project lock; with it, a clean throwaway worktree of that commit with the
  config committed there (no lock), so a feature branch can be checked while
  `branch:` names the release branch. Recorded as a run of kind `check`
  (`manager.Check`, `pipeline.Options.StepsOnly`); checks don't count as a
  project's latest run (`list`, dashboard, `logs <name>`, `history` unless
  `--checks`, busy detection) and are pruned apart from the other runs (10
  kept).
- `j-cicd merge [name|project-dir] <pr> [--plan] [--method merge|squash|rebase]
  [--deploy] [--deploy-dirty] [--config path] [--json] [--brief] [-v]
  [--quiet]` — merge a GitHub pull request only if the project's steps pass
  on what the merge would produce. Reads the PR through `gh` (its own login)
  and refuses (`error_kind: "refused"`, no run recorded) a closed, merged,
  draft, conflicting or fork PR (its steps would run outside code here), or
  one whose base isn't the config's `branch:` (else the repository's
  default branch). `--plan` reports the PR, base commit, whether it merges
  cleanly (`git merge-tree --write-tree`) and the merged config's steps, with
  refusals as `problems` (exit 1), and runs nothing (`manager.PlanMerge`).
  Otherwise fetches the base branch and `refs/pull/<n>/head` from the
  project's GitHub remote (`remote:`, else the one `branch:` tracks, else
  `origin`; the head goes to `refs/j-cicd/pull/<n>`, deleted afterwards),
  merges them in a throwaway worktree (stage `merge trial`), runs the
  `steps:` of the merged tree's config (none fails the trial: nothing
  would be tested; the repo's git hooks don't run on the trial merge), and,
  if they pass and the base
  branch is still at the tested commit (`git ls-remote`), runs `gh pr merge
  --match-head-commit <tested head>` (stage `merge github`) and reads the PR
  back to confirm it's `MERGED` (auto-merge or a merge queue leaving it open
  fails the run). The project directory and local branches are never
  touched; there is no lock, like `check --ref`. Recorded as a run of kind
  `merge` with a `pr` object; merges, like checks, are side runs
  (`store.SideRun`): not a project's latest run, not busy, pruned with
  checks, but shown in `history`. `--deploy` (needs `branch:`, `deploy:`
  and a release branch fetched from the merge remote, checked before
  merging by `manager.CheckMergeDeploy`) then does `deploy` pinned to the merge
  commit, and stdout carries the deploy's result. Code:
  `internal/manager/merge.go`, `mergeplan.go`, `internal/github/`.
- `--brief` (`run`, `deploy`, `rollback`, `check`, `merge`) — stdout is one line on
  success (`ok <project> <rev> deployed verified 43s`) and, on failure, only a
  failure object (`status`, `id`, `failure`, `exit_code`, `next`, no stages).
  Errors before a run is recorded are the usual `--json` error object.
- `j-cicd history [name] [-n count | --limit count | --last] [--json]` —
  recorded runs, newest first.
- `j-cicd logs <run-id|name> [-f] [--tail N] [--stage s] [--grep re [-C N]]
  [--plain|--raw]` — a run's output (a name means its latest run); `-f`
  follows it until it finishes (raw), `--tail N` prints only the last N
  lines. The log has a `== stage <text> ==` marker where each stage starts;
  `--stage` prints one stage by name or by kind and name (`test`,
  `step test`, `build app`, `verify https://…`; a name must match exactly),
  `--grep` filters lines with `-C` context. Off a terminal (or with
  `--plain`) colour codes and progress-bar redraws are stripped; `--raw`
  prints the recorded bytes.
- `j-cicd cancel <run-id|name>` — stop a run in progress.
- `j-cicd rollback [name|project-dir] [--config path] [--json] [-v] [--quiet]` — revert
  the last deploy on the VPS via `j-cicd-agent rollback` over ssh, using
  the config's `deploy:` section. Recorded as a run of kind `rollback`.
- `j-cicd init [project-dir] [--name n] [--force]` — scaffold a starter
  `.cicd.yaml`.
- `j-cicd guide [--short]` — print the operating guide (`--short`: only the
  "Short version" section at its top) for AI agents using j-cicd
  (`internal/guide/agent.md`, embedded in the binary so it always matches the
  installed version). Project CLAUDE.md files should point agents here rather
  than restate how j-cicd works.
- `j-cicd version`
- `j-cicd-agent deploy <project> <repo:tag|repo@sha256:...>... [--config path]` — on
  the VPS: deploy, health-check, roll back on failure. Normally run by
  `j-cicd run` over ssh rather than by hand.
- `j-cicd-agent deploy <project> <name@sha256:...>...` — the same for a
  files project, from releases already in the agent's store.
- `j-cicd-agent request` — what j-cicd runs for every deploy and rollback:
  a protocol bundle on stdin, one JSON Result on stdout
  (`internal/protocol`, AGENT.md "Protocol").
- `j-cicd-agent hello <project>` — the protocol handshake a deploying run
  makes in its preflight; `j-cicd-agent cancel <project> <request-id>` —
  stop a request in progress, which rolls it back.
- `j-cicd-agent rollback <project> [--config path]` — put the services the
  last successful deploy changed back on their previous release (pull,
  `pre_deploy`, up, health check). Running it again undoes it.
- `j-cicd-agent status [project] [--config path]` — what's deployed, what it
  rolls back to, and how the last deploy went.
- `j-cicd-agent version`

The agent's config is `--config`, else `$J_CICD_AGENT_CONFIG`, else
`/etc/j-cicd-agent.yaml`.

Flags work on either side of positional arguments. Unknown flags and stray
positional arguments are errors rather than being ignored. Exit codes: 0 ok,
1 pipeline failed, 2 usage error, 3 config could not be loaded — the same
for both binaries. Help (`help`, `help <command>`, `<command> -h`) is
generated from the command table, grouped (Release, Projects, Runs, Setup),
and goes to stdout with exit 0; an unknown command is a one-line usage error
with a did-you-mean.

## Output and agents

j-cicd is used by people at a terminal and by scripts and AI agents, so
output depends on who is reading:

- **At a terminal** (stderr is a TTY), `run` streams everything as it
  happens, as before.
- **Anywhere else** (a pipe, a script, an agent) it prints a concise
  account to stderr: `run <id> started`, one `• step <name>` /
  `• building image <x>` / `• pushing image <x>` / `• deploying to <host>`
  line per stage, any warnings, and, if the run fails, the last 40 lines of
  the *failing stage's* output. The full output is always recorded;
  `j-cicd logs <id>` (or `--tail N`) gets it.
- `-v`/`--verbose` forces the full stream; `--quiet` prints only the final
  status line. `--json` implies the concise form unless `-v` is given.
- A final stderr line gives the run id, commit, status, duration, the
  registry digest of each pushed image and where it was deployed. A failed
  run adds `failure: kind=step stage=test exit=3` (kind, stage, exit status,
  `timed_out=true` — whichever apply). Off a terminal stderr carries no
  timestamps (the run log keeps them).
- **Failures are structured.** Every run records `stages` (name, kind,
  status ok|failed|running — saved as each stage starts, so `running`
  shows only for a run still going or killed — seconds, `exit_code` of a failing command,
  `timed_out`) and, if it didn't succeed, a `failure`: `kind` (a stage kind —
  step, build, push, artifacts, deploy, verify, docker-check, preflight,
  rollback, merge — or config, cancelled, run), `stage`, `exit_code`, `timed_out`,
  `message` (the same text as `error`) and `tail`, the failing stage's last
  40 lines cleaned of ANSI codes and progress-bar redraws (for a verify
  failure, the check's attempts, which no command printed). A stage with no
  name of its own (docker-check, preflight, artifacts) uses its kind, and
  its log marker is just `== stage artifacts ==`; `next` always gives the
  unambiguous `--stage 'step test'` form. All of it is in
  `run.json`, so it survives the process and appears in `history --json`.
  Code: `pipeline.StageError`/`StageTracker` (`internal/pipeline/stage.go`),
  `failureOf` in `internal/manager/record.go`, cleaning in
  `internal/runlog/clean.go`, the JSON objects in `internal/report`.
- **`--json`** (`run`, `rollback`, `list`, `history`) prints machine-readable
  results on stdout — for `run` one object with `id`, `status`, `error`,
  `revision`, `images` (name, repository, tags, `digest`), `deployed`,
  `deploy_host`, `stages`, `failure`, `duration_seconds`, `exit_code` (the
  status j-cicd returns) and, if it didn't succeed, `next` (runnable
  commands: the failing stage's log, a rollback when something is already
  deployed) — even when the run failed. When no run was recorded (unknown
  project, bad flag, busy project, config that won't load) it is still one
  object, `{"status":"error","error_kind":"usage|config|not_found|busy|refused|
  internal","error":...,"exit_code":N,"next":[...]}`; `--plan` errors too.
  Stdout carries only data; prose and progress always go to stderr.
- **Exit status**: 0 ok, 1 failed or cancelled, 2 usage, 3 config. It is
  j-cicd's own only if it isn't piped (`| tail` replaces it with tail's;
  use `set -o pipefail` or `--json`).
- **`run --plan`** works out what a run would do — the commit, steps,
  images with tags, deploy host and refs, warnings — without running a
  step, building, pushing, deploying or recording a run (`--json` too). It
  checks out a release branch into a throwaway worktree to read the config
  and compose file as committed. A run that would be refused (dirty tree,
  no per-commit tag) lists a PROBLEM and exits 1.
  `--plan --json` is one object: `project`, `branch`, `revision`, `steps`,
  `images`, `deploy` (host, refs, `verify` URLs), `skipped`, `warnings`,
  `problems`, `remote` (when built from a remote) and `upstream`/`ahead`/
  `behind` (with `remote:`, `ahead` counts unpushed local commits left out
  of the build and `behind` is omitted).
- **Local vs. origin**: when it builds a *local* branch (no `branch:`, so the
  checked-out one, or a release branch with `remote: none` or no upstream),
  it says so. If it's ahead of,
  behind, or diverged from its upstream (as of the last fetch; j-cicd never
  touches the network for this, except a release remote's fetch) it warns, in the run, the plan and the
  concise output. The plan always states
  the relationship: in sync, ahead/behind, or no upstream to compare with.

## State and history

Everything lives under one root: `$J_CICD_HOME`, else
`$XDG_STATE_HOME/j-cicd`, else `~/.local/state/j-cicd`.

- `projects.json` — the registry (name, absolute dir, optional config).
- `runs/<id>/run.json` + `runs/<id>/output.log` — one dir per run. IDs are
  `YYYYMMDD-HHMMSS-<hex>` (UTC), so they sort by start time. The newest 50
  finished runs per project are kept; older ones are pruned.
- `snapshots/<project>/` — the release-branch checkout of a run in
  progress (see **Release branch**); removed when the run ends, and
  replaced if a killed run left one behind.
- `locks/<project>.lock` — `flock`ed for the whole run, so only one run per
  project executes at a time, across every j-cicd process. The kernel
  releases it however the process dies.
- `launcher.log` — stderr of background runs started from the dashboard.

A run records the PID of the process executing it. A `running` record whose
process is gone (SIGKILL, crash, reboot) is rewritten as `interrupted` the
next time it's read. Cancelling is a SIGTERM to that PID, which j-cicd
handles by killing the step's process group and recording `cancelled`.

The dashboard never runs pipelines in-process: starting a run launches a
detached `j-cicd run --quiet <name>` (own session), and the dashboard just
re-reads the store every ~700ms. So quitting it leaves builds running, and
CLI-started runs show up in it too. Push runs ask for confirmation; `b`
builds without pushing.

## Code structure

- `cmd/j-cicd/` — `package main`: the CLI and nothing else.
  - `main.go` stays minimal: it only calls `appStart()`.
  - `app.go` owns application startup, hands `os.Args` to the dispatcher,
    and is the **only** place that calls `os.Exit` — subcommands
    return errors (optionally wrapped in `cli.ExitError` to pick an exit code)
    so deferred cleanup still runs and the future failure-investigation
    agent is reachable after a failure.
  - `table.go` — the command table: every subcommand's name, aliases, help
    group, summary, positionals, which shared flags it takes, its options
    struct and run function, in help order. Adding a command means adding
    an entry here (and its run function); dispatch, `-h` and the help text
    all come from it. Also the help's intro/outro and `newApp`.
  - `invocation.go` — what every command receives besides its options:
    the positionals and stdout/stderr (`cli.Call`), the shared flags
    (`--config`, the output flags, `--plan`; the `shared*` bits), the
    store, opened on first use, and the output-mode and `--json` error
    helpers built on them.
  - `commands.go` — the pipeline subcommands (`run`, `deploy`, `check`,
    `rollback`, `init`, `version`): each an options struct with `flag:`
    tags (plus `Validate` where flags interact) and a run function, and
    the reporting of a finished run. `merge.go` is `merge`, `guide.go` is
    `guide`, `jsonout.go` reads `--json` out of arguments that didn't parse
    (the objects themselves are `internal/report`).
- `cmd/j-cicd-agent/` — `package main` for the VPS agent, same
  `main.go`/`app.go`/`commands.go` split, the same "only `app.go` exits"
  rule (so the deploy lock is always released) and the same kind of command
  table (`table.go`: its commands, the shared `--config` and the
  invocation that resolves it against `$J_CICD_AGENT_CONFIG`).
- `internal/cli/` — what both binaries share at the command boundary,
  generic over each binary's invocation type: the command table
  (`command.go`: `Command`, `NewCommand`, `Table` — an ordered slice plus
  a name/alias index that refuses duplicates), `BindFlags` (`flags.go`:
  reflection over an options struct's `flag:"name,alias" help:"..."
  value:"..."` tags; bool, string and int, the field's preset value as the
  default), the dispatcher (`dispatch.go`: `App` — look up, bind shared and
  own flags, parse with flags on either side of positionals, check the
  positional count, `Validate`, run; `-h` to stdout with exit 0, usage
  errors as exit 2 with a `UsageFailed` hook, did-you-mean), the help
  generated from the table (`help.go`), the version fallback, and the
  exit codes with `ExitError`/`UsageError`/`ExitCode` (`exit.go`). It
  writes only to the writers it's given.
- `internal/execx/` — running external commands: the `CommandRunner` /
  `InputRunner` seam plus the real `exec`-based `ExecRunner`;
  `runner_unix.go` adds process-group cancellation. Both the pipeline and
  the agent use it, so the agent doesn't depend on `internal/pipeline`.
- `internal/runlog/` — the run log's format: stage markers
  (`marker.go`, written by the manager), cleaning a line of ANSI codes and
  progress-bar redraws (`clean.go`), and the `logs` filters — `--stage`,
  `--grep`, `--tail`, `--plain` (`filter.go`).
- `internal/report/` — the `--json` objects (run, result, error), the
  `--brief` line and failure object, and the `next` commands. The JSON
  schema is the tool's public API, so everything that emits it builds it
  here.
- `internal/config/` — `.cicd.yaml` schema, loading, defaulting, validation
  (`config.go`), and the `deploy:` section (`deploy.go`).
- `internal/pipeline/` — runs a project's steps in order, stops on first
  failure, then builds/pushes each image.
  - `pipeline.go` — the orchestration state machine. `New` keeps the
    `Options` it's given; `Run` returns a `Result` (images, artifacts,
    deployed, verified, stages).
  - `stage.go` — stage kinds, `StageError`, and `StageTracker`, the one
    record of a run's stages: the pipeline begins and ends stages on it,
    and the manager passes in the run's tracker (shared with a merge's own
    stages) and saves `run.json` as each stage begins.
  - `docker.go` — assembles `docker build`/`docker push` invocations.
  - `dockercheck.go` — the pre-run Docker check, diagnosis, and
    auto-start; `dockercheck_unix.go` probes the socket and groups.
  - `deploy.go` — the deploy preconditions (per-commit tag, clean tree)
    and the agent invocation (`ssh ... j-cicd-agent deploy`, or `sh -c`
    for a local deploy).
  - `artifacts.go` — checking and hashing `artifacts:` after the steps.
  - `deploy.go` also builds the request bundle and reads the agent's
    Result (`AgentError`); `handshake.go` is the preflight `hello`.
- `internal/protocol/` — everything that crosses between j-cicd and
  j-cicd-agent: refs, the request manifest and bundle, Result, Hello,
  the protocol version (golden-file tested). `protocoltest` is a fake agent
  for build-host tests.
- `internal/transport/` — how the build host reaches the agent: ssh
  (keepalives; cancel over a second connection) or local (own session,
  SIGTERM, never SIGKILL), over `execx.StreamRunner`.
- `internal/agent/` — the VPS side: agent config (`config.go`), the
  deploy/health-wait/rollback sequence (`agent.go`), the `pre_swap` hook
  (`preswap.go`), files projects — blob store, atomic install, drift
  adoption, rollback (`files.go`) — and their systemd restart and settle
  check (`systemd.go`), per-project JSON state
  (`state.go`), the `flock` deploy lock (`lock_unix.go`), and the adapter
  from a protocol request to all of that (`request.go`: `Serve`, `Hello`,
  `Cancel`).
- `internal/github/` — pull requests through the `gh` CLI (view, merge
  pinned to a head commit); `manager.PullRequests` is the seam tests fake.
- `internal/detect/` — project inspection: Dockerfile scan, GitHub remote
  and git revision detection (`detect.go`), and the `init` scaffolding built
  on top of it (`starter.go`).
- `internal/store/` — persistent state: project registry (`projects.go`),
  run records and pruning (`runs.go`), per-project locks (`lock.go`).
  Plain JSON written atomically (temp file + rename).
- `internal/manager/` — executes a project as a recorded run: lock, record
  start, send all output to the run log (optionally echoed), record the
  outcome. Every pipeline run, CLI or dashboard, goes through `manager.Run`.
  One file per concern:
  - `manager.go` — the API: `Target`, `Options`, `Run`, `Rollback`,
    `Busy`, the project lock.
  - `record.go` — recording a run: output wiring (`runEnv`), the stage
    tracker hook, the outcome and `failure`, and `recordResult`/
    `runStages`, the one place pipeline results become store records
    (`store` keeps its own types and doesn't import `pipeline`).
    `tail.go` keeps a failed stage's last lines.
  - `build.go` — what a run builds, resolved once (`buildSource`: the
    directory and its config, or a release), `prepare` and `execute`.
  - `snapshot.go` — release `branch:`/`remote:` resolution and the
    worktree checkout; `sync.go` — local vs. upstream warnings; `git.go`
    — the git helpers (plain `git` via `os/exec`, like `detect`: it's
    repository plumbing, not a pipeline command, and the tests use real
    repos).
  - `plan.go` is `run --plan`, `check.go` is `check`, `merge.go` and
    `mergeplan.go` are `merge` and `merge --plan`, `background.go` is
    `Launch` (detached background run) and `Cancel`.
- `internal/display/` — shared formatting of runs (status symbols, ages,
  durations) for the CLI tables and the dashboard.
- `internal/tui/` — the Bubble Tea dashboard (`tui.go`) and its log viewer
  (`logview.go`). It reads the store and launches runs through a callback;
  it never calls the pipeline directly.
- `cmd/j-cicd/manage.go` — the registry/history subcommands (`add`,
  `remove`, `list`, `history`, `logs`, `cancel`, `ui`).
- As more lands (failure-investigation agent, ...), give it its own
  file or package rather than growing an existing one indefinitely.

## Conventions

- Standard Go idioms: `gofmt`/`go vet` clean, camelCase identifiers,
  errors returned and handled explicitly (no panics for expected failures).
- Exported identifiers mean "part of this package's API". Keep helpers
  unexported; `package main` exports nothing.
- All process-level I/O (printing, exiting, signal handling) belongs at the
  command boundary in `cmd/j-cicd` / `cmd/j-cicd-agent`, so the logic underneath stays callable
  and testable. Progress output goes through `log` to stderr.
- Anything that shells out goes through `execx.CommandRunner`, and
  anything long-running takes a `context.Context` as its first parameter.
- Features land with tests. The pure helpers (config validation,
  `serviceName`, the Dockerfile scan over a `t.TempDir()`) are tested
  directly; the runner is tested with a fake `CommandRunner` that records
  the commands it was asked to run. `go test ./...` needs no docker daemon.
  Anything touching state uses a `store.Open(t.TempDir())`; `cmd/j-cicd`
  tests set `J_CICD_HOME` in `TestMain`, so tests never touch the real
  registry. The dashboard is tested by driving the model's key handling
  and checking `View()`.
- Prefer the standard library where practical; only reach for a dependency
  when it clearly earns its keep (e.g. a registry client, YAML parsing,
  Bubble Tea/Lip Gloss for the dashboard).
- No half-finished features behind TODOs — land things when they work end
  to end, even if narrow in scope.

## Keeping the agent guide current

`internal/guide/agent.md` is the single source of truth for how an agent
operates j-cicd. A user-visible change to a command, flag, exit code or
deploy behaviour updates it in the same commit; `cmd/j-cicd/guide_test.go`
fails if a command in the table or a key flag isn't named in it (in
backticks). That checks names only, so a passing test doesn't mean the
guide's behaviour descriptions are current — review those by hand.

## Commit messages

Use [Conventional Commits](https://www.conventionalcommits.org/):
`<type>: <summary>` (optionally `<type>(<scope>): <summary>`), with the
summary in the imperative, lowercase after the colon, no trailing period and
about 72 characters at most. Types:

- `feat:` new behaviour users or the agent can see
- `fix:` a bug fix
- `refactor:` restructuring with no behaviour change
- `test:` tests only
- `docs:` documentation only (including this file)
- `chore:` tooling, dependencies, config, housekeeping
- `ci:` j-cicd's own `.cicd*.yaml` pipelines
- `perf:` performance only

Mark breaking changes (config schema, CLI flags, agent protocol) with `!`
(`feat!:`) and a `BREAKING CHANGE:` footer. The body says *why*, not what the
diff already shows. One logical change per commit, and work happens on a
branch (`feat/...`, `fix/...`) merged through a PR, not committed straight to
`main`. History before this section predates the convention.
