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

The pipeline works end to end. A project's `.cicd.yaml` lists shell steps,
Docker images (built and pushed with the `docker` CLI, several per project
if it has several Dockerfiles) or file artifacts, and a `deploy:` section.
`j-cicd` is also a central manager: projects are registered once and run by
name from anywhere, every run is recorded with its outcome and full output,
and bare `j-cicd` opens a dashboard of them.

Commands are split by intent: `check` (steps only), `build` (steps, images,
artifacts; `--push` publishes), `deploy` (a release branch's commit, pushed,
rolled out by the agent, verified), `merge` (a PR, tested merged, then merged
on GitHub) and `rollback`; every one takes `--plan`. A deploy hands the
build to `j-cicd-agent` over ssh (or locally), which pins images to digests
or installs files by sha256, health-checks and rolls back on failure. See
[AGENT.md](AGENT.md) for the agent's design and VPS setup, and
[docs/adr/](docs/adr/) for design decisions (ADR 0001: the deploy state
machine). Not yet implemented: the stretch-goal failure-investigation agent.

**How j-cicd behaves is documented once, in the agent guide**
(`internal/guide/agent.md`, printed by `j-cicd guide`, with a command and
flag reference generated from the command table). `j-cicd help` and
`j-cicd <command> -h` come from the same table. This file covers the
config schema, architecture and conventions; don't restate CLI behaviour
here.

j-cicd is project-agnostic by design: it takes a project directory and that
project's own `.cicd.yaml` as input. `simpletrack` is just the first project
pointed at it.

## Config format (`.cicd.yaml`, lives in the target project's repo)

```yaml
name: my-project       # required
branch: main           # release branch: needed to deploy; build and deploy its latest commit, not the working tree
remote: origin         # optional, with branch: the remote to build it from (default: the one it tracks; none = local)
timeout: 30m            # optional, default time limit per step/docker command (0 = none; built-in 60m)
steps:                 # optional list of shell commands, run in order
  - name: build
    run: go build ./...
  - name: test
    run: go test ./...
    dir: subdir         # optional, relative to the project dir
    timeout: 10m        # optional, overrides the top-level timeout
  - name: vet
    group: checks       # optional: consecutive steps with the same group run at once
    run: go vet ./...
  - name: e2e
    group: checks
    run: ./e2e.sh
    reuse: 6h           # optional: skip it if it passed on the same source tree within 6h
images:                 # optional list, one entry per Dockerfile/service
  - name: backend        # optional, just a label for logs
    repository: ghcr.io/owner/my-project-backend
    dockerfile: backend/Dockerfile   # default: Dockerfile
    context: backend                 # default: .
    tags: [latest]                   # default: [latest, <git revision>]
    after: build                     # optional: build once this step passes, alongside later steps (default: after all steps)
artifacts:              # optional: files the steps leave behind, for a files project
  - name: mini-bot          # what the agent's config calls it (files: name)
    path: dist/mini-bot     # relative to the project dir
deploy:                 # optional
  host: deploy@vps.example.com   # ssh destination or ~/.ssh/config alias
  # local: true                  # instead of host: run the agent on this machine (sh -c, no ssh)
  command: j-cicd-agent          # optional: how to invoke the agent remotely
  project: my-project            # optional, default name: (the project in the agent's config)
  images: [backend]              # optional, default all images: entries (by name)
  # artifacts: [mini-bot]        # optional, the same for artifacts: (a deploy sends one kind, never both)
  timeout: 10m                   # optional, default the top-level timeout
  compose_file: deploy/compose.yaml   # optional: sent with the deploy
  agent_spec: deploy/agent.yaml       # optional: the agent's services: and pre_swap, sent with the deploy
  verify:                        # optional: checks of the live site after the deploy
    - url: https://app.example.com/version.json
      expect_body_contains: "{{revision}}"   # default: any body
      expect_status: 200                      # default 200
      timeout: 2m                             # keep retrying this long (default 2m; 0 = once)
```

A project shipped by a vendor CLI uses a command deploy instead (`run:`
can't be combined with `host`, `local`, `command`, `project`, `images`,
`artifacts` or `compose_file`):

```yaml
deploy:
  run: npx wrangler deploy           # sh -c on this machine, in the release checkout
  dir: worker                        # optional, relative to the project dir
  rollback: npx wrangler rollback    # optional: what `j-cicd rollback` runs (in a checkout of the release branch)
  timeout: 5m
  verify: [...]                      # as above
```

Design decisions behind it:

- **Strict validation**, because the config decides what gets published:
  unknown keys are an error (a typo like `dockerFile:` would otherwise fall
  back to defaults silently), a step must have a `run:` (an empty one exits
  0, so "no test ran" would look like "tests passed"), and two images may
  not push the same `repository:tag` (the registry keeps whichever pushed
  last).
