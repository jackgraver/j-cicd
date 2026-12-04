package manager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"j-cicd/internal/pipeline"
	"j-cicd/internal/runlog"
	"j-cicd/internal/store"
)

// Concurrent stages reach the log as one block each, in the order they
// end, and the failure tail is the first failed stage's own output, not a
// sibling's that ended (failed) after it.
func TestRecordConcurrentStagesAsBlocks(t *testing.T) {
	st, target := setup(t, twoSteps)
	var progress strings.Builder
	run, err := record(context.Background(), st, store.Run{Project: target.Name, Dir: target.Dir},
		Options{Progress: &progress}, "test", func(env *runEnv) error {
			env.tracker.Begin(pipeline.KindStep, "before")
			fmt.Fprintln(env.out, "before output")
			env.tracker.End(nil)
			a := env.tracker.Start(pipeline.KindStep, "a")
			b := env.tracker.Start(pipeline.KindStep, "b")
			c := env.tracker.Start(pipeline.KindStep, "c")
			fmt.Fprintln(a, "a line 1")
			fmt.Fprintln(b, "b line 1")
			fmt.Fprintln(c, "c line 1")
			fmt.Fprintln(a, "a line 2")
			fmt.Fprint(b, "b no newline")
			c.End(nil)
			failure := errors.New("step b failed")
			b.End(failure)
			a.End(errors.New("cancelled"))
			return failure
		})
	if err == nil {
		t.Fatal("want the failure")
	}
	got, _ := st.GetRun(run.ID)
	if want := "b line 1|b no newline"; strings.Join(got.Failure.Tail, "|") != want {
		t.Errorf("tail = %q, want b's output only", got.Failure.Tail)
	}
	if !strings.Contains(progress.String(), "b line 1\nb no newline\n---") || strings.Contains(progress.String(), "a line") {
		t.Errorf("concise output should show b's lines only:\n%s", progress.String())
	}

	data, err := os.ReadFile(st.LogPath(run.ID))
	if err != nil {
		t.Fatal(err)
	}
	for stage, want := range map[string]string{
		"step a":      "a line 1\na line 2\n",
		"step b":      "b line 1\nb no newline\n",
		"c":           "c line 1\n",
		"step before": "before output\n",
	} {
		out, err := runlog.Filter{Stage: stage}.Apply(data)
		if err != nil {
			t.Fatalf("--stage %s: %v", stage, err)
		}
		if !strings.Contains(string(out), want) || strings.Count(string(out), "line") != strings.Count(want, "line") {
			t.Errorf("--stage %s =\n%s\nwant %q and nothing from other stages", stage, out, want)
		}
	}
	// Blocks in the order the stages ended.
	log := string(data)
	if !(strings.Index(log, "== stage step c ==") < strings.Index(log, "== stage step b ==") &&
		strings.Index(log, "== stage step b ==") < strings.Index(log, "== stage step a ==")) {
		t.Errorf("blocks out of end order:\n%s", log)
	}
	var stages []string
	for _, s := range got.Stages {
		stages = append(stages, s.Name+":"+s.Status)
	}
	if want := "before:ok a:failed b:failed c:ok"; strings.Join(stages, " ") != want {
		t.Errorf("stages = %v, want %s", stages, want)
	}
}
