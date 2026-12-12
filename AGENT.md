# VPS deploy agent

A release used to end at "pushed to GHCR"; nothing restarted production.
`j-cicd-agent` is the half that runs on the VPS. It is triggered by the build
host as the **last stage of `j-cicd deploy`**. It deploys compose stacks from images
(below) and, for projects that ship binaries, installed files and the
systemd units that run them ([Files projects](#files-projects-binaries-and-systemd-services)):

```
build host (j-cicd deploy)                       VPS (j-cicd-agent)
─────────────────────────                       ──────────────────
release branch's commit, refused if no commit tag
preflight: ssh deploy@vps j-cicd-agent hello ──► protocol version, project
steps -> docker build -> docker push
ssh deploy@vps j-cicd-agent request ───────────► lock project, resolve an interrupted deploy
    (bundle on stdin: manifest with              pull repo:<commit>, resolve to repo@sha256:...
     repo:<commit> refs, compose file)
                                                 compose up -d --no-deps <services whose digest changed>
                                                 wait for compose healthchecks
                                                   healthy  -> commit, Result committed
                                                   failed   -> roll back to last healthy
run passes/fails on the agent's Result ◄──────── (one JSON Result on stdout;
                                                  logs stream back on stderr)
```

So a single `j-cicd deploy` answers "did my change reach production, and is it
healthy". A deploy that fails its health check rolls itself back *and* fails
the run.

## Why push-triggered over SSH (and not polling)

The first design (polling the registry every 60s) was dropped in favour of
the build host telling the VPS directly, because:

- **The run knows the outcome.** With polling, the run goes green at
  push time and the deploy result lives in some other log. Now a broken
  release fails the same run that built it.
- **SSH is the transport.** No daemon, no open port, no webhook secret on the
  VPS: the agent is a plain CLI invoked per deploy, authenticated by the SSH
  key the build host already has. `BatchMode=yes` means it fails rather than
  prompting.
- **Exactly what was built gets deployed.** The build host sends the
  per-commit tag it just pushed, never `latest`.

## Tags vs digests

A **tag** (`latest`, `7fc0b4b12345`) is a name pointing at an image, and can
be re-pointed by any later push. A **digest** (`sha256:c40f...`) is the
registry's hash of the image contents, so it always means exactly one
image. The build host sends the per-commit tag because it's readable and is
what the run just pushed; the agent resolves it to a digest the moment it
pulls, and from then on uses only the digest — to start the container, to
record what's running, and to roll back. So logs and `status` show
commits, while what actually runs can't change underneath you.

The build host refuses to deploy (before building anything) when there's
no per-commit tag to send, or when the tree has uncommitted changes — a
`<commit>-dirty` image isn't what that commit contains, and two different
dirty builds share the tag. (In practice a deploy always builds a
committed release branch; see the guide.) `j-cicd-agent deploy` also accepts a digest directly
(`repo@sha256:...`), which is handy for a manual rollback.

## Why it lives here and not in vpsm

`vpsm/mini-bot` is a passive observer and should stay one: an observer that
can take production down is no longer safe to deploy casually, and a deploy
agent crash costs you the service where a monitoring crash costs you graphs.
They stay separate processes; the useful integration is the deploy agent
*emitting* events for vpsm to collect (not built yet).

## What the agent does

All of it is driven by the compose file — the agent doesn't orchestrate
containers or write its own health logic:

1. **Validates the request.** Every reference must be `repo:<tag>` (not
   `latest`) or `repo@sha256:<digest>`, and every repository must map to a
   service in the agent config. An
   unknown repository is an *error*, which turns the silent image-name
   mismatch described in [DEPLOY.md](DEPLOY.md) into a loud one.
2. **Locks the project** (`flock` on `<state_dir>/<project>.lock`), so two
   runs can't deploy over each other; the second waits. With the lock
   held it first **resolves any deploy a crash left unfinished** (see
   [Interrupted deploys](#interrupted-deploys-and-recovery)), then opens a
   journal for this one and writes each phase to it *before* the step that
   follows, so the state file always bounds what can have happened.
3. **Pulls first**, separately, then resolves each tag to the digest docker
   recorded for it. If the registry or tag is unavailable, nothing has been
   touched and there is nothing to roll back.
4. **Skips services already running that digest**, so re-running a pipeline
   is a no-op on the VPS.
5. **`docker compose up -d --no-deps <changed services>`** with each image
   variable (`BACKEND_IMAGE=repo@sha256:...`) set in the environment. Every
   other tracked service's variable is pinned to its recorded release too, so
   compose never falls back to the compose file's default tag. `--no-deps`
   means a deploy never cycles postgres. Just before this, the project's
   **`pre_deploy`** command runs (if set) — after the pull, so a release
   that can't be pulled doesn't cost a backup, and before anything
   changes, so a failed backup cancels the deploy with nothing touched.
   After `pre_deploy`, the project's **`pre_swap`** command runs (if set,
   and only when the service whose image it uses is among those changing)
   in that service's *new* image — see [pre_swap](#pre_swap-migrations-and-the-like).
6. **Waits for healthy** using the compose healthchecks (`docker inspect`
   health status), bounded by `health_timeout`. `unhealthy`, `exited`,
   `dead` or `restarting` fail immediately; a service with no healthcheck is
   accepted once `running`, with a warning.
7. **Commits**: one atomic write records the new releases as current (the
   ones they replaced as previous), the deploy as `last_change` (what a
   rollback reverts) and its result as `last`, and closes the journal.
8. **On failure, rolls back** one step to the last release that passed its
   health check, using the same pull/up/health sequence, with a fresh time
   budget even if the deploy was cancelled. It never retries the failed
   release and never chains rollbacks. If the rollback fails too, or there
   is no previous release (first deploy), it says so in capitals and exits
   non-zero, and a failed rollback leaves its journal open for an operator
   — an agent that keeps trying to fix production unattended is worse than
   one that stops.

Images and files projects run this same sequence (one engine,
`internal/agent/engine.go`, over a compose or a files target); only the
target-specific steps differ.

## Protocol (version 2)

Everything that crosses between the binaries is defined once, in
`internal/protocol` (ADR 0001, section 5):

- **Handshake.** A deploying run (and `j-cicd rollback`) first runs
  `j-cicd-agent hello <project>` in its preflight. It answers with its
  protocol, its version, its `features` (what it supports beyond the
  protocol, e.g. `agent_spec`), the project's kind, components and time
  budgets, and any request in progress. A deploy that uses a feature the
  agent doesn't list fails the preflight with "upgrade it with `j-cicd
  deploy j-cicd-vps-agent`"; `deploy --plan` runs the same handshake
  (read-only), so it shows as a PROBLEM before anything builds. A different protocol fails the run before
  anything is built: `agent on <host> speaks protocol N, this j-cicd speaks
  2: upgrade j-cicd-agent on <host>`. An agent from before the handshake
  has no `hello` and counts as protocol 1. A `deploy.timeout` shorter than
  the agent's worst case (a deploy, its rollback, the pre_swap grace) is
  raised to it (a line in the run log, not a warning: it's always the
  right call), so a slow deploy isn't cut off.
- **Request.** Every deploy and rollback is `j-cicd-agent request` with one
  tar bundle on stdin: `manifest.json` first (request id = the run id,
  operation, project, kind, revision, image refs, and every payload entry
  with its sha256 and size), then the compose file (`compose.yaml`, up to
  1 MiB) and the agent spec (`agent-spec.yaml`, up to 1 MiB), or the
  artifacts (`files/<name>`). The agent refuses a bad
  manifest before reading any payload and checks every entry against its
  declared hash.
- **Result.** The agent writes exactly one JSON object to stdout: the
  outcome (`committed`, `nothing_to_do`, `aborted`, `rolled_back`,
  `failed_in_place`, `rollback_failed`, `uncommitted`, `refused`), the phase
  reached and the one that failed, and per component the release it came
  `from`, went `to` and is `running`. Its logs, and the output of docker,
  compose and `check:`, go to stderr, into the run's log. The run records
  the Result as `agent` and turns the outcome into its failure kind.
- **Cancel.** `j-cicd-agent cancel <project> <request-id>` SIGTERMs the
  process carrying out that request, which rolls back. Each request keeps a
  flocked pid file in `<state_dir>/<project>.requests/` while it runs.

**Upgrading from protocol 1.** A protocol-2 j-cicd can't talk to an older
agent, not even to install a new one over it, so upgrade with the *old*
j-cicd (which still has `run`; the new one calls it `deploy`), in this
order, one right after the other:

1. `j-cicd run j-cicd-vps-agent` (installs the new agent on the VPS).
2. `j-cicd run j-cicd` (installs the new `j-cicd` and `j-cicd-agent` here).

If the order goes wrong, the handshake says "upgrade the agent", and a
hand copy (`scp bin/j-cicd-agent-linux-amd64 st-vps:~/.local/bin/j-cicd-agent`)
gets things moving again.

## Agent spec: settings that ship with the release

A compose project's `services:` (which repository is which compose service
and image variable) and `pre_swap` change with the code: a new service, a
renamed variable, a migration command. Kept only in the host's config they
have to be edited by hand at the moment of the deploy, and a rollback to an
older release runs it with the new settings. So a project can ship them
with each release instead, as `deploy.agent_spec` in `.cicd.yaml`, a file
in the repo:

```yaml
# deploy/agent.yaml
services:
  - name: backend
    image_var: BACKEND_IMAGE
    repository: ghcr.io/jackgraver/st-backend
pre_swap:
  service: migrate
  image_from: backend
  command: ["/app/migrate", "up"]
  timeout: 10m
```

Only those two keys (unknown keys are errors). The host config keeps what
belongs to the host: `compose_file`, `env_file`, `pre_deploy`, `timeout`,
`health_timeout`. The agent stores each release's spec under its hash, as
the `agent-spec` component, like the compose file: a rollback restores the
spec that went with the release it goes back to. A release deployed
without a spec (before the switch, or a project that never uses one) runs
with the host config's `services:`/`pre_swap`, so those can stay in the
host config as the fallback while older releases are in rollback reach,
and be removed afterwards; a compose project with no `services:` in its
config needs a spec in every deploy. A spec that changes, even with the
same images, brings every deployed service up again, like a new compose
file. j-cicd parses the spec in its preflight (and `--plan`), so a typo or
an image with no service fails before the build, and the agent checks it
again before it changes anything.

## pre_swap: migrations and the like

A command the *new* release needs run once, before it serves traffic,
e.g. simple-track's `/app/migrate up`. The agent decides when it runs; the
image decides what it does, so the agent stays migration-agnostic.

```yaml
    pre_swap:
      service: backend                 # run in this service's NEW image
      command: ["/app/migrate", "up"]  # exec form, no shell
      timeout: 10m                     # optional; else only the deploy's timeout
```

Deploy order: pull → `pre_deploy` (backup) → **`pre_swap`** → `up -d` →
health check → rollback on failure. It runs as

```
env BACKEND_IMAGE=<repo@sha256:new> FRONTEND_IMAGE=<pinned> ... \
  docker compose -f <compose_file> --env-file <env_file> \
  run --rm --no-deps -T --name <project>-pre-swap-<time> backend /app/migrate up
```

so it gets the service's environment, networks and env file exactly as
the real deploy does (and the release's compose file, when one is sent).

**In a service the agent doesn't deploy.** `service:` can also name a
compose service that isn't one of the project's `services:`, with
`image_from:` naming the one whose new image it runs in. Use it to keep
what only the command needs out of the long-running container: a
`migrate` service can hold the database owner's credentials so `backend`
never does.

```yaml
    pre_swap:
      service: migrate                 # any service in the compose file
      image_from: backend              # run in backend's NEW image
      command: ["/app/migrate", "up"]
```

```yaml
# docker-compose file
  migrate:
    image: ${BACKEND_IMAGE}            # must use image_from's image_var
    profiles: [tools]                  # so a hand-run `up` never starts it
    environment:
      DATABASE_OWNER_URL: ...
    networks: [app-network]
```

The deploy itself only pulls and starts the project's `services:`, so
`migrate` never runs except as the pre_swap. Before running it the agent
checks, with `docker compose config`, that the service is in the compose
file being deployed and that its `image:` comes out as `image_from`'s
new image; if not, the deploy is aborted with nothing changed (a fixed
tag would otherwise quietly run old code). Everything below applies the
same way, keyed on `image_from`: it is skipped when `image_from` isn't
changing, and a manual rollback runs it in `image_from`'s older image,
with the compose file being rolled back to, so that file must have the
service too. Rolling back to a release from before the service existed
fails at pre_swap, with nothing changed.
`--no-deps` means it never starts or recreates anything else: if the
database isn't running, the command fails rather than compose starting
it. Output streams into the deploy log like every other command's.

- **Non-zero exit or timeout aborts the deploy with no container
  changed** (outcome `aborted`). On timeout (or Ctrl-C) the container is
  stopped with `docker stop -t 30` (SIGTERM, then SIGKILL), since killing
  the compose client alone leaves it running; `docker rm -f` is the
  fallback if that fails. Its name is written to the journal before it
  starts, so if the agent itself dies meanwhile, the next invocation stops
  it the same way.
- **The command should exit promptly on SIGTERM and cancel what it's
  doing.** Killing it isn't enough: Postgres doesn't notice a client that
  died mid-statement until that statement finishes, so a SIGKILLed
  migration keeps running, holding its table locks against the live app,
  before finally rolling back. (Found in acceptance testing: a timed-out
  `ALTER TABLE` + `pg_sleep` kept an `AccessExclusiveLock` after the deploy
  had "aborted".) simple-track's `migrate` cancels its context on SIGTERM,
  and pgx then sends Postgres a cancel request.
- **It is never undone.** If the new release then fails its health check,
  images are rolled back as usual and the command's effects stay. The
  automatic rollback doesn't run it again. For migrations that means the
  previous release must tolerate a schema one step ahead of it (simple-track's
  does: additive changes only, and it logs a warning). Undoing a schema
  change is a deliberate, manual `/app/migrate down`.
- **It is skipped when its service (or `image_from`) isn't changing**
  (e.g. a frontend-only release).
- **A manual rollback runs it** in the *older* image, because a rollback
  is an ordinary deploy of the previous release. For `migrate up` that's a
  no-op (the database is already ahead).

## Manual rollback

For a problem noticed after a deploy passed its health check:
`j-cicd rollback <project>` on the build host (or `R` in the dashboard)
runs `j-cicd-agent rollback <project>` over the same ssh path. The agent
puts each component **the last committed deploy (or rollback) changed** —
recorded explicitly as `last_change` — back on the release it replaced
(components that deploy didn't touch stay put; the compose file goes back
if that deploy changed it),
through the normal deploy sequence: pull, `pre_deploy` (so it's backed up
too), up, health check, and an automatic return to the current release if
the old one doesn't come up healthy. It's recorded in history as a run of
kind `rollback`. Running it again undoes it, since the release rolled back
from becomes the previous one; to go further back, deploy an older commit
tag or digest with `j-cicd-agent deploy`.

If a deploy was **interrupted** (the agent died mid-way), the rollback first
resolves it, and when that puts the release before the interrupted deploy
back, it stops there: that *is* the rollback asked for, and going on to
revert the last committed deploy too would skip a release.

**Only images, the compose file and files are rolled back, never the
database.** If the release being
replaced changed the schema, the older binary meets the newer schema. That
is safe for purely additive changes (new tables, nullable columns) and not
otherwise; the `pre_deploy` backup is the way back for the rest.

Interrupting a deploy (Ctrl-C on the build host, `j-cicd cancel`, or the
run's timeout) rolls back: over ssh j-cicd sends `j-cicd-agent cancel
<project> <request-id>` on a second connection, and a local agent gets
SIGTERM (never SIGKILL); either way j-cicd then waits for the agent's
answer. A dropped SSH connection on its own doesn't abandon a half-finished
rollout: the agent ignores SIGHUP/SIGPIPE and finishes (or rolls back) by
itself, and the run is recorded as `deploy-outcome-unknown`.
A deploy left unfinished by a killed agent is recovered at the next
invocation (ADR 0001, B3/B4).

## Files projects: binaries and systemd services

Not everything ships as an image. A CLI on the build host, or a static
binary run by systemd on the VPS (vpsm's mini-bot), is a **files project**:
the agent config lists `files:` instead of `compose_file`/`services:`, and
the build host's `.cicd.yaml` lists `artifacts:` instead of `images:`. The
deploy gets the same guarantees as a compose one, in the same order:

```
build host                                    agent (VPS, or this machine)
──────────                                    ────────────────────────────
refuse up front if tree is dirty / no commit
steps -> artifacts must exist -> sha256 each
ssh host j-cicd-agent request  ─────────────► lock project
    (bundle on stdin: manifest naming each      receive the files, store each under its hash,
    name@sha256:<hex> + revision, then files)     refuse any that doesn't hash to its ref
                                               resolve an interrupted deploy, if any
                                               preflight: in the store and intact, target dir
                                                 writable, unit known to systemd (else: nothing changed)
                                               keep what's on disk if the agent didn't put it there
                                               pre_deploy
                                               journal: applying
                                               install: write beside, fsync, rename over (atomic)
                                               systemctl restart <unit>; must stay active on the
                                                 same main pid, restart counter unchanged, for settle
                                               check: command must exit 0
                                                 ok     -> commit, exit 0
                                                 failed -> put the previous files back, restart,
                                                           settle, check; exit 1
```

- **Content-addressed, like digests.** A release of a file is its sha256.
  Every release the agent installs is kept in
  `<state_dir>/<project>.files/<sha256>/<name>` (current and previous;
  older ones are pruned), and is re-hashed on its way into place, so a
  corrupted store copy is refused rather than installed. Rollback needs
  nothing from the build host, and `j-cicd-agent deploy <project>
  name@sha256:<hex>` (no stdin) re-deploys any stored release.
- **Atomic replace, not `cp` or `go install`.** The new file is written
  next to the target and renamed over it. A running process keeps its old
  inode, nothing ever executes half a file, and the agent can replace its
  own binary (or j-cicd's) mid-run.
- **Even the first deploy can be undone.** A file at the target path that
  the agent didn't install (what was there before the first deploy, or a
  hand-copied hotfix since) is stored and recorded as the release to roll
  back to, shown as `[adopted]` in `status` (`origin: adopted` in the
  state), instead of being lost. A crash mid-install is *not* drift: the
  journal says the agent was installing, so recovery puts the previous
  files back before this check ever looks.
- **"Active" is not "healthy".** A service that crashes on start is
  restarted by systemd and reads `active` again a second later. After its
  restart the unit must stay active on one main PID, with `NRestarts`
  unchanged, for `settle` (default 10s), within `health_timeout`; a
  `failed` unit or one in `auto-restart` fails at once. The unit's last
  journal lines go into the deploy log on failure.
- **check:** is an exec-form command run after the restart (or right after
  the install, for a CLI with no unit), with `J_CICD_PROJECT` and
  `J_CICD_REVISION` set. Exit non-zero and the deploy rolls back. Typical:
  the binary's `version` must print the revision it was built from.

```yaml
projects:
  - name: mini-bot
    files:
      - name: mini-bot                # = artifacts: name in .cicd.yaml
        path: /opt/vpsm/bin/mini-bot  # absolute; its directory must be writable by the agent
        mode: "0755"                  # optional, default 0755
    systemd:                          # optional
      unit: mini-bot.service
      scope: system                   # default; "user" for systemctl --user
      settle: 15s                     # default 10s
    # check: ["/opt/vpsm/bin/mini-bot", "--version"]   # optional exec-form command
    health_timeout: 60s               # bounds settle + check, as for compose
    pre_deploy: ...                   # optional, as for compose (run from the agent's cwd)
```

**Privileges.** The agent stays an unprivileged user. Two things need
care for a service that runs as root:

1. The binary's directory must be writable by the agent (the atomic
   rename needs it), so it can't be `/usr/local/bin`. Use a directory the
   deploy user owns (`/opt/vpsm/bin`), point the unit's `ExecStart` there,
   and symlink `/usr/local/bin/<name>` to it if it should be on `PATH`.
2. Restarting a system unit: a non-root agent runs `sudo -n systemctl
   restart <unit>` (never prompting), so add exactly that to sudoers:
   `deploy ALL=(root) NOPASSWD: /usr/bin/systemctl restart mini-bot.service`.
   vpsm's `install.sh <host-id> <pull-user> <deploy-user>` sets up both.

Either way the deploy user then decides what root executes, so it should
be a user that could already become root (docker group, sudo) — that is
true of any compose deploy user too.

### Local deploys

`deploy: {local: true}` runs the agent on the build host itself
(`sh -c "<command> deploy ..."`, no ssh), with its own config — which is
how j-cicd installs itself and the vpsm CLIs into `~/.local/bin`:

```yaml
# ~/.config/j-cicd-agent.yaml on the build host
state_dir: /home/you/.local/state/j-cicd-agent
projects:
  - name: j-cicd
    files:
      - {name: j-cicd, path: /home/you/.local/bin/j-cicd}
      - {name: j-cicd-agent, path: /home/you/.local/bin/j-cicd-agent}
    check: ["sh", "-c", "for b in j-cicd j-cicd-agent; do /home/you/.local/bin/$b version | grep -qF -- \"$J_CICD_REVISION\" || { echo \"$b does not report $J_CICD_REVISION\" >&2; exit 1; }; done"]
```

and in the project's `.cicd.yaml`:
`deploy: {local: true, command: J_CICD_AGENT_CONFIG=$HOME/.config/j-cicd-agent.yaml j-cicd-agent}`.
The binary that runs the deploy is the *installed* agent, so the first
agent that understands artifacts has to be installed by hand once
(`GOBIN=~/.local/bin go install ./cmd/...`); after that each release
installs the next. The same goes for the agent on the VPS
(`.cicd-vps-agent.yaml`): copy it by hand once, and from then on
`j-cicd deploy j-cicd-vps-agent` has the running agent replace itself.

## Interrupted deploys and recovery

The design is [ADR 0001](docs/adr/0001-deploy-state-machine.md). Every
point where the agent can die (OOM, `kill -9`, a reboot, a killed local
deploy) has a defined recovery, because the journal records how far the
deploy got before each step starts. The next invocation that takes the
lock — `deploy`, `rollback` or `recover` — resolves it first:

| Journal phase | What may have happened | Recovery |
|---|---|---|
| `received`, `staged` | nothing live changed | closed as `aborted` |
| `pre_deployed` | `pre_deploy` ran; a `pre_swap` container may still run | stop that container, `aborted` |
| `applying` | some or all components may be on the new release | put the previous releases back, health-check them: `rolled_back` (or `rollback_failed`) |
| `healthy` | the new release passed its full health check; only the commit is missing | check it once more: commit if it passes, else roll back |
| `rolling_back` | a rollback was under way | run it again (it's idempotent) |
| `rollback_failed` | a rollback failed | never retried unattended: `rollback` retries it once, a `deploy` replaces it (a forward fix), `recover` only reports it |

A deploy is never rolled *forward* from `applying` on the strength of one
check at recovery time; it is from `healthy`, where only the bookkeeping
was missing.

- `j-cicd-agent status` shows an unfinished operation: **IN PROGRESS** if
  its lock is held (with pid and phase), **INTERRUPTED** if not (with what
  recovery will do), or **ROLLBACK FAILED**. It never writes anything.
- `j-cicd-agent recover <project>` (or `--all`) resolves interrupted
  deploys without starting a new one. It exits non-zero only when
  something still needs an operator.
- **Boot-time recovery** (optional): `contrib/j-cicd-agent-recover.service`
  is a oneshot system unit that runs `j-cicd-agent recover --all` after
  `docker.service`, so a deploy a reboot interrupted is resolved at boot
  rather than at the next deploy. Set its `User=` and paths to the agent's
  and `systemctl enable` it. Without it nothing is lost: the journal stays
  open and `status` shows it.
- `pre_deploy` must be safe to interrupt: a backup killed half-way is left
  for the hook to cope with, as before.

## State

One JSON file per project, `<state_dir>/<project>.json`, replaced
atomically (temp file, fsync, rename, fsync of the directory) on every
phase:

```json
{
  "version": 2,
  "components": {
    "backend": {
      "current":  {"ref": "ghcr.io/jackgraver/st-backend@sha256:c40f...", "tag": "7fc0b4b12345", "since": "2026-11-15T22:57:19Z", "origin": "deployed"},
      "previous": {"ref": "ghcr.io/jackgraver/st-backend@sha256:9a1f...", "tag": "51d2a0e9c3f7"}
    },
    "compose-file": {
      "current":  {"ref": "sha256:3f2a...", "since": "2026-11-15T22:57:19Z", "origin": "deployed"},
      "previous": {"ref": ""}
    }
  },
  "last_change": {"request_id": "...", "operation": "deploy", "changes": [
    {"component": "backend", "from": {"ref": "...@sha256:9a1f...", "tag": "51d2a0e9c3f7"}, "to": {"ref": "...@sha256:c40f...", "tag": "7fc0b4b12345"}}
  ]},
  "last": {"request_id": "...", "operation": "deploy", "outcome": "committed", "phase_reached": "healthy", "finished": "2026-11-15T22:57:19Z"},
  "journal": null
}
```

A *component* is a compose service, a file, or the project's compose file
(`compose-file`; `""` is the file named in the agent config). `current` is
the last release that passed its health check (or was adopted from disk):
what runs, and what the next deploy replaces. `previous` is always a former
`current`, so a release that was only attempted is never a rollback target.
`last_change` is what `rollback` reverts; `last` is how the last operation
ended (`committed`, `nothing_to_do`, `aborted`, `rolled_back`,
`failed_in_place`, `rollback_failed`, `uncommitted`); `journal` is the
operation in progress, or one that was interrupted. `j-cicd-agent status`
prints all of it, showing each release as its commit tag plus a short
digest.

**Upgrading from the v1 format** (`services:` with `current_tag`,
`last_result`, ...) needs nothing: a v1 file is read and migrated in
memory, `last_change` is inferred by v1's own rule (the services, and the
compose file, sharing the latest `current_since`), so the first rollback
after the upgrade does what it would have done before. The next deploy,
rollback or recovery writes v2, first keeping the old file as
`<project>.json.v1`. `status` reads either and writes neither. An agent
that finds a state version newer than it knows refuses to act rather
than guess at a journal it can't read (this matters if a files rollback
puts an older agent in place).

## Setup

### On the VPS

1. **Install the binary, once.** Build it on any machine with Go:
   `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o j-cicd-agent ./cmd/j-cicd-agent`,
   then copy it to `/usr/local/bin/j-cicd-agent`. This is for the first
   install only. Upgrades go through j-cicd: the agent is a files project
   (`.cicd-vps-agent.yaml`, registered as `j-cicd-vps-agent`; see
   [Files projects](#files-projects-binaries-and-systemd-services)), so `j-cicd deploy j-cicd-vps-agent`
   has the running agent install, check and, on failure, roll back its
   successor. A project that needs a newer agent (a new config key, a new
   protocol) deploys after that, not after a hand-built copy.
2. **A deploy user** that can run docker (e.g. in the `docker` group). Docker
   socket access is root-equivalent; that's unavoidable for something that
   drives compose, and is why the agent is kept small and separate.
3. **Registry login with `read:packages` only**, as that user:
   `docker login ghcr.io`. The VPS never pushes, so a compromised VPS can't
   publish images; only the build host holds `write:packages`.
4. **Parameterise the compose file's images**, e.g.
   `image: ${BACKEND_IMAGE:-ghcr.io/jackgraver/st-backend:latest}`.
   `docker-compose.vps.yml` in simple-track already does this.
5. **`/etc/j-cicd-agent.yaml`** (or point `$J_CICD_AGENT_CONFIG` / `--config`
   elsewhere):

   ```yaml
   state_dir: /var/lib/j-cicd-agent   # default; must be writable by the deploy user
   projects:
     - name: simple-track             # matches deploy.project (default: name:) in .cicd.yaml
       compose_file: /opt/simple-track/docker-compose.vps.yml
       env_file: /opt/simple-track/.env   # optional, passed as --env-file
       health_timeout: 90s            # default 90s; ~ start_period + interval × retries + slack
       timeout: 15m                   # default 15m; bounds pull + up + health wait
                                      # (a rollback, and recovery, get a fresh 15m)
       pre_deploy: /usr/local/bin/backup-db  # optional; sh -c from the compose dir, before
                                      # containers change; non-zero exit cancels the deploy
       pre_swap:                      # optional; see "pre_swap" above
         service: backend             # or an untracked service, with image_from:
         command: ["/app/migrate", "up"]
         timeout: 10m
       services:                      # optional with deploy.agent_spec (see "Agent spec");
                                      # then these apply only to releases without a spec
         - name: backend              # compose service name
           image_var: BACKEND_IMAGE   # variable the compose file interpolates
           repository: ghcr.io/jackgraver/st-backend
         - name: frontend
           image_var: FRONTEND_IMAGE
           repository: ghcr.io/jackgraver/st-frontend
   ```

   Unknown keys are errors, like `.cicd.yaml`. A repository may map to only
   one service, and an image variable to only one service.

### On the build host

1. An SSH key that can log in as the deploy user non-interactively, and the
   VPS's host key already in `known_hosts` (`BatchMode=yes` won't prompt to
   accept it). Ports, keys and jump hosts go in `~/.ssh/config`.
2. A `deploy:` section in the project's `.cicd.yaml`:

   ```yaml
   deploy:
     host: deploy@vps.example.com    # required; user@host or ~/.ssh/config alias
     command: j-cicd-agent           # optional; e.g. /usr/local/bin/j-cicd-agent
     project: simple-track           # optional; defaults to name:
     images: [backend, frontend]     # optional; defaults to every images: entry
     timeout: 10m                    # optional; defaults to the top-level timeout
     compose_file: docker-compose.vps.yml  # optional; sent with each release
     agent_spec: deploy/agent.yaml   # optional; services: and pre_swap, sent with each release
   ```

Leave `tags:` out of deployed images (the default tags include the
commit), and set `branch:` (a deploy ships a commit of it). How to run and
plan deploys is in the operating guide (`j-cicd guide`).

## Not done yet

- **Restricting the SSH key.** Today the deploy key is a normal login. A
  `command="..."` forced command in `authorized_keys` that only allows
  `j-cicd-agent request` (plus `hello` and `cancel`) would limit a stolen
  build-host key to "deploy a digest of a configured repository". The
  single machine entry point and its strict manifest validation are the
  groundwork for that.
- **Asking after a lost answer.** When no Result arrives
  (`deploy-outcome-unknown`), j-cicd doesn't yet ask the agent by request
  id what happened; `j-cicd-agent status` on the host says.
- **vpsm event reporting**, so deploys appear on the same timeline as the
  metrics they affect.
- **Multi-host.** One `deploy:` host per project for now.
- **Shipping unit files.** A files deploy replaces binaries; changes to a
  systemd unit itself still go through the host's own install script.