- **Tags.** Without `tags:` an image gets `latest` plus the short git
  revision (`<rev>-dirty` for a dirty working tree), so every build leaves
  an immutable handle. A deploy sends `repo:<revision>`, never `latest`; the
  agent resolves it to a digest and records that. Every step and docker
  command gets `J_CICD_REVISION` (and `J_CICD_PROJECT`) in its environment, so an app can expose
  its commit for `verify:` to look for (served with `Cache-Control:
  no-store`).
- **Agent spec** (`deploy.agent_spec`): a compose project's `services:`
  and `pre_swap` ship with each release, stored by the agent as the
  `agent-spec` component beside the compose file, so a rollback restores
  them with the images. A release without one runs with the host config's
  (the fallback for releases from before the switch). j-cicd parses it in
  the preflight with the agent's own parser (`agent.ParseSpec`), and only
  sends it to an agent whose `hello` lists the `agent_spec` feature; an
  older one refuses the manifest's unknown field anyway. `deploy --plan`
  runs the handshake (read-only) so a too-old agent is a PROBLEM before
  the build.
- **Command deploys** (`deploy.run`) bypass the agent: after the steps
  and image pushes the command runs in the snapshot with the step
  environment, recorded with deploy host `command`. It is a deploy, not a
  step, so `check` and merge trials never run it. With no agent there is
  no automatic rollback; `j-cicd rollback` runs `deploy.rollback` in a
  fresh snapshot of the release branch's tip, so it must install what it
  needs (e.g. `npm ci && npx wrangler rollback`), and refuses without one.
- **Rollback's config.** With `branch:`, `rollback` (and `rollback --plan`)
  reads the config committed on the release branch's tip, checked out like
  a run's, not the project dir's copy, which may be stale or missing. If
  the branch can't be fetched it warns and falls back to the config on
  disk, so an unreachable remote doesn't block an urgent rollback.
- **Release branch.** With `branch:` a run never builds the directory as it
  is on disk: it fetches `<remote>/<branch>` (2 minute limit, no credential
  prompts; a failed fetch fails the run), checks the commit out as a
  detached `git worktree` at `<state root>/snapshots/<project>`, runs
  everything there with the config *committed on that branch*, and removes
  it afterwards. A snapshot holds only what's committed (no `node_modules`,
  `.env` or build output), so steps install what they need. A deploy
  requires `branch:` (`manager.ErrNoBranch`) and is pinned to the planned
  commit, so what ships never depends on a checkout's state.
- **Step groups.** Consecutive steps with the same `group:` run
  concurrently; groups (and ungrouped steps, each a group of one) run in
  config order, so a config without `group:` runs as it always did. A
  group's steps must be contiguous and uniquely named (`logs --stage`
  selects by name); a `needs:` DAG was rejected as more config for little
  gain. The first step to fail cancels its siblings (a shared context; the
  process-group kill takes their children) and is the run's failure;
  nothing after the group runs. Each grouped step is a concurrent stage
  (`StageTracker.Start`) whose commands write to its own buffer
  (`execx.WithOutput`); when it ends, the manager's `OnEnd` hook writes its
  marker and output to the log as one block, in the order the steps
  finish, so `logs --stage`/`--grep` work unchanged, and the first failed
  block alone becomes the failure tail. The cost: a grouped step's output
  shows (in `logs -f` and at a terminal) only once it ends. A group of one
  step runs like an ungrouped step.
- **Step reuse.** A step with `reuse: <duration>` isn't run when the same
  step passed on the same source tree within that long, so `merge --deploy`
  runs it once, in the trial (GitHub's merge of the PR has the trial's
  tree). No cache of its own: a pass is a stage's `reuse_key` in an earlier
  run's `run.json` (any kind, so pruning drops it too), the sha256 of the
  clean checkout's git tree (`tree` on the run), every step's definition
  (for a config outside the tree) and the step's `name`/`run`/`dir`. The
  revision isn't in it, so steps that read it mustn't opt in. Only runs in
  a clean checkout (release `branch:`, `check --ref`, `merge`) record or
  reuse a pass, never the directory on disk; a reuse (`reused_from`) is
  never reused itself, so a window can't be extended by chaining.
  `--no-reuse` runs everything. Opt-in per step because steps aren't all
  pure checks (installs and stamps leave files later stages need) and some
  ask the network. Code: `internal/manager/reuse.go` (key, lookup), the
  pipeline only calls `Options.Reuse` (`StepReuse`).
