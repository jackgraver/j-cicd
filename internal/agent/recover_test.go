package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// interrupted sets up the motivating crash: Z then A deployed (A current,
// Z previous), then a deploy of B interrupted at phase, with the live
// system as the given refs.
func interrupted(t *testing.T, phase Phase, live string) (*Agent, *fakeTarget) {
	t.Helper()
	ft := newFakeTarget()
	a := fakeAgent(t, ft)
	for _, ref := range []string{"z", "a"} {
		if res := fakeDeploy(a, "be="+ref, "fe=f"); !res.OK() {
			t.Fatalf("deploy %s: %s", ref, js(res))
		}
	}
	st := mustState(t, a)
	from := *st.Components["be"].Current
	st.Journal = &Journal{RequestID: "rq-b", Operation: OpDeploy, Kind: KindImages, Phase: phase, PID: 1,
		Changes: []Change{{Component: "be", From: &from, To: Release{Ref: "b", Tag: "tb"}}}}
	if phase == PhasePreDeployed {
		st.Journal.PreSwapContainer = "st-pre-swap-1"
	}
	if err := (stateStore{dir: a.cfg.StateDir, fs: osFS{}}).save("st", st); err != nil {
		t.Fatal(err)
	}
	ft.set("be", Release{Ref: live})
	ft.calls = nil
	return a, ft
}

func recoverOp(a *Agent) *Result {
	return a.Do(context.Background(), Request{Operation: OpRecover, Project: "st"})
}

func TestRecoverByPhase(t *testing.T) {
	cases := []struct {
		phase   Phase
		live    string // be's live release at the crash
		broken  bool   // b fails its health check
		outcome Outcome
		current string // be's committed current afterwards
		running string
	}{
		{PhaseReceived, "a", false, OutcomeAborted, "a", "a"},
		{PhaseStaged, "a", false, OutcomeAborted, "a", "a"},
		{PhasePreDeployed, "a", false, OutcomeAborted, "a", "a"},
		{PhaseApplying, "b", false, OutcomeRolledBack, "a", "a"}, // never roll forward from applying
		{PhaseApplying, "a", false, OutcomeRolledBack, "a", "a"}, // crashed before the first change
		{PhaseHealthy, "b", false, OutcomeCommitted, "b", "b"},
		{PhaseHealthy, "b", true, OutcomeRolledBack, "a", "a"}, // died since it passed
		{PhaseRollingBack, "b", false, OutcomeRolledBack, "a", "a"},
	}
	for _, tc := range cases {
		name := string(tc.phase) + "/live=" + tc.live
		if tc.broken {
			name += "/broken"
		}
		t.Run(name, func(t *testing.T) {
			a, ft := interrupted(t, tc.phase, tc.live)
			ft.broken["b"] = tc.broken
			res := recoverOp(a)
			if res.Recovered == nil || res.Recovered.Phase != tc.phase || res.Recovered.Outcome != tc.outcome || res.Outcome != tc.outcome {
				t.Fatalf("result = %s", js(res))
			}
			st := mustState(t, a)
			if st.Journal != nil {
				t.Errorf("journal still open: %s", js(st.Journal))
			}
			if got := st.Components["be"].Current.Ref; got != tc.current {
				t.Errorf("current = %s, want %s", got, tc.current)
			}
			if got := ft.liveCopy()["be"].Ref; got != tc.running {
				t.Errorf("running = %s, want %s", got, tc.running)
			}
			if st.Last == nil || st.Last.RequestID != "rq-b" || st.Last.Outcome != tc.outcome {
				t.Errorf("last = %s, want the interrupted deploy's outcome", js(st.Last))
			}
			if tc.outcome == OutcomeCommitted {
				if p := st.Components["be"].Previous; p == nil || p.Ref != "a" || st.LastChange.RequestID != "rq-b" {
					t.Errorf("committed state = %s", js(st))
				}
			}
			if tc.phase == PhasePreDeployed && (len(ft.stops) != 1 || ft.stops[0] != "st-pre-swap-1") {
				t.Errorf("pre_swap container not stopped: %v", ft.stops)
			}
			// I7: recovering again changes nothing.
			if again := recoverOp(a); again.Outcome != OutcomeNothingToDo || again.Recovered != nil {
				t.Errorf("second recover = %s", js(again))
			}
		})
	}
}

