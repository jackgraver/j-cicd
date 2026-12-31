# j-cicd guide for AI agents

j-cicd builds, tests, pushes and deploys registered projects. This guide is
compiled into the binary you are running, so it matches this version; its
command reference at the end is generated from the binary's own command
table (`j-cicd guide --json` prints just the reference, as JSON). Prefer
asking the tool over remembering: `j-cicd <command> --plan`,
`j-cicd <command> -h`, `j-cicd logs`.

## Short version

`j-cicd guide --short` prints just this section; the rest is by topic.

- Deploy: `j-cicd deploy <name> -o brief`. Ask the user first unless they
  already said to deploy; `j-cicd deploy <name> --plan` shows what would ship.
- Merge a PR: `j-cicd merge <name> <pr> -o brief`, never `gh pr merge` or the
  GitHub UI. It tests the PR merged into its base and merges only if that
  passes. If it warns that the PR also changes another project, add
  `--with <project>`.
- Check work before merging: `j-cicd check <name> --ref <branch> -o brief`.
- `-o brief` prints one line on success and only the failure object on
  failure: read `failure.tail` first, then the commands in `next`.
- Undo a deploy: `j-cicd rollback <name>` (`--plan` first shows what it
  would revert to).
- Never build images, ssh to the VPS or copy binaries by hand to deploy, and
  never pull or merge the local checkout to deploy: a release builds the
  remote's branch.

## Commands by intent

Each thing you might want is one command, and every one of them that acts
takes `--plan` to show what it would do without doing it:

- `check` runs only the config's `steps:`, on the directory as it is on disk
  or, with `--ref`, on a clean checkout of a commit. Nothing is built or
  published.
- `build` runs the steps, then builds the images and checks and hashes the
  artifacts. Nothing is published unless `--push` is given, which pushes the
  images but deploys nothing.
- `deploy` builds the release branch's commit, pushes it, has the deploy
  host roll it out, and verifies the live site.
- `merge` tests a pull request merged into its base and merges it on GitHub
  if the steps pass; `--deploy` then deploys the merge commit.
- `rollback` puts the last deploy's previous release back.

Everything else is bookkeeping: `list`, `add` and `remove` manage registered
projects, `history`, `logs` and `cancel` deal with recorded runs, `init`
writes a starter `.cicd.yaml`, `ui` opens the dashboard (a terminal is
needed), and `guide` and `version` describe the binary. A project is named
by its registered name or by its directory (default: the current one).
Exceptions: `history` without an argument lists every project's runs, `logs`
and `cancel` need an argument (a run id, or a project for its latest run),
and `remove` takes only a registered name.

## Rules

- Deploy through j-cicd only. Image projects are never built or pushed by
  hand for a deploy, and nothing is copied onto the VPS by hand.
- That includes `j-cicd-agent` itself. When a deploy needs a newer agent
  (the `preflight` says to upgrade it, or the change adds something the
  agent must understand), upgrade it with `j-cicd deploy j-cicd-vps-agent`
  (the agent deploys itself as a files project, from j-cicd's
  `.cicd-vps-agent.yaml`), then deploy the project. Never build and copy
  the agent by hand; that is for the very first install only.
- Ask the user before a production deploy (`deploy`, `merge --deploy`)
  unless they already told you to deploy.
- A deploy ships a commit of the release branch, never a working tree.
  `deploy` needs `branch:` in the project's config; without it the deploy
  is refused (`error_kind: "refused"`). Uncommitted changes never ship and
  never block a deploy, so commit (and push) what should ship.
- With `branch:` set, the release is the *remote's* copy of the branch: it
  is fetched from `remote:` (default: the remote the local branch tracks,
  normally `origin`), so a PR merged on GitHub ships without anyone pulling.
  The main checkout's state doesn't matter; never pull, merge, rebase or
  fast-forward it to deploy. A failed fetch fails the run rather than
  building something stale (one that only collided with another fetch of
  the same branch is retried first). Local commits missing from the remote are left
  out with a warning. Only a branch that tracks nothing, or `remote: none`,
  builds the local branch, and then the plan warns if it's behind.
