package main

import (
	"encoding/json"
	"strings"
	"testing"

	"j-cicd/internal/cli"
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
		{"app", "12", "--deploy-dirty"}, // without --deploy
	} {
		if err := cmdMerge(args); err == nil || cli.ExitCode(err) != cli.ExitUsage {
			t.Errorf("merge %q: err = %v, want usage error", args, err)
		}
	}
}

func TestDeployRejectsConflictingFlags(t *testing.T) {
	for _, flag := range []string{"--plan", "--commit=abc", "--no-push", "--no-deploy"} {
		if err := cmdDeploy([]string{flag}); err == nil || cli.ExitCode(err) != cli.ExitUsage {
			t.Errorf("deploy %s: err = %v, want usage error", flag, err)
		}
	}
}

func TestGuideShort(t *testing.T) {
	short := guide.Short()
	if !strings.Contains(short, "## Short version") || strings.Contains(short, "## Rules") {
		t.Errorf("short guide should hold only the summary:\n%s", short)
	}
	if len(short) > len(guide.Text())/3 {
		t.Errorf("short guide is %d bytes of %d: not short", len(short), len(guide.Text()))
	}
	if err := cmdGuide([]string{"--short"}); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryLastAndLimit(t *testing.T) {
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
		out := captureStdout(t, func() {
			if err := cmdHistory(append([]string{"histproj", "--json"}, args...)); err != nil {
				t.Fatal(err)
			}
		})
		if err := json.Unmarshal([]byte(out), &runs); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return len(runs)
	}
	if n := count("--last"); n != 1 {
		t.Errorf("--last gave %d runs", n)
	}
	if n := count("--limit", "2"); n != 2 {
		t.Errorf("--limit 2 gave %d runs", n)
	}
	if n := count(); n != 3 {
		t.Errorf("default gave %d runs", n)
	}
}