func TestRollbackAfterAnInterruptedDeployDoesNotSkipARelease(t *testing.T) {
	// The motivating bug: B interrupted after `compose up`. Before the
	// journal, rollback reverted A's change and went to Z.
	a, ft := interrupted(t, PhaseApplying, "b")
	res := fakeRollback(a)
	if res.Outcome != OutcomeRolledBack || res.Recovered == nil || res.Recovered.Phase != PhaseApplying {
		t.Fatalf("result = %s", js(res))
	}
	if got := ft.liveCopy()["be"].Ref; got != "a" {
		t.Errorf("running %s, want a (the release before the interrupted deploy)", got)
	}
	st := mustState(t, a)
	if st.Components["be"].Current.Ref != "a" || st.Components["be"].Previous.Ref != "z" {
		t.Errorf("state = %s", js(st.Components))
	}
}

func TestRollbackAfterAnInterruptedCommitRevertsIt(t *testing.T) {
	// Rolled forward (B had passed), then the rollback asked for reverts
	// B as the last committed deploy.
	a, ft := interrupted(t, PhaseHealthy, "b")
	res := fakeRollback(a)
	if res.Outcome != OutcomeCommitted || res.Recovered == nil || res.Recovered.Outcome != OutcomeCommitted {
		t.Fatalf("result = %s", js(res))
	}
	if got := ft.liveCopy()["be"].Ref; got != "a" {
		t.Errorf("running %s, want a", got)
	}
	if st := mustState(t, a); st.Components["be"].Current.Ref != "a" || st.Components["be"].Previous.Ref != "b" {
		t.Errorf("state = %s", js(st.Components))
	}
}

func TestDeployRecoversFirst(t *testing.T) {
	a, ft := interrupted(t, PhaseApplying, "b")
	res := fakeDeploy(a, "be=c", "fe=f")
	if res.Outcome != OutcomeCommitted || res.Recovered == nil || res.Recovered.Outcome != OutcomeRolledBack {
		t.Fatalf("result = %s", js(res))
	}
	// C's from is the last committed release, A, not the interrupted B.
	if st := mustState(t, a); st.Components["be"].Previous.Ref != "a" || ft.liveCopy()["be"].Ref != "c" {
		t.Errorf("state = %s", js(st.Components))
	}
}

func TestFailedRollbackNeedsAnOperator(t *testing.T) {
	setup := func(t *testing.T) (*Agent, *fakeTarget) {
		a, ft := interrupted(t, PhaseRollbackFailed, "b")
		st := mustState(t, a)
		st.Journal.FailedPhase, st.Journal.Error = PhaseApplying, "b unhealthy; ROLLBACK FAILED"
		(stateStore{dir: a.cfg.StateDir, fs: osFS{}}).save("st", st)
		return a, ft
	}
	t.Run("recover leaves it", func(t *testing.T) {
		a, ft := setup(t)
		res := recoverOp(a)
		if res.Outcome != OutcomeRollbackFailed || res.OpenJournal == nil || ft.called("Revert") != 0 {
			t.Errorf("result = %s, calls %v", js(res), ft.calls)
		}
		if st := mustState(t, a); st.Journal == nil || st.Journal.Phase != PhaseRollbackFailed {
			t.Error("journal closed by an unattended recover")
		}
	})
	t.Run("rollback retries once", func(t *testing.T) {
		a, ft := setup(t)
		res := fakeRollback(a)
		if res.Outcome != OutcomeRolledBack || res.Recovered == nil || res.Recovered.Phase != PhaseRollbackFailed || ft.called("Revert") != 1 {
			t.Fatalf("result = %s", js(res))
		}
		if mustState(t, a).Journal != nil || ft.liveCopy()["be"].Ref != "a" {
			t.Error("not rolled back")
		}
	})
	t.Run("rollback that fails again keeps it open", func(t *testing.T) {
		a, ft := setup(t)
		ft.broken["a"] = true
		if res := fakeRollback(a); res.Outcome != OutcomeRollbackFailed || res.OpenJournal == nil {
			t.Fatalf("result = %s", js(res))
		}
		if st := mustState(t, a); st.Journal == nil || st.Journal.Phase != PhaseRollbackFailed {
			t.Error("journal closed")
		}
	})
	t.Run("deploy supersedes it", func(t *testing.T) {
		a, ft := setup(t)
		res := fakeDeploy(a, "be=c")
		if res.Outcome != OutcomeCommitted || res.Recovered == nil || res.Recovered.Outcome != OutcomeSuperseded || res.Recovered.RequestID != "rq-b" {
			t.Fatalf("result = %s", js(res))
		}
		st := mustState(t, a)
		if st.Journal != nil || st.Components["be"].Current.Ref != "c" || st.Components["be"].Previous.Ref != "a" {
			t.Errorf("state = %s", js(st))
		}
		if st.Last.Recovered == nil || st.Last.Recovered.Outcome != OutcomeSuperseded {
			t.Errorf("the superseded journal isn't in last: %s", js(st.Last))
		}
		_ = ft
	})
}