- `build` of a project with `branch:` builds that branch too, from a clean
  checkout; without `branch:` it builds the directory as it is on disk.
- One run per project at a time: a second one is refused as busy while the
  first holds the project's lock. `j-cicd logs <name> -f` follows the live
  run and `j-cicd cancel <name>` stops it.

## Deploying

When the user has said to deploy, `j-cicd deploy <name> -o brief` (or
`-o json` for the whole record) does it in one call: it resolves the plan
once, prints its key lines (commit, images or files, host) to stderr, then
runs pinned to that commit, so a push that lands meanwhile doesn't ship.

To ask the user in between, plan and pin by hand:

    j-cicd deploy <name> --plan                     # commit, steps, images, host, verify URLs
    j-cicd deploy <name> --commit <rev> -o brief    # <rev>: the plan's revision

`--commit` builds exactly that commit, which must be in the release
branch's history, even if the branch has moved since; an older commit
redeploys an older release. A plan that lists a PROBLEM exits 1, and the
same problem refuses the deploy before anything runs (`error_kind:
"refused"`): fix what it names. A project without a `deploy:` section has
nothing to deploy (a usage error); `build --push` publishes its images.

A `verify:` stage in the config already checks the live site after the
deploy, so don't add a curl of your own. A verify failure means the new
release IS running but the site isn't serving it (yet): investigate before
rolling back. The agent rolls back a deploy whose health checks fail by
itself; it never rolls back for a verify failure.

Image projects (`images:`) are pushed to a registry and pulled by the
deploy host's agent over ssh (`deploy.host`). Files projects (`artifacts:`)
send their binaries by sha256 to the agent, which installs them atomically,
restarts their systemd unit and checks it; `deploy.local: true` does that
on this machine, without ssh. `build` builds and hashes artifacts but
installs nothing. The plan shows which kind a project is and where it goes.

An image project's `deploy.agent_spec` (a file in the repo) carries the
agent settings that change with the code, `services:` and `pre_swap`, with
every release, and a rollback restores the ones that went with the release
it goes back to. Change them there in the same PR as the code, not on the
VPS. `deploy --plan` asks the agent (read-only) whether it can take the
release; "doesn't support agent_spec" means upgrade the agent first
(`j-cicd deploy j-cicd-vps-agent`).

Command deploys (`deploy.run`, e.g. `npx wrangler deploy`) ship through a
vendor CLI: no agent, no host. After the steps (and any image push) pass,
the command runs on this machine in the release's clean checkout (in
`deploy.dir`, if set), with `J_CICD_PROJECT` and `J_CICD_REVISION` in its
environment and the user's own login for the vendor. `check` and `merge`
trials never run it. Nothing rolls a failed command deploy back by
itself: a failure means whatever the command did stands.

## Checking before merging

Lint, tests and the build run inside a deploy, so a failure found there is
found late. Run the same steps first. `j-cicd check <name>` runs only the
config's `steps:` against the directory as it is on disk;
`j-cicd check <name> --ref <branch|sha>` runs them on a clean checkout of
that commit with the config committed there, which is how to check a
feature branch while `branch:` names the release branch. For a project
without `branch:`, `j-cicd build <name>` also builds the images and
artifacts of the working tree, checking the pipeline end to end.

Checks are recorded as runs of kind `check`, but left out of `list`, the
dashboard, `logs <name>` and `history` (unless `--checks`), so a project's
latest run is always its latest release; `logs <run-id>` reads one.

`J_CICD_STEP_SHELL` in j-cicd's environment names a program to run every
step with instead of `sh`, called as `<program> -c '<command>'`. A sandbox
such as j-box sets it. `deploy.run`, `deploy.rollback`, image builds and the
deploy itself don't go through it.

### Steps that run at the same time

Consecutive steps with the same `group:` in the config run concurrently
(steps without one still run one at a time, in order), so a group takes as
long as its slowest step. The plan marks them (`[parallel group <name>]`
in text, `group` on each step in JSON). The first step of a group to fail
stops its siblings and is the run's `failure`, with its own `tail`; the
stopped siblings show as `failed` in `stages` but are never the failure.
Each grouped step's output reaches the log as one block when it ends, so
`logs --stage` and `--grep` read it like any other step's, but `logs -f`
(and a terminal) show nothing from a grouped step until it finishes. A
group's steps must be listed one after another and have distinct names.
Only group steps that don't depend on each other and can't collide (ports,
container names, shared files).

