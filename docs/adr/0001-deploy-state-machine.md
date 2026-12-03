# ADR 0001: Agent deploy state machine, protocol and transport

- **Status:** Accepted (2026-12-03; open questions decided at the end)
- **Date:** 2026-12-03
- **Ticket:** j-cicd-2. Implemented by j-cicd-3 (engine, journal, recovery)
  and j-cicd-4 (protocol, bundle, transport, handshake).
- **Affects:** `internal/agent`, `cmd/j-cicd-agent`, `internal/pipeline`
  (deploy stage), a new `internal/protocol` and a new `internal/transport`.
  Breaks the agent protocol and the agent's state file format.

## Context

The deploy path is the riskiest code in j-cicd. It is the only code that
changes production, it runs on a machine the build host can't see, and a
mistake in it doesn't show up as a red build. It shows up as a rollback
that quietly goes to the wrong release weeks later.

### How a deploy works today

`j-cicd run` ends with a deploy stage (`Pipeline.runDeploy` in
`internal/pipeline/deploy.go`) that runs `ssh -o BatchMode=yes <host>
j-cicd-agent deploy <project> <refs>...`, or `sh -c` for `deploy.local`
(`agentCommand`). The agent (`cmd/j-cicd-agent/commands.go`, `cmdDeploy`)
dispatches to one of two parallel implementations:

- **Images** (`internal/agent/agent.go`): `Agent.Deploy` takes the project's
  `flock` (`Agent.locked`, `lock_unix.go`), loads
  `<state_dir>/<project>.json` (`LoadState`, `state.go`), stores the compose
  file if one was sent (`storeCompose`), then `deploy()` pulls and pins
  digests (`pull`), runs `pre_deploy` (`preDeploy`) and `pre_swap`
  (`preSwap`, `preswap.go`), runs `compose up -d --no-deps` and waits for
  healthchecks (`start`, `waitHealthy`), and **only then** updates and saves
  the state (`st.save`). On failure it rolls back one step (`rollback`) and
  saves again.
- **Files** (`internal/agent/files.go`): `Agent.DeployFiles` receives a tar
  on stdin into a content-addressed blob store (`receive`, `storeBlob`),
  then `deployFiles()` preflights (`preflightFiles`), adopts drift
  (`reconcile`), runs `pre_deploy`, installs atomically (`installAll`,
  `install`), restarts the unit and waits for it to settle, runs `check:`
  (`activate`, `restartUnit`, `waitSettled` in `systemd.go`), and **only
  then** saves the state. On failure `autoRollbackFiles` puts the previous
  files back.

The state file holds, per service or file, `current` (last healthy
release), `previous`, their tags, `current_since`, and a human-readable
`last_result` string (`resultHealthy`, `resultRolledBack`, ... in
`state.go`). A manual rollback (`Agent.Rollback`, `rollbackFiles`) finds
"what the last deploy changed" by looking for the services whose
`current_since` equals the latest one (`lastDeployed`, `lastDeployedFiles`),
and redeploys their `previous`.

### The gap

Progress through a deploy is a position in a Go function. Nothing on disk
says a deploy is under way, so a deploy that stops between "changed what's
running" and `st.save` leaves no trace.

