package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The deploy engine (ADR 0001, sections 2 and 4): one phase sequence over
// a Target, for compose and files projects alike.
//
// The rule is write-ahead: a phase is persisted before the step that
// follows it starts, so after a crash the recorded phase bounds what can
// have happened to the live system. The engine never writes state from a
// defer: a crashed process runs no defers, and the fault-injection tests
// park the crashing goroutine to model exactly that.

// lockFunc takes a project's deploy lock (lockFile, or a fake in tests).
type lockFunc func(ctx context.Context, path string, waiting func()) (func(), error)

// engine runs one operation on one project.
type engine struct {
	a     *Agent
	proj  *Project
	t     Target
	store stateStore
}

// Do runs one operation (deploy, rollback or recover) and returns how it
// ended. Result.Err is set unless the outcome is a success.
func (a *Agent) Do(ctx context.Context, req Request) *Result {
	if req.ID == "" {
		req.ID = newRequestID(a.now())
	}
	res := &Result{RequestID: req.ID, Operation: req.Operation, Project: req.Project, Revision: req.Revision, Started: a.now().UTC()}
	refuse := func(err error) *Result {
		res.Outcome, res.Err, res.Error, res.Finished = OutcomeRefused, err, err.Error(), a.now().UTC()
		return res
	}
	proj, err := a.cfg.Project(req.Project)
	if err != nil {
		return refuse(err)
	}
	t, err := a.targetFor(proj)
	if err != nil {
		return refuse(err)
	}
	res.Kind = t.Kind()

	var want Releases
	switch req.Operation {
	case OpDeploy:
		if want, err = t.Want(&req); err != nil {
			return refuse(err)
		}
	case OpRollback, OpRecover:
		if len(req.Images) > 0 || len(req.Files) > 0 || req.Compose != nil || req.Artifacts != nil {
			return refuse(fmt.Errorf("%s takes no releases", req.Operation))
		}
	default:
		return refuse(fmt.Errorf("unknown operation %q", req.Operation))
	}

	if err := os.MkdirAll(a.cfg.StateDir, 0o700); err != nil {
		return refuse(fmt.Errorf("creating state dir: %w", err))
	}
	unlock, err := a.lock(ctx, filepath.Join(a.cfg.StateDir, proj.Name+".lock"), func() {
		a.log.Printf("another deploy of %q is in progress, waiting for it to finish", proj.Name)
	})
	if err != nil {
		res.Outcome, res.Err = OutcomeAborted, fmt.Errorf("taking deploy lock: %w", err)
		res.Error, res.Finished = res.Err.Error(), a.now().UTC()
		return res
	}
	// Releasing the lock is not a state write; a crash releases it too.
	defer unlock()

	e := &engine{a: a, proj: proj, t: t, store: stateStore{dir: a.cfg.StateDir, fs: a.fs}}
	st, err := e.store.load(proj.Name)
	if err != nil {
		res.Outcome, res.Err = OutcomeAborted, err
		res.Error, res.Finished = err.Error(), a.now().UTC()
		return res
	}
	e.run(ctx, st, &req, want, res)
	return res
}

