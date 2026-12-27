package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"j-cicd/internal/github"
	"j-cicd/internal/pipeline"
	"j-cicd/internal/store"
)

const agentConfig = "name: agent\nbranch: main\nsteps:\n  - name: test\n    run: make agent-test\n    reuse: 1h\n"

// siblingRepo is remoteRepo with the target registered, and a project
// "agent" registered in the repository's agent/ directory (its config is on
// main already). PR 7 changes the given files.
func siblingRepo(t *testing.T, files map[string]string) (*store.Store, Target, *fakeGitHub) {
	t.Helper()
	st, target, origin, _ := remoteRepo(t)
	other := filepath.Join(t.TempDir(), "setup")
	gitT(t, filepath.Dir(other), "clone", "-q", "-b", "main", origin, other)
	agentDir := filepath.Join(target.Dir, "agent")
	for _, dir := range []string{filepath.Join(other, "agent"), agentDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, ".cicd.yaml"), agentConfig)
	}
	gitT(t, other, "add", ".")
	gitT(t, other, "commit", "-q", "-m", "add agent")
	gitT(t, other, "push", "-q", "origin", "main")

	for _, p := range []store.Project{{Name: target.Name, Dir: target.Dir}, {Name: "agent", Dir: agentDir}} {
		if _, err := st.AddProject(p); err != nil {
			t.Fatal(err)
		}
	}
	return st, target, &fakeGitHub{pr: openPR(t, origin, 7, files)}
}