- **Images: concurrent, pushed only after every step.** Every image is
  built alongside the others and its push starts once its own build is done
  **and every step has passed**: a push before the tests have passed would
  leave an image the tests reject in the registry. Without `after:` the
  builds start once all steps have passed; with `after: <step>` (which must
  name exactly one step) as soon as that step passes, alongside the later
  steps. It's opt-in because `docker build` competes with heavy steps (e2e)
  for CPU and disk. The orchestration is `imageRun` (`images.go`): builds
  and pushes are concurrent stages with their own blocks; the first to fail
  of a step or an image stage is the failure and cancels the other side (a
  shared derived context); `Result.Images` is filled by index, so it keeps
  `images:` order however the pushes finish. Artifacts, deploy and verify
  run after every push, sequentially. Because a build can end while a
  sequential step is streaming to the log, the tracker holds a concurrent
  stage's `OnEnd` until the running sequential stage ends, and marks the
  run's first failed stage (`StageEnd.First`), whose output the manager
  keeps as the tail.
- **Docker check.** A run with `images:` runs `docker version` before any
  step and diagnoses a failure by probing the socket (not installed, daemon
  stopped, not in the group, session predates the group); a stopped daemon
  is started with `systemctl start --no-ask-password docker` when that needs
  no password.
- **Timeouts.** Each step and docker command runs under a deadline, in its
  own process group, so a timeout or Ctrl-C kills the whole step.
- **Registry auth** is whatever `docker login` already has; j-cicd manages
  no credentials.
- **`init`** scans for Dockerfiles (skipping `node_modules`/`vendor`/
  `dist`/`build`/dotfiles, 4 levels deep, ignoring `Dockerfile.md` and
  backups) and names each service after its whole relative path
  (`services/api/Dockerfile` -> `services-api`), so generated
  `repository:` values can't collide; a GitHub `origin` gives
  `ghcr.io/<owner>/<project>-<service>`, else a placeholder.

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
- `locks/<project>.merge.lock` — held by a `merge` from its trial until
  GitHub has merged (not through `--deploy`); another merge of the project
  polls it every second, so merges land one at a time. It holds the
  holder's run id and PR for the waiters' logs, and is emptied on release.
- `locks/<project>.merge.queue/<n>` — one ticket per waiting `merge`,
  `flock`ed while it waits: only the lowest live ticket may try
  `merge.lock`, so merges go in arrival order, and a killed waiter's ticket
  is unlocked and gets removed. `locks/<project>.merge.queue.lock` is held
  briefly around every look at or change to the queue.
- `launcher.log` — stderr of background runs started from the dashboard.

A run records the PID of the process executing it. A `running` record whose
process is gone (SIGKILL, crash, reboot) is rewritten as `interrupted` the
next time it's read. Cancelling is a SIGTERM to that PID, which j-cicd
handles by killing the step's process group and recording `cancelled`.

The dashboard never runs pipelines in-process: `r` launches a detached
`j-cicd deploy -q <name>` (or `build -q --push` for a project without
`deploy:`), `b` a `build -q`, `R` a `rollback -q`, each in its own session,
and the dashboard just re-reads the store every ~700ms. So quitting it
leaves builds running, and CLI-started runs show up in it too.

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
    (`--config`, `-o`/`-v`/`-q`, `--plan`; the `shared*` bits, checked by
    `App.Validate`), the store, opened on first use, and the output-mode
    and JSON-error helpers built on them.
  - `commands.go` — the release subcommands (`check`, `build`, `deploy`,
    `rollback`) plus `init` and `version`: each an options struct with
    `flag:` tags (plus `Validate` where flags interact) and a run function,
    every `--plan` (`showPlan`), and the reporting of a finished run.
    `merge.go` is `merge`; `guide.go` is `guide` and generates the guide's
    command reference from the table; `jsonout.go` reads `-o` out of
    arguments that didn't parse (the objects themselves are
    `internal/report`).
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
  positional count, the shared `App.Validate` and the command's `Validate`, run; `-h` to stdout with exit 0, usage
  errors as exit 2 with a `UsageFailed` hook, did-you-mean), the help
  generated from the table (`help.go`), the version fallback, and the
  exit codes with `ExitError`/`UsageError`/`ExitCode` (`exit.go`). It
  writes only to the writers it's given.
- `internal/execx/` — running external commands: the `CommandRunner` /
  `InputRunner` seam plus the real `exec`-based `ExecRunner`, and
  `WithOutput` (`OutputRunner`), which gives one stage's commands an
  output of their own;
  `runner_unix.go` adds process-group cancellation. Both the pipeline and
  the agent use it, so the agent doesn't depend on `internal/pipeline`.
- `internal/runlog/` — the run log's format: stage markers
  (`marker.go`, written by the manager), cleaning a line of ANSI codes and
  progress-bar redraws (`clean.go`), and the `logs` filters — `--stage`,
  `--grep`, `--tail`, plain-text cleaning (`filter.go`).
- `internal/report/` — the `-o json` objects (run, result, error), the
  `-o brief` line and failure object, and the `next` commands. The JSON
  schema is the tool's public API, so everything that emits it builds it
  here.