// newRequestID makes an id like the build host's run ids.
func newRequestID(now time.Time) string {
	b := make([]byte, 3)
	rand.Read(b)
	return now.UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

// point marks a crash point: a place the agent can die, with a defined
// recovery. A no-op except in the fault-injection tests.
func (e *engine) point(name string) {
	if e.a.point != nil {
		e.a.point(name)
	}
}

// write persists st (the journal and/or committed state).
func (e *engine) write(st *State, what string) error {
	err := e.store.save(e.proj.Name, st)
	if err != nil {
		e.a.log.Printf("warning: recording %s: %v", what, err)
	}
	return err
}

// run is the operation's body, with the lock held and state loaded.
func (e *engine) run(ctx context.Context, st *State, req *Request, want Releases, res *Result) {
	a, proj := e.a, e.proj

	if st.Journal != nil {
		if stop := e.recoverFirst(ctx, st, req.Operation, res); stop {
			return
		}
	}
	if req.Operation == OpRecover {
		if res.Recovered == nil {
			a.log.Printf("%q: nothing to recover", proj.Name)
		}
		e.finishRecover(st, res)
		return
	}
	if req.Operation == OpRollback {
		var err error
		if want, err = e.rollbackWant(st); err != nil {
			res.Outcome, res.Err, res.Error, res.Finished = OutcomeRefused, err, err.Error(), a.now().UTC()
			return
		}
	}

	if req.Operation == OpDeploy {
		if err := e.t.Receive(req); err != nil {
			e.abort(st, res, Plan{}, "", fmt.Errorf("receiving: %w", err))
			return
		}
	}

	j := &Journal{
		RequestID: req.ID, Operation: req.Operation, Kind: e.t.Kind(), Revision: req.Revision,
		PID: os.Getpid(), Started: res.Started, Phase: PhaseReceived,
	}
	if st.Journal != nil {
		// A rollback_failed journal left open by an earlier operation:
		// this one replaces it, and the replaced one is reported.
		res.Recovered = &Recovered{RequestID: st.Journal.RequestID, Operation: st.Journal.Operation, Phase: st.Journal.Phase, Outcome: OutcomeSuperseded, Error: st.Journal.Error}
		a.log.Printf("warning: superseding the open %s journal of %s (%s)", st.Journal.Phase, st.Journal.RequestID, st.Journal.Error)
	}
	st.Journal = j
	if err := e.write(st, "the start of the "+string(req.Operation)); err != nil {
		e.abort(st, res, Plan{}, PhaseReceived, fmt.Errorf("can't write the journal: %w", err))
		return
	}
	res.PhaseReached = PhaseReceived
	e.point("after-write:" + string(PhaseReceived))

	dctx, cancel := context.WithTimeout(ctx, proj.timeout())
	defer cancel()

	if req.Operation == OpRollback {
		a.log.Printf("rolling back %q's last %s", proj.Name, describeWant(want))
		if e.t.Kind() == KindImages {
			a.log.Printf("note: only images and the compose file are rolled back — database changes made by the release being replaced are not undone")
		}
	}
	plan, err := e.t.Stage(dctx, st.Committed(), want)
	e.point("after-call:Stage")
	if err != nil {
		e.abort(st, res, plan, PhaseReceived, err)
		return
	}
	plan.Base = st.Committed()
	if len(plan.Changes) == 0 {
		a.log.Printf("nothing to deploy for %q", proj.Name)
		e.close(st, res, plan, OutcomeNothingToDo, nil)
		return
	}
	for _, c := range plan.Changes {
		if c.From == nil {
			a.log.Printf("[%s] warning: no previous release recorded, so this deploy cannot be rolled back", c.Component)
		}
	}

	j.Changes, j.Adopt, j.Phase = plan.Changes, plan.Adopt, PhaseStaged
	if err := e.write(st, "the plan"); err != nil {
		e.abort(st, res, plan, PhaseStaged, fmt.Errorf("can't write the journal: %w", err))
		return
	}
	res.PhaseReached = PhaseStaged
	e.point("after-write:" + string(PhaseStaged))

	// After staging (a release that can't be pulled shouldn't cost a
	// backup) and before anything changes (a failed backup blocks it).
	err = e.preDeploy(dctx, plan)
	e.point("after-call:PreDeploy")
	if err != nil {
		e.abort(st, res, plan, PhaseStaged, fmt.Errorf("pre_deploy failed: %w", err))
		return
	}

	name := e.t.PreSwapName(plan)
	j.PreSwapContainer, j.Phase = name, PhasePreDeployed
	if err := e.write(st, "pre_deploy"); err != nil {
		e.abort(st, res, plan, PhasePreDeployed, fmt.Errorf("can't write the journal: %w", err))
		return
	}
	res.PhaseReached = PhasePreDeployed
	e.point("after-write:" + string(PhasePreDeployed))

	// After the backup, so a migration that goes wrong has one to go back
	// to; before the swap, so the new release starts on a ready database.
	err = e.t.PreSwap(dctx, plan, name)
	e.point("after-call:PreSwap")
	if err != nil {
		e.abort(st, res, plan, PhasePreDeployed, fmt.Errorf("pre_swap failed: %w", err))
		return
	}

	// No write, no act: the live system changes only once the journal
	// says it may have.
	j.Phase = PhaseApplying
	if err := e.write(st, "the start of the swap"); err != nil {
		e.abort(st, res, plan, PhaseApplying, fmt.Errorf("can't write the journal: %w", err))
		return
	}
	res.PhaseReached = PhaseApplying
	e.point("after-write:" + string(PhaseApplying))

	a.log.Printf("deploying %s", describeChanges(plan.Changes))
	err = e.t.Apply(dctx, plan)
	e.point("after-call:Apply")
	if err == nil {
		err = e.t.Healthy(dctx, plan.to(), plan.names())
		e.point("after-call:Healthy")
	}
	if err != nil {
		a.log.Printf("%s of %q failed: %v", req.Operation, proj.Name, err)
		e.rollBack(ctx, st, res, plan, PhaseApplying, err)
		return
	}
	e.reachHealthy(st, res, plan)
}

// reachHealthy records that the new releases passed, then commits them.
func (e *engine) reachHealthy(st *State, res *Result, plan Plan) {
	st.Journal.Phase = PhaseHealthy
	if err := e.write(st, "the passed health check"); err != nil {
		// No further live changes while the state can't be written. The
		// journal on disk still says applying, which recovers by reverting.
		e.uncommitted(res, plan, err)
		return
	}
	res.PhaseReached = PhaseHealthy
	e.point("after-write:" + string(PhaseHealthy))
	e.close(st, res, plan, OutcomeCommitted, nil)
}

// uncommitted ends an operation whose new releases passed but couldn't
// be recorded: they run, the state doesn't say so yet, and the next
// invocation finishes the job from the journal.
func (e *engine) uncommitted(res *Result, plan Plan, err error) {
	res.Outcome = OutcomeUncommitted
	res.Err = fmt.Errorf("%s succeeded but recording it failed: %w", res.Operation, err)
	res.Error, res.Finished = res.Err.Error(), e.a.now().UTC()
	res.Components = componentResults(plan, OutcomeCommitted)
}

// rollBack reverts a failed operation: one step back to each component's
// From, never a retry of the failed release. It runs even if the
// operation was cancelled (half-deployed is the worst state to leave
// behind), with a fresh budget.
func (e *engine) rollBack(ctx context.Context, st *State, res *Result, plan Plan, failed Phase, cause error) {
	j := st.Journal
	j.Phase, j.FailedPhase, j.Error = PhaseRollingBack, failed, cause.Error()
	res.FailedPhase = failed
	// A failed write is safe here: the phase on disk (applying, or
	// healthy failing its re-check) recovers by the same revert.
	e.write(st, "the rollback")
	res.PhaseReached = PhaseRollingBack
	e.point("after-write:" + string(PhaseRollingBack))

	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.proj.timeout())
	defer cancel()
	outcome, rbErr := e.revert(rctx, plan)
	e.close(st, res, plan, outcome, joinCause(cause, outcome, rbErr))
}

