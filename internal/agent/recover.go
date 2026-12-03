package agent

import (
	"context"
	"fmt"
)

// recoverFirst resolves an open journal before the operation starts. It
// reports whether the operation must stop there.
func (e *engine) recoverFirst(ctx context.Context, st *State, op Operation, res *Result) bool {
	j := st.Journal
	if j.Phase == PhaseRollbackFailed && op == OpDeploy {
		return false // a forward fix supersedes it
	}
	err := fmt.Errorf("%q has an interrupted %s (%s, at %s); recovering it is not implemented yet", e.proj.Name, j.Operation, j.RequestID, j.Phase)
	res.Outcome, res.Err, res.Error, res.Finished = OutcomeRefused, err, err.Error(), e.a.now().UTC()
	return true
}

// finishRecover ends a recover operation.
func (e *engine) finishRecover(st *State, res *Result) {
	res.Outcome, res.Finished = OutcomeNothingToDo, e.a.now().UTC()
}