### Steps that reuse an earlier pass

A step with `reuse: <duration>` (e.g. `reuse: 6h`) isn't run again when the
same step passed on the same source tree within that long, so a PR's tests
run once: in the `merge` trial, not again in the deploy that follows. The
tree of a squash, merge or rebase of the PR onto the base it was tested on
is the one the trial tested. The pass is looked up in the project's recorded
runs (any kind: `merge`, `check --ref`, `build`, `deploy`), keyed on the git
tree of the clean checkout, the step's `name`, `run` and `dir`, and every
step's definition; a different tree or config runs it. Only runs from a clean
checkout record or reuse passes (`check --ref`, `merge`, and `build` or
`deploy` of a `branch:`), never the directory as on disk. A reused step's
stage passes in 0s with `reused_from: <run id>` (in `--json`, `history
--json` and the final status lines; `-o brief` ends with `(N reused)`); its
log section and the progress line say which run passed it. The plan marks it
`[reused: passed in <kind> <id> (started 12m ago)]` (`reused_from` in JSON),
though the window may lapse before the run. `--no-reuse` (`build`, `check`,
`deploy`, `merge`) runs every step and still records its passes.

Give `reuse:` only to steps whose result depends on nothing but the tree:
not one that reads the revision (`$J_CICD_REVISION`, `git rev-parse HEAD`),
one that leaves files later stages need (an install, a version stamp), or
one that asks the network for something that changes (a vulnerability
database). Those must run every time.

### When images are built and pushed

A project's images are built at the same time as each other, each as its
own `build <name>` stage, and each image's `push <name>` stage starts as
soon as its own build has finished and every step has passed. No image is
ever pushed before all the steps pass, so tests that fail leave nothing in
the registry; `build` without `--push` builds and pushes nothing. By
default the builds start once every step has passed. An image with
`after: <step>` is built as soon as that step passes, alongside the steps
that follow; use it only where it was measured to help (a build next to
e2e can slow both). `after:` must name exactly one step (in a group, the
build starts when that step passes, not the whole group). Whichever fails
first is the run's `failure`: a failed step stops the builds in flight, a
failed build stops the running steps; what was stopped shows as `failed`
in `stages` but is never the failure. Each build or push reaches the log
as one block when it ends (after the step that was running then), so
`logs --stage 'build <name>'` reads it as before. The plan says when each
image is built (`build after step <step>` or `build after all steps` in
text, `after` on the image in JSON, absent for after all steps).

## Merging a pull request

Merge PRs with `j-cicd merge <name> <pr-number>`, never `gh pr merge`, the
GitHub UI or a push to the base branch: it keeps the checks in front of
every merge. It:

1. reads the PR through `gh` (already logged in) and refuses (`error_kind:
   "refused"`, nothing run) a PR that is closed, merged, a draft,
   conflicting, from a fork (its steps would run someone else's code on this
   machine), or aimed at a branch other than the config's `branch:` (the
   repository's default branch when there is no `branch:`). Straight after
   a push GitHub can still show the PR's old head; `merge` (and `--plan`)
   waits up to 30s for it to match the PR's branch, then refuses, so there's
   no need to poll `gh pr view` first;
2. waits, in stage `merge queue`, while another `merge` of the same project
   runs on this machine, so merges from several sessions land one at a time,
   first come first served, instead of racing. The log names the merge
   running now and how many are queued ahead, again whenever that changes. A
   `--deploy` after a merge isn't part of the wait, and Ctrl-C or `cancel`
   stop the waiting;
3. fetches the PR's head and its base branch from the project's GitHub
   remote and merges them in a throwaway checkout (stage `merge trial`); the
   project directory and its branches aren't touched, so don't pull
   first;
4. runs the merged config's `steps:` in the merged tree, like `check` (no
   `steps:` fails the trial: there would be nothing to test);