The concrete failure: release A is current, Z is previous. A deploy of B
runs `compose up` (`Agent.start`) and the agent dies before
`st.save` in `deploy()`: OOM kill, VPS reboot, `kill -9`, or (as shown
below) a routine Ctrl-C of a local deploy. B is running. The state still
says `current=A, previous=Z`, with A's `current_since`. A later `j-cicd
rollback` asks `lastDeployed` for the services A changed and redeploys Z.
The release the operator wanted to return to, A, is skipped, and nothing
reports an error. Worse, a service B changed that A didn't stays on B,
because `lastDeployed` only looks at A's services.

Files projects have the same hole in a different shape. If the agent dies
after `installAll` and before the save, B is on disk and state says A. The
next deploy's `reconcile` sees a file it didn't record, assumes someone
edited it by hand, and adopts B as `current` with the tag `untracked`. So
a release that never passed its check becomes a rollback target, and A
drops out of the history.

`last_result` can't fix this. It is a display string, it's written at the
same moment as everything else, and it describes per-service outcomes, not
the deploy as a whole.

The protocol has problems of its own (j-cicd-4). The compose file travels
base64-encoded inside the ssh command line, capped at 64 KiB on both sides
(`maxComposeFile` in `pipeline/deploy.go`, `maxCompose` in
`cmd/j-cicd-agent/commands.go`) because the kernel limits one argument to
128 KiB. Refs are formatted on one side and parsed with separate regexes
on the other (`ArtifactResult.Ref` in `pipeline/artifacts.go`;
`digestRef`/`tagName` in `agent.go`; `fileRef` in `files.go`). And the
build host gets back only an exit code and prose, so a run can't tell
"failed and rolled back cleanly" from "rollback failed, production needs a
human".

## Crash-point table

The design goal is that **every point where the agent or the build host
can die has a defined recovery**. The table first records what the
current code does at each point, so the design has to answer each row.
"Today" means the code at the commit this ADR was written against
(`666b9fe`).

Notation: A is the current release, Z the previous one, B the release being
deployed.

### Agent dies (SIGKILL, OOM, reboot) during an image deploy

| # | Point (code) | What's running | State file | Today, on the next invocation | Defined recovery (this design) |
|---|---|---|---|---|---|
| C1 | Waiting for the lock (`lockFile`) | A | unchanged | Nothing to do. The kernel drops the `flock`. | Same. No journal exists yet. |
| C2 | After `storeCompose`, before the pull (`Agent.Deploy`) | A | unchanged; an orphan `<project>.compose/<hash>.yml` | Orphan pruned at the next successful deploy (`pruneCompose`). | Same. Prune's keep set comes from committed state plus the open journal. |
| C3 | `compose pull` / `repoDigest` (`pull`) | A | unchanged; the attempt isn't recorded at all | Nothing. The attempt left no trace. | Journal at `received`: abort, recorded as `aborted (interrupted)`. |
| C4 | `pre_deploy` running (`runPreDeploy`) | A (the backup may be half-written) | unchanged | Nothing. | Journal at `staged`: abort. A half-written backup is the hook's concern; AGENT.md will say `pre_deploy` must be safe to interrupt. |
| C5 | `pre_swap` running (`preSwap`) | A. **The `compose run` container keeps running**: killing the compose client doesn't stop it, and `stopPreSwap` only runs on the hook's own timeout. | unchanged | Nothing. The migration runs on unobserved. | Journal at `pre_deployed`, holding the container name: stop it (`stopPreSwap`: SIGTERM, grace, rm), then abort. Database changes stay, as today. |
| C6 | `compose up -d --no-deps` (`start`) | Some services on B, some on A | `current=A, previous=Z` | **Bug.** `rollback` reverts A's services to Z (skipping A) and leaves B's other services on B. `deploy C` works from A, so it's correct by accident. | Journal at `applying`: revert B's services to their `from` (A), wait for healthy, record `rolled_back`. |
| C7 | Health wait (`waitHealthy`) | B, healthy or not | as C6 | as C6 | as C6 |
| C8 | Health passed, before `st.save` returns (`deploy`) | B, healthy | as C6 | **The motivating bug**, as C6. | Journal at `healthy`: check `to` again (`Target.Healthy`). Commit B if it still passes, otherwise revert as C6. |
| C9 | Health passed, `st.save` **fails** (disk full, read-only fs) | B, healthy | as C6 | Returns `deploy succeeded but recording it failed`, exit 1. The build host records the deploy as failed (`deployed: false`) while B is serving. | The journal still says `healthy`, which is honest. Result `uncommitted`, exit 1. The next invocation commits as C8. No further live changes are made while the state can't be written. |
| C10 | `pruneCompose` after the save | B | committed | Harmless. | Harmless. Prune runs after commit and only removes what the state doesn't name. |
| C11 | Auto-rollback running (`rollback`) | Mixed A/B | as C6; the rollback's `last_result` is only in memory | As C6: the failed deploy and its rollback leave no trace. | Journal at `rolling_back`: revert to `from` again (it's idempotent), then record `rolled_back` or `rollback_failed`. |
| C12 | `st.save` fails after the rollback | A (or mixed if the rollback failed) | stale `last_result` | Logged as a warning and ignored. | The journal says `rolling_back`, so the next invocation re-runs the revert (a no-op if A is up) and records it. |

### Agent dies during a files deploy

| # | Point (code) | What's on disk / running | State file | Today | Defined recovery |
|---|---|---|---|---|---|
| F1 | Receiving the tar (`receive`, `storeBlob`) | A | unchanged; **a leftover `.incoming-*` temp file in `<project>.files/`** (the deferred `os.Remove` doesn't run on SIGKILL) | The temp file is never removed. `pruneBlobs` skips non-directories. | No journal yet (the bundle is received before it's written). Prune also removes stale `.incoming-*` files. |
| F2 | `preflightFiles` / `reconcile` | A | unchanged; `reconcile`'s adoption is only in memory | Nothing. | Journal at `received`: abort. |
| F3 | `pre_deploy` | A | unchanged | Nothing. | as C4 |
| F4 | `installAll` part-way | Some files B, some A. The unit still runs the old process (renames keep its inode) | `current=A` | **Bug.** The next deploy's `reconcile` adopts the B files as `untracked`, so they become a rollback target. `rollback` goes to Z and skips A. A `.<name>.j-cicd-*` temp file may be left beside the target (e.g. in `~/.local/bin`). | Journal at `applying`: `Target.Abandon` removes the temp files, revert installs A and restarts, then health check and record. Recovery runs before `reconcile`, so the crash is never mistaken for drift. |
| F5 | After install, during `restartUnit` / `waitSettled` / `check:` | B on disk; A or B running. **If the unit was never restarted, B is latent** and starts at the next reboot without having been checked. | `current=A` | As F4. | as F4 |
| F6 | `activate` passed, before `st.save` | B, healthy | `current=A` | The next deploy adopts B as `untracked`. | Journal at `healthy`: check again, then commit (as C8). |
| F7 | `autoRollbackFiles` running | Mixed | as F4 | As F4. | as C11 |
| F8 | `pruneBlobs` after the save | B | committed | Harmless. | Harmless. |

### The build host or the connection dies

| # | Event | What actually happens today | Defined behaviour |
|---|---|---|---|
| B1 | The ssh connection drops mid-deploy | The agent carries on: `deployContext` ignores SIGHUP and SIGPIPE, and it either finishes or rolls back. Its log writes to the closed stderr fail silently. ssh exits 255, so the run fails as `deploy`, `deployed: false`, even if the agent then committed B. The outcome is lost unless someone runs `j-cicd-agent status` by hand. | No Result arrived, so the outcome is `unknown` (failure kind `deploy-outcome-unknown`). The Result is also persisted as `last` under the request id, so the build host makes one `status --json --request <id>` call over a fresh connection and reports what really happened. |
| B2 | The link dies without a FIN (peer vanished) | `BatchMode=yes` is the only ssh option, with no keepalive, so the build host waits until `deploy.timeout` (by default the top-level timeout, 60m). | The ssh transport sets `ServerAliveInterval=15`, `ServerAliveCountMax=4`, so a dead link is noticed in about a minute. Then as B1. |
| B3 | Build host Ctrl-C, `j-cicd cancel`, or a run timeout, **ssh** | `execx` SIGKILLs ssh's process group (`runner_unix.go`). The remote agent gets no signal (there's no pty, and SIGHUP is ignored anyway), so it **finishes the deploy** rather than rolling back. AGENT.md says "Interrupting a deploy (Ctrl-C on the build host, or the run's timeout) still rolls back". That is not true over ssh. | Cancellation is delivered explicitly: the transport sends `j-cicd-agent cancel <project> <request-id>` over a second connection. The agent SIGTERMs the journal's pid, which rolls back as SIGTERM does today. The build host then waits up to the agent's rollback budget for the Result. |
| B4 | Build host Ctrl-C / cancel / timeout, **`deploy.local`** | `execx` SIGKILLs the process group of `sh -c "<command> deploy ..."`, **which includes the agent**. The agent dies with no rollback, so every row C3–C12 / F2–F7 can be reached by a routine Ctrl-C. This is the easiest crash in the table to trigger. | The local transport starts the agent in its own session, never SIGKILLs it, and cancels with SIGTERM, then waits as in B3. |
| B5 | `j-cicd` itself is SIGKILLed or OOM-killed, or the build host reboots | The ssh child is orphaned and exits at its next write (EPIPE). The agent finishes on its own. The run is later marked `interrupted` (`store`). With `deploy.local`, a build-host reboot kills the agent, as in C/F. | The agent finishes on its own. The next `j-cicd` invocation can read `last` by request id. A local agent killed by the reboot is recovered at its next invocation. |
| B6 | `deploy.timeout` on the build host is shorter than the agent's worst case | The agent's worst case is `timeout` (default 15m) plus a fresh rollback budget of the same size plus the `pre_swap` stop grace. Nothing checks this, so a short `deploy.timeout` produces B3 (ssh) or B4 (local) by design. | The handshake (see Protocol) reports the agent's budgets. When `deploy.timeout` can't cover them, the build host waits for the agent's worst case plus a minute instead, and warns. A slow deploy is never cut off mid-way, and a hung one is still caught. |

### Storage failures

| # | Event | Today | Defined behaviour |
|---|---|---|---|
| S1 | Disk full / EROFS on the state write | After a deploy, see C9. On the untouched and failure paths it is only a warning (`recordUntouched`, `recordFilesUntouched`, the rollback path in `deploy`). | **No write, no act.** If the journal can't be written before a step, that step doesn't run. Before `applying` the deploy aborts with nothing changed. After that, a failed write is safe, because the recovery for `applying`, `healthy` (when it fails its check again) and `rolling_back` is the same revert, so the phase already on disk still describes what to do. |
| S2 | Power loss just after a state write | `State.save` fsyncs the temp file but not the directory after the rename, so the rename may not be durable. | The state store fsyncs the directory after the rename (`syncDir` already exists in `files.go`). |
| S3 | Power loss after storing a compose file | `storeCompose` doesn't fsync before the rename, so the stored file can come back empty while the state names it. | Everything in the store is fsynced before the rename and re-hashed before use, as `install` already does for blobs. |
| S4 | Corrupt or unreadable state file | `LoadState` fails: `corrupt state file`. | Unchanged: refuse and say so. Atomic writes (S2) make this a hardware or operator problem, not a crash. |

## Decision

### 1. A journal, written ahead of every step

Each project's state file gets an optional **journal**: the operation in
progress, its id, the phase it has reached, and for every component it
touches the release it is moving `from` and `to`. A *component* is one
compose service, one file, or (new) the project's compose file. The journal
lives **in the same file** as the committed state. That way one atomic
rename can both close the journal and advance `current`/`previous`, so
there is never a moment when the two disagree on disk.

The rule is write-ahead: **a phase is persisted before the step that
follows it starts**. After a crash, the recorded phase bounds what can have
happened to the live system, and each phase has exactly one recovery.

### 2. Phases and transitions

```mermaid
stateDiagram-v2
    [*] --> Received: lock, bundle verified,\njournal created
    Received --> Staged: stage\n(pull + pin / preflight + reconcile)
    Received --> Aborted: stage failed
    Staged --> NothingToDo: nothing changed
    Staged --> PreDeployed: pre_deploy ok
    Staged --> Aborted: pre_deploy failed
    PreDeployed --> Applying: pre_swap ok (or none)
    PreDeployed --> Aborted: pre_swap failed\n(container stopped)
    Applying --> Healthy: apply + health wait ok
    Applying --> RollingBack: apply or health failed,\ncancelled, or timed out
    Healthy --> Committed: atomic commit
    Healthy --> RollingBack: re-check failed\n(recovery only)
    RollingBack --> RolledBack: revert + health ok
    RollingBack --> RollbackFailed: revert or health failed
    RollingBack --> FailedInPlace: no from release\n(first deploy)
    Aborted --> [*]
    NothingToDo --> [*]
    Committed --> [*]
    RolledBack --> [*]
    FailedInPlace --> [*]
    RollbackFailed --> [*]: journal stays open