// F4 on the real files target: the agent died part-way through the
// install, leaving B on disk and a temp file beside it. Recovery removes
// the temp file and puts A back, before reconcile could adopt B.
func TestFilesRecoverAnInterruptedInstall(t *testing.T) {
	fx := newFilesFixture(t)
	if err := fx.deploy("vA", "cA"); err != nil {
		t.Fatal(err)
	}
	// B stored and journaled at applying; the "crash" installed it and
	// left a temp file.
	if err := storeBlob(fx.cfg.StateDir, "bot", hashOf("vB"), "mini-bot", strings.NewReader("vB")); err != nil {
		t.Fatal(err)
	}
	st := fx.full()
	from := *st.Components["mini-bot"].Current
	st.Journal = &Journal{RequestID: "rq-b", Operation: OpDeploy, Kind: KindFiles, Phase: PhaseApplying,
		Changes: []Change{{Component: "mini-bot", From: &from, To: Release{Ref: "sha256:" + hashOf("vB"), Tag: "cB"}}}}
	if err := (stateStore{dir: fx.cfg.StateDir, fs: osFS{}}).save("bot", st); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(fx.bin, []byte("vB"), 0o755)
	tmp := filepath.Join(filepath.Dir(fx.bin), ".mini-bot.j-cicd-12345")
	os.WriteFile(tmp, []byte("v"), 0o600)

	res := fx.agent.Do(context.Background(), Request{Operation: OpRecover, Project: "bot"})
	if res.Outcome != OutcomeRolledBack {
		t.Fatalf("result = %s", js(res))
	}
	if fx.live() != "vA" {
		t.Errorf("installed %q, want vA back", fx.live())
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Error("temp file left beside the target")
	}
	if c := fx.state(); c.Current.Ref != "sha256:"+hashOf("vA") || c.Current.Origin != OriginDeployed {
		t.Errorf("B was adopted: %s", js(c))
	}
}

// C5 on the real compose target: the pre_swap container keeps running
// after the agent dies; recovery stops it.
func TestComposeRecoverStopsAnOrphanedPreSwap(t *testing.T) {
	cfg, docker := withPreSwap(t, 0), &fakeDocker{}
	a := testAgent(cfg, docker)
	deploy(t, a, []string{beV1}, "")
	st := state(t, cfg)
	from := *st.Components["backend"].Current
	st.Journal = &Journal{RequestID: "rq-b", Operation: OpDeploy, Kind: KindImages, Phase: PhasePreDeployed, PreSwapContainer: "st-pre-swap-x",
		Changes: []Change{{Component: "backend", From: &from, To: Release{Ref: beV2Digest, Tag: "c2"}}}}
	(stateStore{dir: cfg.StateDir, fs: osFS{}}).save("st", st)
	docker.calls = nil

	res := a.Do(context.Background(), Request{Operation: OpRecover, Project: "st"})
	if res.Outcome != OutcomeAborted {
		t.Fatalf("result = %s", js(res))
	}
	if len(docker.calls) == 0 || docker.calls[0] != "docker stop -t 30 st-pre-swap-x" {
		t.Errorf("calls = %q", docker.calls)
	}
	if ups := docker.composeCalls("up"); len(ups) != 0 {
		t.Errorf("recreated containers: %q", ups)
	}
}