- `internal/config/` — `.cicd.yaml` schema, loading, defaulting, validation
  (`config.go`), and the `deploy:` section (`deploy.go`).
- `internal/pipeline/` — runs a project's steps in order (a step group's
  at once), stops on first failure, and builds/pushes the images
  concurrently (during the steps for `after:` images).
  - `pipeline.go` — the orchestration state machine. `New` keeps the
    `Options` it's given; `Run` returns a `Result` (images, artifacts,
    deployed, verified, stages).
  - `stage.go` — stage kinds, `StageError`, and `StageTracker`, the one
    record of a run's stages: the pipeline begins and ends stages on it
    (`Begin` for sequential stages, `Start` for concurrent ones, which
    buffer their own output), and the manager passes in the run's tracker
    (shared with a merge's own stages), writes markers and blocks from its
    `OnBegin`/`OnEnd` hooks and saves `run.json` as stages begin and end.
  - `group.go` — running a step group's steps concurrently.
  - `images.go` — the steps and the image builds and pushes together:
    when each build starts, the push gate, cross-cancellation, result
    order.
  - `docker.go` — assembles `docker build`/`docker push` invocations.
  - `dockercheck.go` — the pre-run Docker check, diagnosis, and
    auto-start; `dockercheck_unix.go` probes the socket and groups.
  - `deploy.go` — the deploy preconditions (per-commit tag, clean tree)
    and the agent invocation (`ssh ... j-cicd-agent deploy`, or `sh -c`
    for a local deploy); it also builds the request bundle and reads the
    agent's Result (`AgentError`); `handshake.go` is the preflight `hello`;
    `status.go` asks the agent for its read-only status (`rollback --plan`).
  - `artifacts.go` — checking and hashing `artifacts:` after the steps.
- `internal/protocol/` — everything that crosses between j-cicd and
  j-cicd-agent: refs, the request manifest and bundle, Result, Hello,
  the protocol version (golden-file tested). `protocoltest` is a fake agent
  for build-host tests.
- `internal/transport/` — how the build host reaches the agent: ssh
  (keepalives; cancel over a second connection) or local (own session,
  SIGTERM, never SIGKILL), over `execx.StreamRunner`.
- `internal/agent/` — the VPS side (design: ADR 0001, AGENT.md): agent
  config (`config.go`); the deploy engine (`engine.go`: lock, write-ahead
  journal, pre_deploy, timeouts, rollback policy) over a `Target`
  (`target.go`) implemented by compose (`compose.go`, `preswap.go`) and
  files (`files.go`, `systemd.go`); the v2 state file and journal
  (`journal.go`, migrated from v1 by `migrate.go`); recovery of an
  interrupted deploy (`recover.go`); the outcome (`result.go`); the
  `flock` lock (`lock_unix.go`); and the adapter from a protocol request
  to the engine (`request.go`: `Serve`, `Hello`, `Cancel`). `crash_test.go`
  crashes the engine at every phase and checks the invariants.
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
  - `plan.go` is `build`/`deploy --plan`, `check.go` is `check` and its
    plan, `rollbackplan.go` is `rollback --plan`, `merge.go` and
    `mergeplan.go` are `merge` and its plan (PR checks through
    `internal/github`, a trial merge in a throwaway worktree, `gh pr merge
    --match-head-commit`, the merge lock), `background.go` is `Launch` (detached
    background run) and `Cancel`.
  - Structured failures: `pipeline.StageError`/`StageTracker` record
    stages, `failureOf` in `record.go` turns an error into the run's
    `failure`, `tail.go` keeps the failing stage's last 40 lines (cleaned
    by `internal/runlog`). Checks and merges are side runs
    (`store.SideRun`): not a project's latest run, not busy, pruned apart.
- `internal/display/` — shared formatting of runs (status symbols, ages,
  durations) for the CLI tables and the dashboard.
- `internal/tui/` — the Bubble Tea dashboard (`tui.go`) and its log viewer
  (`logview.go`). It reads the store and launches runs through a callback;
  it never calls the pipeline directly.
- `cmd/j-cicd/manage.go` — the registry/history subcommands (`add`,
  `remove`, `list`, `history`, `logs`, `cancel`, `ui`) and the dashboard's
  launch command lines (`launchArgs`).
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

`internal/guide/agent.md` is the single source of truth for how j-cicd
behaves, for agents and people. A user-visible change to a command, flag,
exit code or deploy behaviour updates its prose in the same commit. The
command reference at the end of `j-cicd guide` is generated from the
command table, so flags can't drift; `cmd/j-cicd/guide_test.go` also fails
if a command or a flag the workflows rely on isn't named in the prose (in
backticks). That checks names only, so review the behaviour descriptions
by hand.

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