// revert puts every change with a From back and checks it, reporting the
// outcome: rolled_back, failed_in_place (a component had no From), or
// rollback_failed.
func (e *engine) revert(ctx context.Context, plan Plan) (Outcome, error) {
	back, stranded := plan.split()
	var err error
	if len(back.Changes) > 0 {
		e.a.log.Printf("rolling back to %s", describeFrom(back.Changes))
		err = e.t.Revert(ctx, back)
		e.point("after-call:Revert")
		if err == nil {
			err = e.t.Healthy(ctx, back.from(), back.names())
			e.point("after-call:Healthy")
		}
	}
	switch {
	case err != nil:
		return OutcomeRollbackFailed, err
	case len(stranded) > 0:
		return OutcomeFailedInPlace, fmt.Errorf("no previous release of %v to roll back to; the failed release was left in place", stranded)
	default:
		return OutcomeRolledBack, nil
	}
}

// joinCause words a failed operation's error by how its rollback went.
func joinCause(cause error, outcome Outcome, rbErr error) error {
	switch outcome {
	case OutcomeRolledBack:
		return fmt.Errorf("%w (rolled back to the previous release)", cause)
	default:
		return fmt.Errorf("%w; ROLLBACK FAILED, needs attention: %v", cause, rbErr)
	}
}