```

Journal phases (persisted) and terminal outcomes (the write that closes
the journal) are deliberately different things:

| Phase (persisted) | True when written | Next step, which may be part-done after a crash | Live system may differ from `from`? | Recovery |
|---|---|---|---|---|
| `received` | Lock held, request valid, bundle stored and verified | `Target.Stage` | No | Abort: close the journal as `aborted` |
| `staged` | Plan fixed: changed components with resolved `to` (digests, hashes) and `from` | `pre_deploy` | No (the hook may have side effects) | Abort |
| `pre_deployed` | `pre_deploy` passed. The `pre_swap` container name is recorded first. | `pre_swap` | No (the database may have migrated) | `Target.Abandon` (stop the container), then abort |
| `applying` | Written immediately before the first live change | `Target.Apply`, then `Target.Healthy(to)` | **Yes**, partly or fully | `Target.Abandon`, `Target.Revert(from)`, `Target.Healthy(from)`, close as `rolled_back` / `rollback_failed` |
| `healthy` | `to` passed the full health wait | The commit write | Yes, `to` is up and passed | `Target.Healthy(to)` again (one bounded check). Commit if it passes, otherwise go to `rolling_back` |
| `rolling_back` | The deploy failed; reverting | `Target.Revert(from)`, `Target.Healthy(from)` | Yes | Same as `applying` (revert is idempotent) |
| `rollback_failed` | The revert or its health check failed | none: needs an operator | Yes, unknown | Not automatic (see below) |

| Outcome (closes the journal) | Committed `current` afterwards | Exit |
|---|---|---|
| `committed` | `to` (and `previous` = `from`) | 0 |
| `nothing_to_do` | unchanged | 0 |
| `aborted` | unchanged; nothing live was changed | 1 |
| `rolled_back` | unchanged (`from` is running again) | 1 |
| `failed_in_place` | unchanged; components with no `from` (a first deploy) keep running `to`, which never passed and is never recorded as `current` | 1 |
| `rollback_failed` | unchanged; **the journal stays open** | 1 |

Why roll *back* from `applying` but roll *forward* from `healthy`?
Rolling forward at `applying` would mean committing a release that never
got its full health wait, on the strength of one check at recovery time.
And the build host has already reported that run as failed or unknown. At
`healthy`, on the other hand, the release passed exactly the checks a
successful deploy requires, and the only thing missing is the bookkeeping.
Rolling it back would undo a good deploy because of a crash in a single
`rename`. The re-check guards against the release having died since.

**Recovery runs first, always.** Every invocation that takes the lock
(`deploy`, `rollback`, and a new `recover`) looks for an open journal
before doing anything else and resolves it as the table says. Only then
does it start its own operation, from committed state. Two cases get
special handling:

- **`rollback` with an interrupted deploy.** If recovery resolved the
  interrupted deploy by reverting it, the live system is already back on
  the last committed release. That *is* the rollback the operator asked
  for, so the operation stops there with outcome `rolled_back` and
  `recovered` set in the Result. Going on to revert the last committed
  deploy too would skip a release, which is the very bug this ADR fixes.
  If recovery rolled *forward* (`healthy` → committed), the requested
  rollback then reverts that deploy as usual.
- **`rollback_failed`.** This keeps today's policy that an agent which
  keeps trying to fix production unattended is worse than one that stops,
  so nothing retries on its own. But the next invocation is someone's
  explicit request, not an unattended loop. A `rollback` retries the
  revert to `from` once. A `deploy` is allowed: a forward fix is usually
  the way out when `from` can't come back (an image pruned from the
  registry, a migrated schema). It starts from committed state, and its
  `from` is the last committed release. Its journal replaces the
  `rollback_failed` one (I5 allows only one), and the replaced journal is
  kept in `last` and reported in the Result's `recovered` with outcome
  `superseded`, so the failure isn't lost. A `rollback` that retries
  reports the open `rollback_failed` the same way.

`status` doesn't take the lock. It reads the journal and probes the lock
with `LOCK_NB`. If the lock is held, the operation is **in progress**
(along with the pid and phase). If it's free and a journal is open, the
operation was **interrupted** and will be recovered by the next
invocation.

### 3. Invariants

These are what the fault-injection tests (section 7) assert after every
crash and recovery:

- **I1. Committed means verified.** Every committed `current` passed the
  health check of the deploy that committed it, or was adopted from disk
  by `reconcile`, which is recorded as `origin: adopted`. `previous` is
  always a former `current`. A release that was only attempted is never
  a rollback target.
- **I2. The state never claims a release that isn't running, unless the
  journal says a transition is in progress.** If no journal is open, then
  for every component the committed `current` is what is running (or on
  disk), apart from out-of-band changes, which `reconcile` detects for
  files.
- **I3. Write-ahead.** At any instant, the live system differs from the
  journal's `from` only in ways the recorded phase allows (see the
  "may differ" column).
- **I4. Rollback reverts the most recent change to the live system.** If
  a deploy was interrupted, that deploy is reverted first. Otherwise
  `rollback` reverts the last committed operation, which is recorded
  explicitly as `last_change` instead of being inferred from equal
  timestamps. No release is skipped.
- **I5. One operation at a time.** There is at most one journal per
  project, and it's written only with the project's `flock` held. An open
  journal with the lock free means the operation was interrupted.
- **I6. Everything referenced is stored.** Every compose file and blob
  named by committed state or by the open journal exists in the store and
  hashes to its name. Pruning keeps exactly that set.
- **I7. Recovery is idempotent.** Recovering twice gives the same result
  as recovering once, so a crash during recovery is just another crash
  point.
- **I8. Result and record agree.** The Result printed on stdout equals the
  `last` record persisted for that request id.

### 4. Engine and targets

The engine owns everything that is the same for both kinds of project.
Targets own only what touches docker or the filesystem.

**Engine** (`internal/agent/engine.go`): the lock; loading and saving state
and the journal (`journal.go`, a state store with fsync and directory
fsync); recovery (`recover.go`); `pre_deploy` (it's already shared as
`runPreDeploy`) and *when* `pre_swap` runs; time budgets (the deploy
budget, a fresh budget for the revert from `context.WithoutCancel`, the
same budget for recovery); rollback policy (one step back, never retry the
failed release, never chain rollbacks, stranded components fail in place);
pruning (it computes the keep set, and the target deletes); and building
the Result.

**Target** (`internal/agent/target.go`), implemented by `composeTarget`
(from `agent.go` and `preswap.go`) and `filesTarget` (from `files.go` and
`systemd.go`):

```go
// A Target applies releases of one project's components to the live system.
// Every method may be called again after a crash, so all of them are
// idempotent with respect to the live system.
type Target interface {
	// Kind is protocol.KindImages or protocol.KindFiles.
	Kind() protocol.Kind

	// Stage turns the requested releases into a plan without changing
	// anything live. Compose: pull, pin each tag to its digest, include
	// the compose file as a component. Files: check that the blobs are
	// stored, that the target dirs are writable and the unit is loaded,
	// then reconcile (drift adoption, which may set a component's From).
	// Components already running their To are left out of the plan.
	Stage(ctx context.Context, committed Releases, want []protocol.Release) (Plan, error)

	// PreSwapName is the name of the container PreSwap will use, or "" if
	// the plan doesn't run it. The engine records it before calling PreSwap.
	PreSwapName(p Plan) string
	// PreSwap runs the pre_swap hook in the new release.
	PreSwap(ctx context.Context, p Plan) error

	// Apply makes the live system run p's To releases. It may stop
	// part-way: on error, cancellation, or a crash.
	Apply(ctx context.Context, p Plan) error
	// Healthy waits until the given releases are up and pass their checks
	// (compose healthchecks; unit settle + check:), within health_timeout.
	Healthy(ctx context.Context, rs Releases) error
	// Revert makes the live system run p's From releases again, whatever
	// state Apply left it in. It doesn't check health; the engine calls
	// Healthy afterwards.
	Revert(ctx context.Context, p Plan) error

	// Abandon cleans up what an interrupted step leaves outside the live
	// system: a pre_swap container, install temp files next to a target.
	Abandon(ctx context.Context, j *Journal) error
	// Prune deletes stored releases (compose files, blobs, stale temp
	// files) that aren't in keep.
	Prune(keep Releases) error
}

