package main

import (
	"encoding/json"
	"strings"
	"testing"

	cli "github.com/jackgraver/j-cli"
	cliguide "github.com/jackgraver/j-cli/guide"
	"j-cicd/internal/guide"
	"j-cicd/internal/store"
)

func TestMergeRejectsBadArgs(t *testing.T) {
	for _, args := range [][]string{
		{},                     // no PR
		{"app", "12", "extra"}, // too many
		{"app", "twelve"},      // not a number
		{"app", "0"},           // not a PR
		{"app", "12", "--method=fast"},
		{"app", "12", "--deploy", "--deploy-dirty"}, // gone
	} {
		if _, _, err := dispatch(t, append([]string{"merge"}, args...)...); cli.ExitCode(err) != cli.ExitUsage {
			t.Errorf("merge %q: err = %v, want usage error", args, err)
		}
	}
}

func TestRunIsGone(t *testing.T) {
	if _, _, err := dispatch(t, "run"); cli.ExitCode(err) != cli.ExitUsage {
		t.Errorf("run: err = %v, want an unknown command", err)
	}
	for _, flag := range []string{"--no-push", "--no-deploy"} {
		if _, _, err := dispatch(t, "deploy", flag); cli.ExitCode(err) != cli.ExitUsage {
			t.Errorf("deploy %s: err = %v, want usage error", flag, err)
		}
	}
}

func TestGuideShort(t *testing.T) {
	short := cliguide.Short(guide.Text())
	if !strings.Contains(short, "## Short version") || strings.Contains(short, "## Rules") {
		t.Errorf("short guide should hold only the summary:\n%s", short)
	}
	if len(short) > len(guide.Text())/3 {
		t.Errorf("short guide is %d bytes of %d: not short", len(short), len(guide.Text()))
	}
	if out, _, err := dispatch(t, "guide", "--short"); err != nil || !strings.HasSuffix(out, short) {
		t.Fatalf("guide --short: %v\n%s", err, out)
	}
}

func TestHistoryLimit(t *testing.T) {
	st, err := openStore()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		h, err := st.StartRun(store.Run{Project: "histproj"})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Finish(store.StatusSuccess, ""); err != nil {
			t.Fatal(err)
		}
	}
	count := func(args ...string) int {
		var runs []map[string]any
		out, _, err := dispatch(t, append([]string{"history", "histproj", "-o", "json"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(out), &runs); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return len(runs)
	}
	if n := count("-n", "1"); n != 1 {
		t.Errorf("-n 1 gave %d runs", n)
	}
	if n := count("-n", "2"); n != 2 {
		t.Errorf("-n 2 gave %d runs", n)
	}
	if n := count(); n != 3 {
		t.Errorf("default gave %d runs", n)
	}
}

// Every release command plans; a plan's problem is exit 1 with the plan
// still on stdout, and nothing is recorded.
func TestPlanOnEveryReleaseCommand(t *testing.T) {
	dir := project(t, "name: plans\nsteps:\n  - name: hi\n    run: echo hi\n")
	for _, cmd := range []string{"check", "build"} {
		out, _, err := dispatch(t, cmd, dir, "--plan")
		if err != nil || !strings.Contains(out, "step 1:  hi: echo hi") {
			t.Errorf("%s --plan: %v\n%s", cmd, err, out)
		}
	}
	out, _, err := dispatch(t, "rollback", dir, "--plan")
	if cli.ExitCode(err) != cli.ExitFailure || !strings.Contains(out, "PROBLEM:") || !strings.Contains(out, "no deploy: section") {
		t.Errorf("rollback --plan without deploy: %v\n%s", err, out)
	}
	st, err := openStore()
	if err != nil {
		t.Fatal(err)
	}
	if runs, _ := st.Runs("plans", 0); len(runs) != 0 {
		t.Errorf("--plan recorded %d run(s)", len(runs))
	}
}