// abort ends an operation that stopped before changing anything live.
func (e *engine) abort(st *State, res *Result, plan Plan, failed Phase, cause error) {
	res.FailedPhase = failed
	e.close(st, res, plan, OutcomeAborted, fmt.Errorf("%w (nothing was changed)", cause))
}

// close is the single write that ends an operation: it records the
// outcome as `last`, commits the plan if it succeeded, and closes the
// journal (except after a failed rollback, which leaves it open for an
// operator).
func (e *engine) close(st *State, res *Result, plan Plan, outcome Outcome, err error) {
	now := e.a.now().UTC()
	res.Outcome, res.Err, res.Finished = outcome, err, now
	if err != nil {
		res.Error = err.Error()
	}
	res.Components = componentResults(plan, outcome)
	for name, r := range plan.Adopt {
		r.Origin = OriginAdopted
		st.component(name).Current = &r
	}
	if outcome == OutcomeCommitted {
		lc := &ChangeRecord{RequestID: res.RequestID, Operation: res.Operation, Finished: now}
		if res.Operation == OpRecover && st.Journal != nil {
			lc.RequestID, lc.Operation = st.Journal.RequestID, st.Journal.Operation
		}
		for _, c := range plan.Changes {
			ch := Change{Component: c.Component, To: c.To.bare()}
			if c.From != nil {
				f := c.From.bare()
				ch.From = &f
			}
			lc.Changes = append(lc.Changes, ch)
			if !c.changed() {
				continue // re-applied under a new compose file: same release
			}
			comp := st.component(c.Component)
			comp.Previous = nil
			if c.From != nil {
				p := *c.From
				comp.Previous = &p
			}
			cur := c.To
			cur.Since, cur.Origin = now, OriginDeployed
			comp.Current = &cur
		}
		st.LastChange = lc
	}
	if outcome == OutcomeRollbackFailed && st.Journal != nil {
		st.Journal.Phase = PhaseRollbackFailed
		if err != nil {
			st.Journal.Error = err.Error()
		}
		res.OpenJournal = &OpenJournal{RequestID: st.Journal.RequestID, Operation: st.Journal.Operation, Phase: PhaseRollbackFailed}
		res.PhaseReached = PhaseRollbackFailed
	} else {
		st.Journal = nil
	}
	last := *res
	st.Last = &last
	if werr := e.write(st, "the outcome"); werr != nil {
		if outcome == OutcomeCommitted {
			e.uncommitted(res, plan, werr)
		}
		return
	}
	if outcome == OutcomeRollbackFailed {
		e.point("after-write:" + string(PhaseRollbackFailed))
	} else {
		e.point("after-write:closed")
	}
	switch outcome {
	case OutcomeCommitted:
		e.a.log.Printf("%s of %q committed: %s", res.Operation, e.proj.Name, describeChanges(plan.Changes))
		e.prune(st)
	case OutcomeNothingToDo:
		e.prune(st)
	}
}

// componentResults reports each change and what runs after the outcome.
func componentResults(plan Plan, outcome Outcome) []ComponentResult {
	var out []ComponentResult
	for _, c := range plan.Changes {
		to := c.To.bare()
		cr := ComponentResult{Name: c.Component, Changed: c.changed(), To: &to}
		if c.From != nil {
			f := c.From.bare()
			cr.From = &f
		}
		switch outcome {
		case OutcomeCommitted, OutcomeUncommitted:
			cr.Running = &to
		case OutcomeAborted, OutcomeNothingToDo, OutcomeRolledBack:
			cr.Running = cr.From
		case OutcomeFailedInPlace:
			cr.Running = cr.From
			if c.From == nil {
				cr.Running = &to
			}
		}
		out = append(out, cr)
	}
	return out
}

