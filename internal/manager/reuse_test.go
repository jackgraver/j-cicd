package manager

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"j-cicd/internal/config"
	"j-cicd/internal/github"
	"j-cicd/internal/pipeline"
	"j-cicd/internal/store"
)

// reuseConfig has a step that may be reused and one that may not.
const reuseConfig = `name: app
branch: main
remote: origin
steps:
  - name: stamp
    run: make stamp
  - name: e2e
    run: make e2e
    reuse: 1h
`

// stepStage is run's stage for the step named name.
func stepStage(t *testing.T, run store.Run, name string) store.RunStage {
	t.Helper()
	for _, s := range run.Stages {
		if s.Kind == pipeline.KindStep && s.Name == name {
			return s
		}
	}
	t.Fatalf("run %s has no step %s: %s", run.ID, name, stageList(run))
	return store.RunStage{}
}

// ran counts the commands rr ran that contain cmd.
func ran(rr *prRunner, cmd string) int {
	n := 0
	for _, c := range rr.calls {
		if strings.Contains(c.cmd, cmd) {
			n++
		}
	}
	return n
}

// The pass a merge's trial records is reused by the run of the commit
// GitHub's squash merge makes: a different commit, the same tree. A step
// without reuse: runs both times.
func TestMergeTrialPassIsReusedByTheRelease(t *testing.T) {
	st, target, origin, _ := remoteRepo(t)
	pr := openPR(t, origin, 7, map[string]string{"pr.txt": "from the PR\n", ".cicd.yaml": reuseConfig})
	pushToMain(t, origin, "other.txt")
	rr := &prRunner{}
	merge, err := Merge(context.Background(), st, target, 7, github.MethodSquash, Options{Runner: rr, GitHub: &fakeGitHub{pr: pr}})
	if err != nil {
		t.Fatal(err)
	}
	trial := stepStage(t, merge, "e2e")
	if merge.Tree == "" || trial.ReuseKey == "" || trial.ReusedFrom != "" {
		t.Fatalf("merge recorded tree %q, e2e %+v", merge.Tree, trial)
	}
	if stepStage(t, merge, "stamp").ReuseKey != "" {
		t.Error("a step without reuse: has a key")
	}

	// What GitHub does on a squash merge, from a separate clone.
	other := filepath.Join(t.TempDir(), "gh")
	gitT(t, filepath.Dir(other), "clone", "-q", "-b", "main", origin, other)
	gitT(t, other, "fetch", "-q", "origin", "refs/pull/7/head")
	gitT(t, other, "merge", "-q", "--squash", "FETCH_HEAD")
	gitT(t, other, "commit", "-q", "-m", "PR work (#7)")
	gitT(t, other, "push", "-q", "origin", "main")

	write(t, target.ConfigPath, reuseConfig)
	plan, err := MakePlan(context.Background(), st, target, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if ps := plan.Steps[1]; ps.Reuse != "1h" || ps.ReusedFrom != merge.ID || !strings.Contains(plan.Describe(), "[reused: passed in merge "+merge.ID) {
		t.Errorf("plan step = %+v\n%s", ps, plan.Describe())
	}
	rr = &prRunner{}
	run, err := Run(context.Background(), st, target, Options{Runner: rr})
	if err != nil {
		t.Fatal(err)
	}
	if run.Tree != merge.Tree {
		t.Errorf("release tree %s, trial tree %s", run.Tree, merge.Tree)
	}
	if e2e := stepStage(t, run, "e2e"); e2e.ReusedFrom != merge.ID || e2e.Status != pipeline.StageOK || e2e.ReuseKey != trial.ReuseKey {
		t.Errorf("release e2e = %+v, want reused from %s", e2e, merge.ID)
	}
	if e2e := stepStage(t, run, "e2e"); e2e.StartedAt.Before(run.StartedAt) || e2e.StartedAt.After(run.FinishedAt) {
		t.Errorf("reused step started at %s, want within the run", e2e.StartedAt)
	}
	if ran(rr, "make e2e") != 0 || ran(rr, "make stamp") != 1 {
		t.Errorf("commands = %+v, want stamp only", rr.calls)
	}

	// A second release reuses the original pass, not the reuse.
	again, err := Run(context.Background(), st, target, Options{Runner: &prRunner{}})
	if err != nil {
		t.Fatal(err)
	}
	if from := stepStage(t, again, "e2e").ReusedFrom; from != merge.ID {
		t.Errorf("second release reused %q, want %s", from, merge.ID)
	}

	// --no-reuse runs it, and still records its pass.
	rr = &prRunner{}
	forced, err := Run(context.Background(), st, target, Options{Runner: rr, NoReuse: true})
	if err != nil {
		t.Fatal(err)
	}
	if e2e := stepStage(t, forced, "e2e"); ran(rr, "make e2e") != 1 || e2e.ReusedFrom != "" || e2e.ReuseKey != trial.ReuseKey {
		t.Errorf("--no-reuse: e2e %+v, commands %+v", e2e, rr.calls)
	}
}

// A new commit on the branch changes the tree, so the step runs again;
// the project directory as on disk has no tree and records no key.
func TestChangedTreeAndWorkingDirDontReuse(t *testing.T) {
	st, target, origin, _ := remoteRepo(t)
	pushConfig := func(file string) {
		other := filepath.Join(t.TempDir(), "c")
		gitT(t, filepath.Dir(other), "clone", "-q", "-b", "main", origin, other)
		write(t, filepath.Join(other, ".cicd.yaml"), reuseConfig)
		write(t, filepath.Join(other, file), file+"\n")
		gitT(t, other, "add", ".")
		gitT(t, other, "commit", "-q", "-m", file)
		gitT(t, other, "push", "-q", "origin", "main")
	}
	write(t, target.ConfigPath, reuseConfig)
	pushConfig("a.txt")
	first, err := Run(context.Background(), st, target, Options{Runner: &prRunner{}})
	if err != nil {
		t.Fatal(err)
	}
	pushConfig("b.txt")
	rr := &prRunner{}
	second, err := Run(context.Background(), st, target, Options{Runner: rr})
	if err != nil {
		t.Fatal(err)
	}
	if second.Tree == first.Tree || ran(rr, "make e2e") != 1 || stepStage(t, second, "e2e").ReusedFrom != "" {
		t.Errorf("new tree: reused %+v", stepStage(t, second, "e2e"))
	}

	check, err := Check(context.Background(), st, target, "", Options{Runner: &prRunner{}})
	if err != nil {
		t.Fatal(err)
	}
	if check.Tree != "" || stepStage(t, check, "e2e").ReuseKey != "" || stepStage(t, check, "e2e").ReusedFrom != "" {
		t.Errorf("working-dir check: tree %q, e2e %+v", check.Tree, stepStage(t, check, "e2e"))
	}
}

// Only a pass of the same key, as an original pass, in a run started
// within the step's window counts.
func TestReuserLookup(t *testing.T) {
	cfg := &config.Config{Steps: []config.Step{
		{Name: "e2e", Run: "make e2e", Reuse: &config.Duration{Duration: time.Hour}},
		{Name: "lint", Run: "make lint"},
	}}
	e2e := &cfg.Steps[0]
	now := time.Now()
	key := reuseKey("tree1", stepsHash(cfg), e2e)
	pass := func(id string, age time.Duration, s store.RunStage) store.Run {
		s.Kind, s.Name = pipeline.KindStep, "e2e"
		return store.Run{ID: id, Kind: store.KindCheck, StartedAt: now.Add(-age), Stages: []store.RunStage{s}}
	}
	r := &reuser{tree: "tree1", defsHash: stepsHash(cfg), now: now, runs: []store.Run{
		pass("reused", time.Minute, store.RunStage{Status: "ok", ReuseKey: key, ReusedFrom: "x"}),
		pass("failed", 2*time.Minute, store.RunStage{Status: "failed", ReuseKey: key}),
		pass("other", 3*time.Minute, store.RunStage{Status: "ok", ReuseKey: "different"}),
		pass("good", 10*time.Minute, store.RunStage{Status: "ok", ReuseKey: key}),
	}}
	if got := r.reuse(e2e); got.From != "good" || got.Key != key || !strings.Contains(got.Note, "passed in check good (started 10m ago)") {
		t.Errorf("reuse = %+v, want the pass in good", got)
	}
	if got := r.reuse(&cfg.Steps[1]); got != (pipeline.StepReuse{}) {
		t.Errorf("a step without reuse: = %+v", got)
	}
	r.runs[3].StartedAt = now.Add(-2 * time.Hour)
	if got := r.reuse(e2e); got.From != "" {
		t.Errorf("outside the window: reused %+v", got)
	}

	changed := &config.Config{Steps: append([]config.Step(nil), cfg.Steps...)}
	changed.Steps[1].Run = "make lint2"
	for name, k := range map[string]string{
		"another tree":         reuseKey("tree2", stepsHash(cfg), e2e),
		"another earlier step": reuseKey("tree1", stepsHash(changed), e2e),
		"another command":      reuseKey("tree1", stepsHash(cfg), &config.Step{Name: "e2e", Run: "make e2e2"}),
		"another dir":          reuseKey("tree1", stepsHash(cfg), &config.Step{Name: "e2e", Run: "make e2e", Dir: "x"}),
	} {
		if k == key {
			t.Errorf("%s has the same key", name)
		}
	}
}