// Plan is a deploy's changes: one entry per component that changes.
type Plan struct {
	Changes []Change
}

type Change struct {
	Component string            // service, file, or "compose-file"
	From      *protocol.Release // nil: nothing to roll back to (first deploy)
	To        protocol.Release
}

// Releases maps a component to one release of it.
type Releases map[string]protocol.Release
```

The `files` restart moves from `activate` into `Apply` and `Revert` (it is
what makes the new files live), and `waitSettled` plus `check:` become
`Healthy`. The compose file becomes a component of the compose target, so
it is staged, recorded, reverted and pruned through the same path as
everything else. That replaces the special case in `Agent.Rollback` that
decides whether the compose file goes back by comparing
`ComposeState.CurrentSince` with the first service's `since()`.

**What moves where, and the duplicated code it deletes:**

| Today (images / files) | Becomes |
|---|---|
| `Agent.Deploy` / `Agent.DeployFiles` | `Engine.Do(ctx, protocol.Request, payload)`, one entry point |
| `deploy` / `deployFiles` | `Engine.run`: one phase sequence over `Target` |
| `Project.resolve` / `Project.resolveFiles` | Parsing in `protocol`; mapping to components in `Target.Stage` |
| `lastDeployed` / `lastDeployedFiles` | Removed: the engine reads `last_change`, which is recorded explicitly |
| `rollback` / `autoRollbackFiles` | Engine rollback policy + `Target.Revert` + `Target.Healthy` |
| `recordUntouched` / `recordFilesUntouched` | `Engine.close(outcome)`: the single write that closes a journal |
| `Agent.Rollback` / `rollbackFiles` | `Engine.Do` with `operation: rollback` |
| `State.service` / `State.file` | One component map |
| `pruneCompose` / `pruneBlobs` | Engine keep set + `Target.Prune` |
| `describe`, `label`, `shortLabel` / `describeFiles`, `fileRelease.label`, `shortFileLabel` | `protocol.Release.Label` / `ShortLabel` |
| `parseRef` + `digestRef`/`tagName` (agent.go), `fileRef` (files.go), `ArtifactResult.Ref` and `ref` (pipeline) | `protocol.ParseImageRef`, `ParseFileRef`, `String()` |

What stays the same, as j-cicd-3 requires: tags are pinned to digests
before anything runs; only changed services are recreated (`--no-deps`);
untouched services stay pinned to their recorded digests (`imageEnv`);
files are installed atomically and verified against their hash; drift
adoption (`reconcile`), now with `origin: adopted`; the compose file is
stored per release and rolled back with it.

The engine stays in `internal/agent` rather than its own package, because
targets and engine share `Config`/`Project` and the code is small enough
that a package boundary would mostly add exported names.

### 5. Protocol (`internal/protocol`)

One package, imported by both binaries, holds everything that crosses the
wire, so neither side formats or parses it by hand:

- `Version` (the integer `2`; today's implicit protocol counts as 1),
  `Kind` (`images`, `files`), `Phase`, `Outcome`.
- Refs: `ImageRef{Repository, Tag, Digest}` and `FileRef{Name, SHA256}`,
  each with `Parse...` and `String`, plus `Release{Ref, Tag}` with
  `Label`/`ShortLabel`. Round-trip and rejection tests, carried over from
  today's `parseRef` cases (registry ports, `latest` refused, bad tags).
- `Manifest`, `Result`, `Hello`, as JSON with golden-file tests, so a
  change to the wire format shows up as a failing test.
- `WriteBundle` / `ReadBundle`, so the tar layout rules are in one place.

#### Request: one bundle on stdin

Every request is a tar stream on the agent's stdin, read by a single
machine-facing subcommand, `j-cicd-agent request`. Its first entry must be
`manifest.json`:

```json
{
  "protocol": 2,
  "request_id": "20261203-101500-ab12cd",
  "operation": "deploy",
  "project": "simple-track",
  "kind": "images",
  "revision": "7fc0b4b12345",
  "images": [
    {"ref": "ghcr.io/jackgraver/st-backend:7fc0b4b12345"},
    {"ref": "ghcr.io/jackgraver/st-frontend:7fc0b4b12345"}
  ],
  "compose_file": {"path": "compose.yaml", "sha256": "<hex>", "size": 2310},
  "client_version": "666b9fe"
}
```

```json
{
  "protocol": 2,
  "request_id": "20261203-102200-9f00aa",
  "operation": "deploy",
  "project": "mini-bot",
  "kind": "files",
  "revision": "51d2a0e9c3f7",
  "files": [{"name": "mini-bot", "path": "files/mini-bot", "sha256": "<hex>", "size": 9123456}],
  "client_version": "666b9fe"
}
```

A rollback is a manifest with `"operation": "rollback"` and no payload.
The schema rules:

- `request_id` is the build host's run id, so the run record and the
  agent's `last` record can be matched later (B1).
- `images` is for `kind: images` and `files` for `kind: files`, never
  both. This is the same rule `.cicd.yaml` already enforces.
- Every tar entry after the manifest must be declared in it by `path`,
  with `sha256` and `size`. An undeclared, duplicate, non-regular or
  oversized entry is refused, and so is one whose content doesn't hash to
  its declared value. Contents are hashed as they're stored, as `storeBlob`
  does today. A file that's already in the store may be declared without
  being sent (today's "needn't be sent again").
- Limits: the manifest is at most 1 MiB, the compose file at most 1 MiB
  (bounded by memory, not the ssh command line), and each artifact
  `maxArtifact` (2 GiB) as today.

The manifest comes first so that the agent can refuse a bad request
(unknown project, wrong kind, protocol mismatch) before reading 50 MB of
artifacts. The lock is then taken and the payload received under it. That
keeps today's reason for receiving under the lock: a concurrent prune
can't delete what was just received.

This replaces `--compose-b64` (and with it the 64 KiB limit and the base64
blob in the remote command line, visible in `ps` on the VPS),
`--artifacts-stdin` and `--revision`. The human-facing `deploy`,
`rollback` and `status` subcommands remain for operators at the VPS. They
build the same `protocol.Request` and call the same `Engine.Do`.

Having a single machine entry point also opens up the "restricting the
SSH key" item in AGENT.md's *Not done yet*. A forced
`command="j-cicd-agent request"` in `authorized_keys` can then cover every
deploy and rollback, plus `hello`, `status` and `cancel` if `request` also
dispatches those by manifest.

#### Result: one JSON object on stdout

The agent writes exactly one JSON object to stdout when it finishes; all
logs go to stderr and still stream into the run log. This needs one change
that's easy to miss: `agent.New` uses `execx.ExecRunner{}`, whose nil
`Stdout` sends every child's stdout (docker, compose, `check:`) to the
agent's own stdout. The agent must set `ExecRunner{Stdout: os.Stderr}`.

```json
{
  "protocol": 2,
  "request_id": "20261203-101500-ab12cd",
  "operation": "deploy",
  "project": "simple-track",
  "outcome": "rolled_back",
  "phase_reached": "applying",
  "failed_phase": "applying",
  "error": "service backend: container 3f2a9c1b0d4e is unhealthy",
  "recovered": {
    "request_id": "20261202-221000-77aa01",
    "phase": "healthy",
    "outcome": "committed"
  },
  "open_journal": null,
  "components": [
    {
      "name": "backend",
      "changed": true,
      "from": {"ref": "ghcr.io/jackgraver/st-backend@sha256:<hex>", "tag": "51d2a0e9c3f7"},
      "to":   {"ref": "ghcr.io/jackgraver/st-backend@sha256:<hex>", "tag": "7fc0b4b12345"},
      "running": {"ref": "ghcr.io/jackgraver/st-backend@sha256:<hex>", "tag": "51d2a0e9c3f7"}
    }
  ],
  "duration_seconds": 41.2
}
```

`outcome` is one of the outcomes above, plus `uncommitted` (C9) and
`refused` (bad request, protocol mismatch). `running` is what the agent
believes runs once the operation is over. The exit status stays (0 for
`committed` and `nothing_to_do`, 1 otherwise, 2 usage/refused, 3 config),
but the Result is authoritative.

On the build host, the outcome becomes the run's failure kind: `aborted`
→ `deploy-aborted` (nothing changed), `rolled_back` → `deploy-rolled-back`,
`rollback_failed` and `failed_in_place` → `rollback-failed` (with a `next`
that says production needs attention), `uncommitted` →
`deploy-uncommitted`, no Result → `deploy-outcome-unknown`. That last kind
triggers the B1 follow-up query. j-cicd-4.6 records these in `run.json`,
`--json` and `--brief`, and documents them in `internal/guide/agent.md`.

#### Version handshake

`j-cicd-agent hello <project>` prints a `Hello`:

```json
{
  "protocol": 2,
  "agent_version": "7fc0b4b",
  "project": {
    "name": "simple-track",
    "kind": "images",
    "components": [
      {"name": "backend", "repository": "ghcr.io/jackgraver/st-backend"},
      {"name": "frontend", "repository": "ghcr.io/jackgraver/st-frontend"}
    ],
    "timeout_seconds": 900,
    "health_timeout_seconds": 90
  },
  "open_journal": {"request_id": "...", "phase": "applying", "in_progress": false}
}
```

The build host runs it in the **preflight stage**, before any step, with a
10-second limit:

- A mismatch fails in a second with `agent on <host> speaks protocol N,
  this j-cicd speaks 2: upgrade j-cicd-agent on <host>`. An agent from
  before this ADR has no `hello` and exits 2 with `unknown command`, which
  is read as protocol 1 and gets the same message.
- Every deployed image's repository (or artifact name) must be one of the
  project's components, and the kind must match. Today a mismatch here is
  only found after the build and push.
- `deploy.timeout` should cover the agent's worst case (2 × `timeout` plus
  the `pre_swap` stop grace). If it doesn't, the build host raises its wait
  to that worst case plus one minute and warns, rather than failing the run
  (B6).
- An open journal is a warning: "the last deploy was interrupted at
  `applying`; this deploy will first roll it back".

`--plan` runs the handshake too, the way it already fetches with
`remote:`, so the plan shows the agent's view.

### 6. Transport (`internal/transport`)

`agentCommand`'s ssh/local branching is replaced by one interface, used by
the pipeline's deploy, rollback and preflight:

```go
// A Transport runs j-cicd-agent subcommands where a project deploys.
type Transport interface {
	// Call runs `<deploy.command> <args>` with stdin, streaming the
	// agent's stderr to log and returning its stdout (the Result or
	// Hello). If ctx is cancelled, Call asks the agent to stop (Cancel)
	// and keeps waiting up to grace for it to finish its rollback, rather
	// than killing it.
	Call(ctx context.Context, args []string, stdin io.Reader, log io.Writer, grace time.Duration) (stdout []byte, err error)
	// Cancel asks the agent to stop the request with this id: SIGTERM to
	// the pid in the project's journal, which makes the agent roll back.
	Cancel(ctx context.Context, project, requestID string) error
	// String names the target for logs: "ssh deploy@vps", "local".
	String() string
}