func TestMergeWithRunsTheOtherProjectsSteps(t *testing.T) {
	st, target, gh := siblingRepo(t, map[string]string{"agent/main.rs": "x\n"})
	rr := &prRunner{}
	run, err := Merge(context.Background(), st, target, 7, github.MethodMerge, Options{Runner: rr, GitHub: gh, With: []string{"agent", "agent"}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := stageList(run), "merge trial:ok, step test:ok, step agent/test:ok, merge github:ok"; got != want {
		t.Errorf("stages = %s, want %s", got, want)
	}
	step := rr.find(t, "sh -c make agent-test")
	if filepath.Base(step.dir) != "agent" || !slices.Contains(step.files, "main.rs") {
		t.Errorf("agent's step ran in %s with %v, want the merged agent/", step.dir, step.files)
	}
	if stepStage(t, run, "agent/test").ReuseKey != "" {
		t.Error("agent's pass was recorded as reusable in another project's run")
	}
	if !slices.Equal(run.PR.With, []string{"agent"}) {
		t.Errorf("with = %v", run.PR.With)
	}
	if log, _ := os.ReadFile(st.LogPath(run.ID)); strings.Contains(string(log), "also changes project") {
		t.Error("warned about a project it tested")
	}
}

// failOn fails the commands containing cmd.
type failOn struct {
	recordingRunner
	cmd string
}

func (r *failOn) Run(ctx context.Context, dir, name string, args ...string) error {
	_ = r.recordingRunner.Run(ctx, dir, name, args...)
	if strings.Contains(strings.Join(args, " "), r.cmd) {
		return errors.New("exit status 1")
	}
	return nil
}

func TestMergeWithFailingOtherProjectDoesntMerge(t *testing.T) {
	st, target, gh := siblingRepo(t, map[string]string{"agent/main.rs": "x\n"})
	run, err := Merge(context.Background(), st, target, 7, github.MethodMerge, Options{Runner: &failOn{cmd: "agent-test"}, GitHub: gh, With: []string{"agent"}})
	if err == nil || len(gh.merges) != 0 {
		t.Fatalf("err = %v, merges = %v, want a failure and no merge", err, gh.merges)
	}
	if run.Failure == nil || run.Failure.Kind != pipeline.KindStep || run.Failure.Stage != "agent/test" {
		t.Errorf("failure = %+v", run.Failure)
	}
}

func TestMergeWithStartsFromACleanCheckout(t *testing.T) {
	st, target, gh := siblingRepo(t, map[string]string{
		".cicd.yaml":       "name: app\nbranch: main\nremote: origin\nsteps:\n  - run: touch agent/leftover && echo changed > agent/tracked\n",
		"agent/tracked":    "original\n",
		"agent/.cicd.yaml": "name: agent\nsteps:\n  - run: test ! -e leftover && grep -q original tracked && test \"$J_CICD_PROJECT\" = agent\n",
	})
	if _, err := Merge(context.Background(), st, target, 7, github.MethodMerge, Options{GitHub: gh, With: []string{"agent"}}); err != nil {
		t.Fatal(err)
	}
}

func TestMergeWarnsAboutAnUntestedProject(t *testing.T) {
	st, target, gh := siblingRepo(t, map[string]string{"agent/main.rs": "x\n"})
	plan, err := PlanMerge(context.Background(), st, target, 7, github.MethodMerge, false, Options{GitHub: gh})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Warnings) != 1 || len(plan.Problems) != 0 || !strings.Contains(plan.Describe(), "--with agent") {
		t.Errorf("plan = %+v", plan)
	}
	plan, err = PlanMerge(context.Background(), st, target, 7, github.MethodMerge, false, Options{GitHub: gh, With: []string{"agent"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Warnings) != 0 || len(plan.Steps) != 2 || plan.Steps[1].Name != "agent/test" {
		t.Errorf("plan with agent = %+v", plan)
	}

	var progress strings.Builder
	if _, err := Merge(context.Background(), st, target, 7, github.MethodMerge, Options{Runner: &prRunner{}, GitHub: gh, Progress: &progress}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(progress.String(), "warning: PR #7 also changes project agent (agent/)") {
		t.Errorf("progress:\n%s", progress.String())
	}
}

func TestMergeDoesntWarnAboutAnUntouchedProject(t *testing.T) {
	st, target, gh := siblingRepo(t, map[string]string{"pr.txt": "x\n"})
	plan, err := PlanMerge(context.Background(), st, target, 7, github.MethodMerge, false, Options{GitHub: gh})
	if err != nil || len(plan.Warnings) != 0 {
		t.Errorf("err = %v, warnings = %v", err, plan.Warnings)
	}
}

// From agent's side the other project is the one at the repository root.
func TestMergeWarnsAboutTheRootProjectOnlyWhenChanged(t *testing.T) {
	for file, want := range map[string]int{"agent/main.rs": 0, "pr.txt": 1} {
		st, target, gh := siblingRepo(t, map[string]string{file: "x\n", ".cicd.yaml": releaseConfig})
		agentDir := filepath.Join(target.Dir, "agent")
		agent := Target{Name: "agent", Dir: agentDir, ConfigPath: filepath.Join(agentDir, ".cicd.yaml")}
		plan, err := PlanMerge(context.Background(), st, agent, 7, github.MethodMerge, false, Options{GitHub: gh})
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Warnings) != want {
			t.Errorf("%s changed: warnings = %v, want %d", file, plan.Warnings, want)
		}
	}
}

func TestMergeWithRefusals(t *testing.T) {
	st, target, gh := siblingRepo(t, nil)
	elsewhere := t.TempDir()
	gitT(t, elsewhere, "init", "-q")
	if _, err := st.AddProject(store.Project{Name: "elsewhere", Dir: elsewhere}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]error{"elsewhere": ErrRefused, target.Name: ErrRefused, "nope": store.ErrNotFound} {
		run, err := Merge(context.Background(), st, target, 7, github.MethodMerge, Options{Runner: &prRunner{}, GitHub: gh, With: []string{name}})
		if !errors.Is(err, want) || run.ID != "" {
			t.Errorf("--with %s: err = %v, run %q, want %v and no run", name, err, run.ID, want)
		}
	}
	if out := gitT(t, target.Dir, "for-each-ref", "refs/j-cicd"); out != "" {
		t.Errorf("PR ref left behind: %s", out)
	}
}

func TestTouchedSiblings(t *testing.T) {
	sib := func(name, prefix, cfg string) sibling {
		dir := filepath.Join("/repo", prefix)
		return sibling{Target: Target{Name: name, Dir: dir, ConfigPath: filepath.Join(dir, cfg)}, prefix: prefix}
	}
	root, agent := sib("root", "", ".cicd.yaml"), sib("agent", "agent", ".cicd.yaml")
	twin := sib("twin", "app", ".cicd-twin.yaml")
	all := []sibling{root, agent, twin}
	for _, c := range []struct {
		target, file, want string
	}{
		{"app", "app/main.go", ""},
		{"app", "agent/src/main.rs", "agent"},
		{"app", "agentless/x", "root"},
		{"app", "README.md", "root"},
		{"app", "app/.cicd-twin.yaml", "twin"},
	} {
		var got []string
		for _, s := range touchedSiblings(all, c.target, []string{c.file}) {
			got = append(got, s.Name)
		}
		if strings.Join(got, ",") != c.want {
			t.Errorf("%s changed: touched %v, want %q", c.file, got, c.want)
		}
	}
}
