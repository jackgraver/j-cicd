package agent

import (
	"context"
	"errors"
	"fmt"
)

// Recovery (ADR 0001, "Recovery runs first, always"): every invocation
// that takes the lock looks for an open journal before doing anything
// else and resolves it by the phase it was left at. Only then does it
// start its own operation, from committed state.
//
//	received, staged   nothing live changed: close as aborted
//	pre_deployed       stop the pre_swap container (Abandon), abort
//	applying           Abandon, revert to From, check From: rolled_back
//	rolling_back       the same (the revert is idempotent)
//	healthy            check To once more: commit if it passes, else revert
//	rollback_failed    left for an operator; a rollback retries the revert
//	                   once, a deploy supersedes it, recover reports it

// recoverFirst resolves st's open journal before op runs, and reports
// whether op must stop there.
func (e *engine) recoverFirst(ctx context.Context, st *State, op Operation, res *Result) bool {
	j := st.Journal
	if j.Phase == PhaseRollbackFailed {
		switch op {
		case OpDeploy:
			return false // a forward fix: run supersedes the journal
		case OpRecover:
			// Never retried unattended: an agent that keeps trying to fix
			// production on its own is worse than one that stops.
			err := fmt.Errorf("%q has a failed rollback of %s %s (%s); it needs attention: `j-cicd-agent rollback %s` retries it, a deploy replaces it", e.proj.Name, j.Operation, j.RequestID, j.Error, e.proj.Name)
			res.Outcome, res.Err, res.Error, res.Finished = OutcomeRollbackFailed, err, err.Error(), e.a.now().UTC()
			res.OpenJournal = &OpenJournal{RequestID: j.RequestID, Operation: j.Operation, Phase: j.Phase}
			return true
		}
		// OpRollback: retrying the revert is the rollback asked for.
	}

	e.a.log.Printf("%q: the %s %s was interrupted at %s; resolving it first", e.proj.Name, j.Operation, j.RequestID, j.Phase)
	phase := j.Phase
	rec, err := e.resolve(ctx, st)
	if err != nil {
		res.Outcome, res.Err, res.Error, res.Finished = OutcomeRefused, err, err.Error(), e.a.now().UTC()
		return true
	}
	res.Recovered = &Recovered{RequestID: rec.RequestID, Operation: rec.Operation, Phase: phase, Outcome: rec.Outcome, Error: rec.Error}
	e.a.log.Printf("%q: the interrupted %s ended %s", e.proj.Name, rec.Operation, rec.Outcome)

	switch op {
	case OpRecover:
		e.adopt(res, rec)
		return true
	case OpRollback:
		switch rec.Outcome {
		case OutcomeAborted, OutcomeCommitted:
			// Nothing live changed, or the interrupted deploy is now the
			// last committed one: the rollback reverts last_change as usual.
			return false
		default:
			// The live system is back on the last committed release (or the
			// revert failed): that is the rollback asked for. Going on to
			// revert the last committed deploy too would skip a release.
			e.adopt(res, rec)
			return true
		}
	}
	return false
}

// adopt makes res report the recovered operation's outcome as its own.
func (e *engine) adopt(res *Result, rec *Result) {
	res.Outcome, res.PhaseReached, res.FailedPhase = rec.Outcome, rec.PhaseReached, rec.FailedPhase
	res.Components, res.OpenJournal, res.Finished = rec.Components, rec.OpenJournal, e.a.now().UTC()
	if !rec.Outcome.OK() {
		res.Err = rec.Err
		if res.Err == nil {
			res.Err = errors.New(rec.Error)
		}
		res.Error = res.Err.Error()
	}
}

// finishRecover ends a recover operation that found nothing to recover.
func (e *engine) finishRecover(st *State, res *Result) {
	if res.Recovered == nil {
		res.Outcome, res.Finished = OutcomeNothingToDo, e.a.now().UTC()
	}
}

// resolve closes st's open journal as its phase defines, and returns the
// interrupted operation's Result (also recorded as `last`).
func (e *engine) resolve(ctx context.Context, st *State) (*Result, error) {
	j := st.Journal
	plan := Plan{Changes: j.Changes, Adopt: j.Adopt, Base: st.Committed()}
	rec := &Result{
		RequestID: j.RequestID, Operation: j.Operation, Project: e.proj.Name, Kind: j.Kind,
		Revision: j.Revision, Started: j.Started, PhaseReached: j.Phase, FailedPhase: j.FailedPhase,
	}
	if j.Kind != "" && j.Kind != e.t.Kind() {
		return nil, fmt.Errorf("%q has an open %s journal but deploys %s; fix the agent config or the state file by hand", e.proj.Name, j.Kind, e.t.Kind())
	}
	// Recovery finishes what it starts, like a rollback: a fresh budget,
	// not cancelled by Ctrl-C.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.proj.timeout())
	defer cancel()
	interrupted := fmt.Errorf("interrupted at %s", j.Phase)

	switch j.Phase {
	case PhaseReceived, PhaseStaged:
		rec.FailedPhase = j.Phase
		e.close(st, rec, plan, OutcomeAborted, fmt.Errorf("%w (nothing was changed)", interrupted))
	case PhasePreDeployed:
		rec.FailedPhase = j.Phase
		e.abandon(rctx, j)
		e.close(st, rec, plan, OutcomeAborted, fmt.Errorf("%w (nothing was changed)", interrupted))
	case PhaseApplying, PhaseRollingBack, PhaseRollbackFailed:
		cause := interrupted
		if j.Error != "" {
			cause = fmt.Errorf("%s, after: %s", interrupted, j.Error)
		}
		if rec.FailedPhase == "" {
			rec.FailedPhase = PhaseApplying
		}
		e.recoverRevert(rctx, st, rec, plan, cause)
	case PhaseHealthy:
		// The release passed its full health wait; only the commit is
		// missing. Check it once more in case it has died since.
		err := e.t.Healthy(rctx, plan.to(), plan.names())
		e.point("after-call:Healthy")
		if err == nil {
			e.close(st, rec, plan, OutcomeCommitted, nil)
			break
		}
		rec.FailedPhase = PhaseHealthy
		e.recoverRevert(rctx, st, rec, plan, fmt.Errorf("re-checking the release that passed before the interruption: %w", err))
	default:
		return nil, fmt.Errorf("%q has a journal at an unknown phase %q (written by a newer j-cicd-agent?)", e.proj.Name, j.Phase)
	}
	return rec, nil
}

// recoverRevert puts an interrupted operation's From releases back.
func (e *engine) recoverRevert(ctx context.Context, st *State, rec *Result, plan Plan, cause error) {
	j := st.Journal
	if j.Phase != PhaseRollbackFailed {
		j.Phase, j.FailedPhase, j.Error = PhaseRollingBack, rec.FailedPhase, cause.Error()
		e.write(st, "the recovery")
		e.point("after-write:" + string(PhaseRollingBack))
	}
	rec.PhaseReached = PhaseRollingBack
	e.abandon(ctx, j)
	outcome, rbErr := e.revert(ctx, plan)
	e.close(st, rec, plan, outcome, joinCause(cause, outcome, rbErr))
}

func (e *engine) abandon(ctx context.Context, j *Journal) {
	err := e.t.Abandon(ctx, j)
	e.point("after-call:Abandon")
	if err != nil {
		e.a.log.Printf("warning: cleaning up after the interrupted %s: %v", j.Operation, err)
	}
}
