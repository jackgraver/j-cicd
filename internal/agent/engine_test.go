package agent

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
)

func TestEngineCommitsAHealthyDeploy(t *testing.T) {
	ft := newFakeTarget()
	a := fakeAgent(t, ft)
	if res := fakeDeploy(a, "be=b1", "fe=f1"); res.Outcome != OutcomeCommitted || res.Err != nil {
		t.Fatalf("first deploy: %s %v", res.Outcome, res.Err)
	}
	res := fakeDeploy(a, "be=b2", "fe=f1")
	if res.Outcome != OutcomeCommitted || res.PhaseReached != PhaseHealthy {
		t.Fatalf("result = %s", js(res))
	}
	if got := refsOf(ft.liveCopy()); got != "be=b2 fe=f1" {
		t.Errorf("live = %s", got)
	}
	st := mustState(t, a)
	be := st.Components["be"]
	if be.Current.Ref != "b2" || be.Current.Origin != OriginDeployed || be.Current.Since.IsZero() || be.Previous.Ref != "b1" {
		t.Errorf("be = %s", js(be))
	}
	if st.Journal != nil {
		t.Errorf("journal left open: %s", js(st.Journal))
	}
	if lc := st.LastChange; lc == nil || len(lc.Changes) != 1 || lc.Changes[0].From.Ref != "b1" || lc.RequestID != res.RequestID {
		t.Errorf("last_change = %s", js(lc))
	}
	if st.Last == nil || st.Last.RequestID != res.RequestID || st.Last.Outcome != OutcomeCommitted {
		t.Errorf("last = %s", js(st.Last))
	}
	// Only the components that changed are in the plan; pruning keeps
	// current and previous.
	if len(res.Components) != 1 || res.Components[0].Name != "be" || res.Components[0].Running.Ref != "b2" {
		t.Errorf("components = %s", js(res.Components))
	}
	if k := ft.kept["be"]; len(k) != 2 {
		t.Errorf("prune kept %s", js(ft.kept))
	}
}

func TestEngineNothingToDo(t *testing.T) {
	ft := newFakeTarget()
	a := fakeAgent(t, ft)
	fakeDeploy(a, "be=b1")
	if res := fakeDeploy(a, "be=b1"); res.Outcome != OutcomeNothingToDo || res.Err != nil {
		t.Errorf("redeploy: %s %v", res.Outcome, res.Err)
	}
	if ft.called("Apply") != 1 {
		t.Errorf("applied %d times", ft.called("Apply"))
	}
}

func TestEngineRollsBackAnUnhealthyDeploy(t *testing.T) {
	ft := newFakeTarget()
	a := fakeAgent(t, ft)
	fakeDeploy(a, "be=b1")
	ft.broken["b2"] = true
	res := fakeDeploy(a, "be=b2")
	if res.Outcome != OutcomeRolledBack || !strings.Contains(res.Error, "rolled back to the previous release") || res.FailedPhase != PhaseApplying {
		t.Fatalf("result = %s", js(res))
	}
	if got := refsOf(ft.liveCopy()); got != "be=b1" {
		t.Errorf("live = %s", got)
	}
	st := mustState(t, a)
	if st.Components["be"].Current.Ref != "b1" || st.Journal != nil || st.Last.Outcome != OutcomeRolledBack {
		t.Errorf("state = %s", js(st))
	}
	if res.Components[0].Running.Ref != "b1" {
		t.Errorf("running = %s", js(res.Components))
	}
}

func TestEngineFailedRollbackLeavesTheJournalOpen(t *testing.T) {
	ft := newFakeTarget()
	a := fakeAgent(t, ft)
	fakeDeploy(a, "be=b1")
	ft.broken["b2"], ft.broken["b1"] = true, true
	res := fakeDeploy(a, "be=b2")
	if res.Outcome != OutcomeRollbackFailed || !strings.Contains(res.Error, "ROLLBACK FAILED") || res.OpenJournal == nil {
		t.Fatalf("result = %s", js(res))
	}
	st := mustState(t, a)
	if st.Journal == nil || st.Journal.Phase != PhaseRollbackFailed || st.Components["be"].Current.Ref != "b1" {
		t.Errorf("state = %s", js(st))
	}
}

func TestEngineFirstDeployFailsInPlace(t *testing.T) {
	ft := newFakeTarget()
	a := fakeAgent(t, ft)
	ft.broken["b1"] = true
	res := fakeDeploy(a, "be=b1")
	if res.Outcome != OutcomeFailedInPlace || !strings.Contains(res.Error, "no previous release") {
		t.Fatalf("result = %s", js(res))
	}
	if ft.called("Revert") != 0 {
		t.Error("reverted with nothing to revert to")
	}
	st := mustState(t, a)
	if st.Components["be"] != nil || st.Journal != nil {
		t.Errorf("a release that never passed was recorded: %s", js(st))
	}
}