// prune deletes stored releases nothing refers to: the keep set is every
// component's current and previous release, plus the open journal's from
// and to (I6).
func (e *engine) prune(st *State) {
	keep := map[string][]Release{}
	for name, c := range st.Components {
		if c.Current != nil {
			keep[name] = append(keep[name], *c.Current)
		}
		if c.Previous != nil {
			keep[name] = append(keep[name], *c.Previous)
		}
	}
	if j := st.Journal; j != nil {
		for _, c := range j.Changes {
			keep[c.Component] = append(keep[c.Component], c.To)
			if c.From != nil {
				keep[c.Component] = append(keep[c.Component], *c.From)
			}
		}
	}
	if err := e.t.Prune(keep); err != nil {
		e.a.log.Printf("warning: removing old releases: %v", err)
	}
}

// rollbackWant is what a rollback asks for: each component the last
// committed operation changed, back on the release it replaced.
func (e *engine) rollbackWant(st *State) (Releases, error) {
	lc := st.LastChange
	if lc == nil || len(lc.Changes) == 0 || len(st.Committed()) == 0 {
		return nil, fmt.Errorf("%q has never been deployed: nothing to roll back", e.proj.Name)
	}
	want := Releases{}
	var stranded []string
	for _, c := range lc.Changes {
		if c.From == nil {
			stranded = append(stranded, c.Component)
			continue
		}
		want[c.Component] = c.From.bare()
	}
	if len(stranded) > 0 {
		return nil, fmt.Errorf("no previous release of %v recorded (it was the first deploy): nothing to roll back to", stranded)
	}
	return want, nil
}

// preDeploy runs the project's pre_deploy command, if it has one, with
// what's about to change in its environment.
func (e *engine) preDeploy(ctx context.Context, plan Plan) error {
	proj := e.proj
	if proj.PreDeploy == "" {
		return nil
	}
	var names, parts []string
	for _, c := range plan.Changes {
		if c.Component == ComposeComponent {
			continue
		}
		names = append(names, c.Component)
		parts = append(parts, c.Component+"="+c.To.ShortLabel())
	}
	dir := ""
	if !proj.IsFiles() {
		dir = filepath.Dir(proj.ComposeFile)
	}
	e.a.log.Printf("pre_deploy: %s", proj.PreDeploy)
	return e.a.runner.Run(ctx, dir, "env",
		"J_CICD_PROJECT="+proj.Name,
		"J_CICD_SERVICES="+strings.Join(names, " "),
		"J_CICD_RELEASE="+strings.Join(parts, " "),
		"sh", "-c", proj.PreDeploy)
}

// targetFor returns the project's target.
func (a *Agent) targetFor(proj *Project) (Target, error) {
	if a.newTarget != nil {
		return a.newTarget(proj), nil
	}
	if proj.IsFiles() {
		return nil, fmt.Errorf("project %q installs files (files: in the agent config), so it is deployed with artifacts, not images", proj.Name)
	}
	return &composeTarget{a: a, proj: proj}, nil
}

func describeChanges(changes []Change) string {
	parts := make([]string, len(changes))
	for i, c := range changes {
		parts[i] = c.Component + "=" + c.To.Label()
	}
	return strings.Join(parts, ", ")
}

func describeFrom(changes []Change) string {
	parts := make([]string, len(changes))
	for i, c := range changes {
		parts[i] = c.Component + "=" + c.From.Label()
	}
	return strings.Join(parts, ", ")
}

func describeWant(want Releases) string {
	var parts []string
	for _, name := range sortedNames(want) {
		parts = append(parts, name+"="+want[name].Label())
	}
	return "deploy, back to " + strings.Join(parts, ", ")
}

func sortedNames(rs Releases) []string {
	names := make([]string, 0, len(rs))
	for k := range rs {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}
