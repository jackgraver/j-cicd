package manager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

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

const groupFailure = `name: app
steps:
  - name: setup
    run: echo ready
  - name: slow
    group: checks
    run: echo slow-start; sleep 10; echo slow-end
  - name: broken
    group: checks
    run: sleep 0.2; echo broken-out; exit 3
  - name: after
    run: echo after
`

// End to end with real processes: a failing step in a group stops its
// sibling (well before the sibling's 10s), the run's failure is that step
// with its own tail, and logs --stage and --grep read each step's block.
func TestGroupFailureEndToEnd(t *testing.T) {
	st, target := setup(t, groupFailure)
	var progress strings.Builder
	start := time.Now()
	run, err := Run(context.Background(), st, target, Options{Progress: &progress})
	if err == nil {
		t.Fatal("want failure")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("run took %s: the sibling wasn't stopped", d)
	}
	got, _ := st.GetRun(run.ID)
	f := got.Failure
	if f == nil || f.Kind != "step" || f.Stage != "broken" || f.ExitCode == nil || *f.ExitCode != 3 {
		t.Fatalf("failure = %+v, want step broken exit 3", f)
	}
	if tail := strings.Join(f.Tail, "|"); !strings.HasSuffix(tail, "|broken-out") || strings.Contains(tail, "slow") {
		t.Errorf("tail = %q, want broken's output only", f.Tail)
	}
	var stages []string
	for _, s := range got.Stages {
		stages = append(stages, s.Name+":"+s.Status)
	}
	if want := "setup:ok slow:failed broken:failed"; strings.Join(stages, " ") != want {
		t.Errorf("stages = %v, want %s", stages, want)
	}
	if !strings.Contains(progress.String(), "• step slow\n• step broken\n") || !strings.Contains(progress.String(), "broken-out\n---") {
		t.Errorf("concise output:\n%s", progress.String())
	}

	data, _ := os.ReadFile(st.LogPath(run.ID))
	out, err := runlog.Filter{Stage: "step slow"}.Apply(data)
	if err != nil || !strings.Contains(string(out), "slow-start") || strings.Contains(string(out), "broken-out") || strings.Contains(string(out), "\nslow-end") {
		t.Errorf("--stage 'step slow' = %q (%v), want slow's block only", out, err)
	}
	out, _ = runlog.Filter{Grep: regexp.MustCompile("broken-out"), Context: 1}.Apply(data)
	if strings.Contains(string(out), "slow-start") {
		t.Errorf("--grep context mixes in the sibling: %q", out)
	}
}

// The steps of a group really overlap, and each records its own time.
func TestGroupStepsOverlap(t *testing.T) {
	st, target := setup(t, `name: app
steps:
  - {name: a, group: g, run: sleep 1}
  - {name: b, group: g, run: sleep 1}
`)
	start := time.Now()
	run, err := Run(context.Background(), st, target, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 1800*time.Millisecond {
		t.Errorf("two 1s steps in a group took %s", d)
	}
	got, _ := st.GetRun(run.ID)
	for _, s := range got.Stages {
		if s.Status != "ok" || s.Seconds < 0.9 || s.Seconds > 1.7 {
			t.Errorf("stage %+v, want ok at about 1s", s)
		}
	}
}