func New(d *config.Deploy, r execx.InputRunner) Transport // ssh or local
```

- **ssh**: `ssh -o BatchMode=yes -o ServerAliveInterval=15
  -o ServerAliveCountMax=4 -- <host> '<deploy.command> <quoted args>'`.
  `deploy.command` is still interpreted by the remote shell (so `sudo` and
  env assignments work as today). `Cancel` is a second ssh connection
  running `j-cicd-agent cancel <project> <request-id>`. A dropped
  connection on its own never cancels the deploy, which keeps today's
  SIGHUP/SIGPIPE robustness.
- **local**: `sh -c '<deploy.command> <quoted args>'` in **its own
  session** (`Setsid`). Cancellation sends SIGTERM to the session, never
  SIGKILL. That needs a mode in `execx` that doesn't kill on cancel
  (today `setProcessGroup` always SIGKILLs the group); j-cicd-4.2 adds it
  as an option that only the transport uses.

Both are tested with a fake `InputRunner` that records argv. The local
transport also gets one real-process test: a stub agent script that traps
SIGTERM, which checks that cancellation sends SIGTERM and waits.

### 7. Fault-injection test strategy

The tests need to show that every crash point has a defined recovery, and
keep showing it as phases are added.

**Crash points are named in the engine.** The engine calls a hook,
`e.point(name)` (a no-op in production), at every crash point: after each
journal write, and after each Target call before the next write. The
hook's name is the place, e.g. `after-write:applying` or
`after-call:Apply`.

**Points are enumerated, not listed by hand.** A test first runs each
scenario with a counting hook, which records the points that scenario
actually reaches. Then, for every index N, it runs the scenario again with
a hook that crashes at point N. Adding a phase adds crash points, and
those get tested without anyone touching the test. A separate check fails
if any `Phase` constant is never reached by any scenario.

**A crash is simulated without running defers.** A real crash runs no
deferred functions, while `panic` and `runtime.Goexit` both do. So the
crashing hook **parks its goroutine forever**, and the test carries on as
the "rebooted machine": a new `Engine` on the same state directory and the
same fake live system. This has two consequences for the code. The engine
must never write state from a defer, because a parked goroutine will never
run it, so the tests enforce this. And the lock is injected: `flock` locks
belong to an open file description, so the parked goroutine's lock would
block the new engine. A fake lock that the harness can release stands in
for the kernel.

**The fake target models the machine.** `fakeTarget` keeps `live
map[component]Release` (what runs), a set of releases that pass `Healthy`,
and per-method failure switches. `Apply` and `Revert` change `live` one
component at a time, and there's a crash point between components, so a
part-done apply is tested too.

**Scenarios**, each crossed with every crash point:

1. A deploy that succeeds.
2. A deploy whose new release fails its health check, followed by a
   rollback that succeeds.
3. As 2, but the rollback fails too.
4. A first deploy that fails (no `from`).
5. A manual `rollback`.
6. A deploy that changes only some components.
7. Recovery itself: crash at N, then crash during recovery at every M.

**After each crash**, the test runs recovery (a `recover` operation, then
a `deploy`, then a `rollback`, as separate sub-tests) and checks I1–I8
against the fake's `live` and the committed state. It also checks
specific outcomes: recovery from `applying` leaves `live == from`, and
recovery from `healthy` with `to` still healthy commits.

**Storage faults** use a state store over a small filesystem interface,
which can fail write #k at `write`, `sync` or `rename`. The tests check
"no write, no act" (S1): if a write before a step fails, the fake target
records no call for that step.

**Real crashes, a few of them.** The in-process harness rests on a model
of a crash, so the model is checked against the real thing. A handful of
points are re-run with the re-exec pattern: the test binary starts itself
as a helper process running the engine with the fake target, which signals
when it reaches point N, gets `SIGKILL`ed, and is recovered by a fresh
process using the real `flock` and real `fsync`.

The real targets keep their existing tests, moved onto the engine:
`fakeDocker` (compose) and `fakeSystemd` with temporary directories
(files). These check that each `Target` method does what the engine
assumes, in particular that `Revert` is idempotent and works after a
part-done `Apply`.

### 8. Migrating live state

simple-track (images, on st-vps) and mini-bot (files) are live. Their
state files are the only record of their rollback targets, so losing
`previous` would make the next rollback impossible.

The state file stays at `<state_dir>/<project>.json` (the ticket calls it
`state.json`; there's one file per project). It gains a `version` field:

```json
{
  "version": 2,
  "components": {
    "backend": {
      "current":  {"ref": "ghcr.io/jackgraver/st-backend@sha256:<hex>", "tag": "7fc0b4b12345", "since": "2026-11-15T22:57:19Z", "origin": "deployed"},
      "previous": {"ref": "ghcr.io/jackgraver/st-backend@sha256:<hex>", "tag": "51d2a0e9c3f7"}
    },
    "compose-file": {
      "current": {"ref": "sha256:<hex>", "since": "2026-11-15T22:57:19Z"}
    }
  },
  "last_change": {
    "request_id": "20261115-225640-1c2d3e",
    "operation": "deploy",
    "changes": [{"component": "backend", "from": {"ref": "..."}, "to": {"ref": "..."}}]
  },
  "last": {
    "request_id": "20261115-225640-1c2d3e",
    "operation": "deploy",
    "outcome": "committed",
    "phase_reached": "healthy",
    "finished": "2026-11-15T22:57:19Z"
  },
  "journal": null
}
```

Migration (j-cicd-3.1):

- **v1 is read in memory on load.** A file without `version` is v1.
  Each `services` entry becomes a component, carrying over
  `current`/`current_tag`/`current_since` and `previous`/`previous_tag`.
  `compose` becomes the `compose-file` component (`""`, the configured
  file, is kept as such).
- **`last_change` is inferred once**, by the same rule `lastDeployed` uses
  today: the components whose `since()` equals the latest one, with
  `from = previous` and `to = current`. The compose file is included when
  its `CurrentSince` equals that time, as `Agent.Rollback` decides today.
  So the first `rollback` after the upgrade does exactly what it would
  have done before it.
- **`last` is built from `last_result`** on the component with the latest
  `last_deploy`, mapped as: `healthy` → `committed`; `failed, rolled back`
  → `rolled_back`; `failed, rollback failed` → `rollback_failed`;
  `failed, no previous release...` → `failed_in_place`; the six `...
  nothing changed` strings → `aborted`. It is marked `"migrated": true`.
  v1 can't express an operation in progress, so `journal` is null.
- **v2 is written only by the next locked write**, and the v1 file is
  first copied to `<project>.json.v1` so the migration can be undone by
  hand. `status` reads either version and writes neither.
- **A newer version is refused.** An agent that finds a `version` higher
  than it knows refuses to act ("state written by a newer j-cicd-agent").
  Guessing at a journal it can't read would break I2. This matters
  because a files rollback of the agent itself can put an older agent in
  place.
- **Fixtures from the live hosts.** j-cicd-3.1 copies the real
  `simple-track.json` and `mini-bot.json` (by `ssh st-vps cat ...`;
  digests and hashes aren't secret) into `testdata/` and checks that each
  migrates, and that `rollback`'s plan is the same before and after the
  migration.

**Upgrade order.** The VPS agent deploys itself (`.cicd-vps-agent.yaml`,
a files project), so the protocol break creates a bootstrapping problem.
A v2 `j-cicd` can't talk to a v1 agent at all, including to install the
v2 agent over it. The upgrade is therefore done **with the old j-cicd**,
in this order:

1. `j-cicd run j-cicd-vps-agent` (v1 j-cicd → v1 agent installs the v2
   agent binary on the VPS).
2. `j-cicd run j-cicd` (v1 j-cicd → v1 local agent installs the v2
   `j-cicd` and `j-cicd-agent` locally).
3. From here on, deploys use v2. The first locked write on each project
   migrates its state.

Between steps 1 and 2, deploys of VPS projects fail the old way (the v2
agent rejects `--compose-b64`), so the steps should follow each other
directly. If the order is wrong, the handshake fails in preflight with
"upgrade the agent", and a hand copy
(`scp bin/j-cicd-agent-linux-amd64 st-vps:~/.local/bin/j-cicd-agent`) gets
things moving again. AGENT.md documents this once, in j-cicd-4.

## Consequences

**Gains**

- Every row in the crash-point table has a defined recovery, and the
  tests enumerate the rows instead of trusting a list.
- `rollback` can no longer skip a release (I4), and a crash during a
  files install can no longer turn an unchecked release into a rollback
  target.
- Images and files share one engine, so a fix to the deploy sequence only
  has to be made once. The five duplicated pairs named in the ticket go,
  and so do five smaller ones (see the table in section 4).
- The build host knows how a deploy ended (`rolled_back` versus
  `rollback_failed` versus `unknown`) and records it as a failure kind
  that people and agents can act on.
- Compose files are no longer limited to 64 KiB, and refs have one
  definition.
- Ctrl-C and timeouts do what AGENT.md has always said they do, over ssh
  and locally.

**Costs**

- It breaks both the agent protocol and the state format. The upgrade
  needs the ordered steps above, done once.
- A deploy does a few more fsynced writes, one per phase. The state file
  is a few KB, so that's milliseconds against a deploy of tens of
  seconds.
- Recovering from `applying` costs a full revert and health wait before
  the next operation can start. The next operation always starts from
  committed state, which keeps the reasoning simple, but it isn't the
  fastest path.
- A `hello` round trip (about one ssh connection) is added to every
  deploying run's preflight.
- Recovery happens at the next invocation, and also at boot: a oneshot
  systemd unit runs `j-cicd-agent recover --all` after `docker.service`,
  so a deploy interrupted by a VPS reboot is resolved without waiting for
  the next deploy. The unit is optional hardening; without it, I2 still
  holds (the journal is open) and `status` shows the interrupted deploy.

**Corrections to existing docs.** Both are fixed when j-cicd-3/4 land.
AGENT.md says interrupting a deploy from the build host still rolls back.
Over ssh the agent actually finishes the deploy (B3), and locally it is
SIGKILLed (B4). AGENT.md also says the state file is written "atomically",
which is true of the file but not durable across power loss (S2, S3).

## Alternatives considered

- **Distributed coordination** (etcd, Consul, a Raft log). These solve
  agreement between machines. Here one host deploys one project at a time
  under one `flock`, which the kernel releases when the process dies.
  Coordination would add a service to run and keep available, for a
  problem this setup doesn't have.
- **A long-running agent daemon** with a socket or HTTP API, recovering at
  boot. Boot-time recovery is attractive, but a daemon is another service
  to keep alive, another port or socket to secure, and another place to
  enforce auth that ssh already provides. Instead, recovery at the next
  invocation is enough for I2, and a boot-time `j-cicd-agent recover
  --all` oneshot unit gives the boot-time benefit without a daemon.
- **An append-only journal file** (a WAL with replay and compaction)
  alongside the state. The state is a few KB, so rewriting it whole on
  every phase is cheap. A single file with a single rename commits the
  journal and the state together. Two files would need an ordering
  protocol between them and would have their own crash points.
- **SQLite.** It offers transactions, but brings a dependency (cgo, or a
  large pure-Go port) for a few KB of state, and makes the file harder to
  inspect by hand in a crisis.
- **Asking the live system instead of keeping state** (docker labels,
  hashing files on disk). This can say what *is* running, but not what
  last passed a health check or what to roll back to. Files have no labels
  at all. It's used where it fits: `reconcile` for files drift, and the
  re-check at `healthy`.
- **Rolling forward from `applying`** whenever the new release looks
  healthy at recovery. Rejected because that commits a release on one
  check instead of the full health wait, after the build host has already
  reported failure (see the reasoning under Phases).
- **Folding an interrupted deploy into the next one** (start C straight
  from the interrupted B, skipping the recovery revert). This is faster,
  but C must then also cover every component B touched and C doesn't, and
  its `from` must be the last committed release, not B. That means two
  half-finished transitions reasoned about at once, which is the kind of
  cleverness this ADR is trying to get rid of.
- **Keeping `--compose-b64` with a larger limit, or `scp` before the
  deploy.** The kernel's per-argument limit can't be raised, and a
  separate copy step is a second connection with its own failure modes
  and no atomicity with the deploy.
- **gRPC or HTTP between the binaries.** This needs an open port, TLS and
  authentication, all of which ssh already provides. A JSON manifest and a
  JSON Result over ssh's stdin and stdout give the same structure.
- **Retrying after a failed rollback.** Rejected, as today. An agent that
  keeps trying to fix production unattended is worse than one that stops
  and says so. The next explicit request may try again (see
  `rollback_failed`).
- **Keeping protocol 1 alongside 2.** There's a single user and both
  binaries are upgraded together, and the handshake catches a forgotten
  upgrade. Supporting both versions would double the surface this ADR is
  trying to shrink.

## Decisions on the open questions

Agreed 2026-12-03:

1. **A `deploy` is allowed while a `rollback_failed` journal is open**, as
   described under Recovery: a forward fix is usually the way out.
2. **A boot-time `recover --all` oneshot unit is added** (j-cicd-3). It is
   cheap, and it closes the window between a VPS reboot and the next
   invocation.
3. **`cancel` is part of j-cicd-4**, with the transport. Without it B3
   stays as today: the agent finishes on its own, which is safe but
   doesn't match the documentation.
4. **A short `deploy.timeout` warns rather than fails** (B6): the build
   host raises its wait to the agent's worst case plus a minute.