func TestEngineAbortsBeforeAnythingChanges(t *testing.T) {
	for _, step := range []string{"Receive", "Stage", "PreSwap"} {
		t.Run(step, func(t *testing.T) {
			ft := newFakeTarget()
			ft.preSwap = true
			a := fakeAgent(t, ft)
			fakeDeploy(a, "be=b1")
			ft.fail[step] = errors.New("boom")
			res := fakeDeploy(a, "be=b2")
			if res.Outcome != OutcomeAborted || !strings.Contains(res.Error, "nothing was changed") {
				t.Fatalf("result = %s", js(res))
			}
			if ft.called("Apply") != 1 || refsOf(ft.liveCopy()) != "be=b1" {
				t.Errorf("changed things: %v", ft.calls)
			}
			if st := mustState(t, a); st.Journal != nil || st.Last.Outcome != OutcomeAborted {
				t.Errorf("state = %s", js(st))
			}
		})
	}
}

func TestEngineRollbackRevertsTheLastChange(t *testing.T) {
	ft := newFakeTarget()
	a := fakeAgent(t, ft)
	fakeDeploy(a, "be=b1", "fe=f1")
	fakeDeploy(a, "be=b2")
	res := fakeRollback(a)
	if res.Outcome != OutcomeCommitted {
		t.Fatalf("rollback: %s", js(res))
	}
	if got := refsOf(ft.liveCopy()); got != "be=b1 fe=f1" {
		t.Errorf("live = %s", got)
	}
	// Rolling back again undoes the rollback.
	if res := fakeRollback(a); res.Outcome != OutcomeCommitted || refsOf(ft.liveCopy()) != "be=b2 fe=f1" {
		t.Errorf("second rollback: %s, live %s", res.Outcome, refsOf(ft.liveCopy()))
	}
}

func TestEngineRollbackNeedsSomethingToRollBackTo(t *testing.T) {
	ft := newFakeTarget()
	a := fakeAgent(t, ft)
	if res := fakeRollback(a); res.Err == nil || !strings.Contains(res.Error, "never been deployed") {
		t.Errorf("never deployed: %s", js(res))
	}
	fakeDeploy(a, "be=b1")
	if res := fakeRollback(a); res.Err == nil || !strings.Contains(res.Error, "first deploy") {
		t.Errorf("first deploy: %s", js(res))
	}
}

// S1: if the journal can't be written before a step, that step doesn't
// run.
func TestEngineNoWriteNoAct(t *testing.T) {
	// Writes in a deploy: received, staged, pre_deployed, applying, ...
	for k, step := range map[int]string{1: "Stage", 3: "PreSwap", 4: "Apply"} {
		t.Run(step, func(t *testing.T) {
			ft := newFakeTarget()
			ft.preSwap = true
			a := fakeAgent(t, ft)
			fakeDeploy(a, "be=b1")
			ft.calls = nil
			a.fs = &faultFS{failAt: k}
			res := fakeDeploy(a, "be=b2")
			if res.Outcome != OutcomeAborted {
				t.Fatalf("result = %s", js(res))
			}
			if ft.called(step) != 0 {
				t.Errorf("%s ran after its journal write failed: %v", step, ft.calls)
			}
			if refsOf(ft.liveCopy()) != "be=b1" {
				t.Errorf("live changed: %s", refsOf(ft.liveCopy()))
			}
		})
	}
}

// C9: health passed but the commit can't be written.
func TestEngineUncommitted(t *testing.T) {
	ft := newFakeTarget()
	a := fakeAgent(t, ft)
	fakeDeploy(a, "be=b1")
	a.fs = &faultFS{failAt: 6} // received, staged, pre_deployed, applying, healthy, [commit]
	res := fakeDeploy(a, "be=b2")
	if res.Outcome != OutcomeUncommitted || res.Err == nil || !strings.Contains(res.Error, "recording it failed") {
		t.Fatalf("result = %s", js(res))
	}
	if st := mustState(t, a); st.Journal == nil || st.Journal.Phase != PhaseHealthy {
		t.Errorf("journal = %s, want it left at healthy", js(st.Journal))
	}
}

func TestEngineRefusesBadRequestsBeforeTheLock(t *testing.T) {
	ft := newFakeTarget()
	a := fakeAgent(t, ft)
	a.lock = func(context.Context, string, func()) (func(), error) {
		t.Fatal("locked for a bad request")
		return nil, nil
	}
	for _, req := range []Request{
		{Operation: OpDeploy, Project: "nope"},
		{Operation: OpDeploy, Project: "st", Images: []string{"garbage"}},
		{Operation: OpRollback, Project: "st", Images: []string{"be=b1"}},
		{Operation: "frobnicate", Project: "st"},
	} {
		if res := a.Do(context.Background(), req); res.Outcome != OutcomeRefused || res.Err == nil {
			t.Errorf("%+v: %s", req, js(res))
		}
	}
}

// The engine must never write state from a defer: a crashed process runs
// none, so anything written there would be written by the tests' model of
// a crash but not by a real one.
func TestEngineNeverWritesStateFromADefer(t *testing.T) {
	fset := token.NewFileSet()
	for _, file := range []string{"engine.go", "recover.go"} {
		f, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			d, ok := n.(*ast.DeferStmt)
			if !ok {
				return true
			}
			ast.Inspect(d.Call, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && slices.Contains([]string{"write", "save", "close", "commit", "abort", "rollBack"}, id.Name) {
					t.Errorf("%s: a defer calls %s", fset.Position(d.Pos()), id.Name)
				}
				return true
			})
			return true
		})
	}
}