5. if they pass and the base branch hasn't moved, has GitHub merge the PR,
   pinned to the tested head commit (stage `merge github`). If the base
   moved (a merge from elsewhere landed meanwhile), that `merge github` stage fails
   and the trial and steps run once more on the new base, merging if they
   pass; a conflict with it fails the trial. A base that moves again, or a
   push to the PR, fails with nothing merged: run it again;
6. fast-forwards the project directory to the merged base branch, if that
   branch is checked out there, so don't pull afterwards either. Local
   commits, or changes to the files it would update, are left alone: the
   merge still succeeds, with a warning that the local branch wasn't updated.

A repository can hold several projects (`app/` and `agent/`, each registered
with its own config), and `merge <name>` runs only `<name>`'s steps. When the
PR changes files of another registered project, the merge and its `--plan`
warn (`warnings` in the plan's JSON) and name it: add `--with <project>`
(repeatable) to run that project's steps on the same merge too, after
`<name>`'s, before anything is merged. Don't run a separate `check` for it:
that tests the branch, not the merge. Its stages are named
`<project>/<step>`, it starts from a clean checkout, and `reuse:` doesn't
apply to its steps. A file belongs to the project with the deepest directory
containing it; a project sharing `<name>`'s own directory is only warned
about when its config file changes. `--deploy` still deploys only `<name>`.

`merge --plan` shows the PR, its head, the base commit, whether it merges
cleanly and the steps that would run. `--method merge|squash|rebase` picks
how GitHub merges (default `merge`); branch protection that makes GitHub
wait (reviews, required checks, a merge queue) fails the stage saying the
PR wasn't merged. The run is recorded as kind `merge` with a `pr` object
(`number`, `base`, `base_commit`, `head`, `method`, `with`, `merged`,
`merge_commit`).

`merge --deploy` deploys the merge commit straight after, as `deploy` would
(steps with `reuse:` that passed in the trial aren't run again).
It needs `branch:`, `deploy:` and a release branch fetched from the remote
the PR merges on (not `remote: none`), all checked before merging. Only use
it when the user said to deploy. Stdout then carries the deploy's result
and the merge is reported on stderr; a failed deploy leaves the PR merged,
so fix forward or roll back.

## Output and exit status

Two independent choices, on `check`, `build`, `deploy`, `merge` and
`rollback`:

- `-o` says what stdout carries. `text` (the default) is nothing for a run
  and the plan for `--plan`. `json` is one object, even when the run fails.
  `brief` is one line when the run passes, e.g. `ok simple-track
  7b2eed0ec256 deployed verified 43s` (or `merged #12 <commit>`,
  `rolled-back`, `checked`, `pushed`, `built`), and only the failure object
  (`failure`, `next`, `exit_code`) when it doesn't; a plan under `-o brief`
  is text. `list` and `history` take `-o text|json`.
- `-v` and `-q` say how much prose goes to stderr. At a terminal with
  `-o text` everything streams; anywhere else (a pipe, an agent) it's one
  line per stage plus the failing stage's last lines. `-v` streams
  everything, `-q` prints only the final status line. The full output is
  always recorded for `logs`.

Exit status: 0 ok; 1 the run failed, was cancelled or was refused, or a
plan has a problem; 2 usage error; 3 the config could not be loaded. Behind
a pipe (`| tail`) `$?` is the pipe's: use `set -o pipefail`, or read
`exit_code` from `-o json`.

Flags go after the command, before or after its arguments. `--` ends them:
everything after it is an argument, so `build -- app --push` is a usage
error rather than a push.

## When a run fails

Read the `-o json` (or `-o brief`) object before the logs:

- `failure` says what stopped the run: `kind` (step, build, push,
  artifacts, deploy, verify, docker-check, preflight, rollback, merge,
  config, cancelled, run, or how the agent ended a deploy: deploy-aborted,
  deploy-rolled-back, rollback-failed, deploy-uncommitted,
  deploy-outcome-unknown; see below), `stage` (the step or image name), `exit_code`,
  `timed_out`, and `tail`, the stage's last 40 lines with colour codes and
  progress redraws removed. Often that is the whole diagnosis. A
  `cancelled` failure still names the stage that was interrupted.
- `stages` lists every stage with its status, `started_at` (UTC) and
  `seconds`, which stays 0 while the stage is `running`. A step with a
  `group:` has it as `group`; steps that share one ran in parallel. Runs
  recorded by older versions have neither `started_at` nor `group`.
- `exit_code` is j-cicd's own exit status.
- `next` has ready-to-run commands: the failing stage's log, and a rollback
  when something is already deployed.
- When no run was recorded (unknown project, bad flag, busy project, a
  refused deploy, a config that won't load) the object is
  `{"status":"error","error_kind":"usage|config|not_found|busy|refused|internal",
  "error":...,"exit_code":N,"next":[...]}`.
- `history -o json` holds the same `failure` and `stages` for earlier runs;
  `history <name> -n 1` is the latest.

Only if the tail isn't enough, read the log: `j-cicd logs <name|run-id>`
(a name means its latest release run). The log is marked per stage
(`== stage step test ==`): `--stage test` prints one stage (its name
exactly, or kind and name: `step test`, `build app`), `--grep 'FAIL|panic'
-C 3` searches, `--tail 60` prints the end. Off a terminal colour codes and
progress redraws are stripped; `--raw` keeps the recorded bytes. `-f`
follows a live run and can't be combined with `--stage` or `--grep`.

### How the agent says a deploy ended

The agent answers every deploy and rollback with a result, recorded in the
run as `agent` (`host`, `project`, `outcome`, `phase_reached`,
`failed_phase`, `error`, and per `components` the release it was `from`,
moved `to` and is `running` now). When it didn't succeed, `failure.kind`
says what is live, and so what to do:

- `deploy-aborted`: stopped before changing anything; the old release runs.
  Fix what `error` names and deploy again.
- `deploy-rolled-back`: the new release failed its health check and the
  previous one is running again. Production is fine; find out why the new
  one failed (`failure.tail`).
- `rollback-failed`: the new release failed and the previous one couldn't be
  put back, or there was none (a first deploy). **Production needs a
  human**: check what runs (`next` has `ssh <host> j-cicd-agent status
  <project>`), then `j-cicd rollback <name>` retries the revert once.
- `deploy-uncommitted`: the new release passed and is running
  (`deployed: true`), but the agent couldn't record it (disk full?). Fix
  the agent host; its next invocation records it.
- `deploy-outcome-unknown`: no answer came (the connection dropped, the
  agent died). The deploy may have finished either way: ask the agent with
  the status command in `next` before doing anything else.

A deploying run first asks the agent `hello` in its `preflight` stage. A
`preflight` failure saying `agent on <host> speaks protocol N, this j-cicd
speaks 2: upgrade j-cicd-agent on <host>` means the two binaries are out of
step: upgrade the agent (`j-cicd deploy j-cicd-vps-agent`) or j-cicd,
nothing was built or changed.
Cancelling a deploying run (`j-cicd cancel`, Ctrl-C, a timeout) asks the
agent to stop, and it rolls back before the run ends.

## Rollback

`j-cicd rollback <name>` puts every service or file the last deploy changed
back on its previous release, and health-checks it: images or files, never
the database. It never happens by itself after a successful deploy, and
running it again undoes it. `j-cicd rollback <name> --plan` asks the deploy
host's agent, read-only, what is deployed (CURRENT) and what a rollback
would put back (PREVIOUS). With `branch:`, rollback uses the config
committed on the release branch, not the project dir's copy.

For a command deploy, rollback runs the config's `deploy.rollback` command
(in a clean checkout of the release branch, so it must install what it
needs, e.g. `npm ci && npx wrangler rollback`) and does only what that command
does; running it again is an undo only if the command is one. Without
`deploy.rollback` it refuses: redeploy an earlier commit with
`j-cicd deploy <name> --commit <rev>` instead. `--plan` shows the command
without running it.

Because the database stays as it is, a release with a migration isn't
undone by a rollback: before rolling one back, look at the project's
pre-deploy backup (the agent's `pre_deploy` command, e.g. a database dump
on the VPS) and decide whether the old code can run against the migrated
schema. Prove rollback works once on a quiet day, not first under pressure.
