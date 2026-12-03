package manager

import (
	"context"
	"errors"
	"testing"

	"j-cicd/internal/pipeline"
	"j-cicd/internal/protocol"
	"j-cicd/internal/store"
)

// The agent's outcome becomes the run's failure kind, so a script can tell
// "rolled back cleanly" from "production needs a human".
func TestAgentOutcomeIsTheFailureKind(t *testing.T) {
	res := func(o protocol.Outcome) *protocol.Result { return &protocol.Result{Outcome: o} }
	for _, tc := range []struct {
		op   protocol.Operation
		res  *protocol.Result
		want string
	}{
		{protocol.OpDeploy, res(protocol.OutcomeAborted), store.FailureDeployAborted},
		{protocol.OpDeploy, res(protocol.OutcomeRolledBack), store.FailureDeployRolledBack},
		{protocol.OpDeploy, res(protocol.OutcomeRollbackFailed), store.FailureRollbackFailed},
		{protocol.OpDeploy, res(protocol.OutcomeFailedInPlace), store.FailureRollbackFailed},
		{protocol.OpDeploy, res(protocol.OutcomeUncommitted), store.FailureDeployUncommitted},
		{protocol.OpDeploy, nil, store.FailureDeployOutcomeUnknown},
		{protocol.OpDeploy, res(protocol.OutcomeRefused), pipeline.KindDeploy},
		{protocol.OpRollback, res(protocol.OutcomeRolledBack), pipeline.KindRollback},
		{protocol.OpRollback, res(protocol.OutcomeRollbackFailed), store.FailureRollbackFailed},
	} {
		kind := pipeline.KindDeploy
		if tc.op == protocol.OpRollback {
			kind = pipeline.KindRollback
		}
		err := pipeline.NewStageError(kind, "vps", &pipeline.AgentError{Operation: tc.op, Result: tc.res, Err: errors.New("exit status 1")})
		f := failureOf(context.Background(), err, nil)
		if f.Kind != tc.want {
			outcome := "none"
			if tc.res != nil {
				outcome = string(tc.res.Outcome)
			}
			t.Errorf("%s %s: kind = %q, want %q", tc.op, outcome, f.Kind, tc.want)
		}
	}
}

func TestFailedRollbackIsRecordedWithTheAgentsAnswer(t *testing.T) {
	st, target := setup(t, deployConfig)
	r := &fakeRunner{}
	r.agent.Outcome, r.agent.Error = protocol.OutcomeRollbackFailed, "backend: container exited"
	r.agent.Components = []protocol.Component{{Name: "backend", Changed: true, From: &protocol.Release{Ref: "r@sha256:1", Tag: "c2"}, To: &protocol.Release{Ref: "r@sha256:0", Tag: "c1"}}}
	run, err := Rollback(context.Background(), st, target, Options{Runner: r})
	if err == nil {
		t.Fatal("a failed rollback succeeded")
	}
	got, _ := st.GetRun(run.ID)
	if got.Failure == nil || got.Failure.Kind != store.FailureRollbackFailed {
		t.Errorf("failure = %+v", got.Failure)
	}
	a := got.Agent
	if a == nil || a.Outcome != "rollback_failed" || a.Host != "deploy@vps" || a.Project != "app-prod" || len(a.Components) != 1 || a.Components[0].To.Tag != "c1" {
		t.Errorf("agent = %+v", a)
	}
}

func TestUnansweredRollbackIsOutcomeUnknown(t *testing.T) {
	st, target := setup(t, deployConfig)
	r := &fakeRunner{}
	r.agent.NoResult = true
	run, _ := Rollback(context.Background(), st, target, Options{Runner: r})
	got, _ := st.GetRun(run.ID)
	if got.Failure == nil || got.Failure.Kind != store.FailureDeployOutcomeUnknown || got.Agent == nil || got.Agent.Outcome != "unknown" {
		t.Errorf("failure = %+v, agent = %+v", got.Failure, got.Agent)
	}
}
