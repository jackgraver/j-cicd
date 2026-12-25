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
			fmt.Fprintln(b.Log(), "b log line")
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
		"step b":      "b line 1\nb log line\nb no newline\n",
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
	if tail := strings.Join(f.Tail, "|"); tail != "broken-out" {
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

// An image build runs alongside a sequential step that streams its output
// to the log. The build's block waits until the step has ended, so it
// never lands in the middle of the step's lines, and the failure tail is
// whichever stage failed first: here the build, though the step it
// stopped went on printing, and began, after it.
func TestRecordBuildDuringAStep(t *testing.T) {
	for _, buildFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("build fails first=%v", buildFirst), func(t *testing.T) {
			st, target := setup(t, twoSteps)
			run, _ := record(context.Background(), st, store.Run{Project: target.Name, Dir: target.Dir},
				Options{}, "test", func(env *runEnv) error {
					env.tracker.Begin(pipeline.KindStep, "stamp")
					env.tracker.End(nil)
					build := env.tracker.Start(pipeline.KindBuild, "be")
					env.tracker.Begin(pipeline.KindStep, "test")
					fmt.Fprintln(env.out, "test line 1")
					fmt.Fprintln(build, "build output")
					buildErr, stepErr := errors.New("docker build failed"), errors.New("step test failed")
					if buildFirst {
						build.End(buildErr)
						fmt.Fprintln(env.out, "test line 2 (being killed)")
						env.tracker.End(stepErr)
						return buildErr
					}
					fmt.Fprintln(env.out, "test line 2 (failing)")
					env.tracker.End(stepErr)
					build.End(errors.New("cancelled"))
					return stepErr
				})
			got, _ := st.GetRun(run.ID)
			wantTail := "test line 1|test line 2 (failing)"
			if buildFirst {
				wantTail = "build output"
			}
			if tail := strings.Join(got.Failure.Tail, "|"); tail != wantTail {
				t.Errorf("tail = %q, want %q", tail, wantTail)
			}
			data, _ := os.ReadFile(st.LogPath(run.ID))
			out, err := runlog.Filter{Stage: "step test"}.Apply(data)
			if err != nil || strings.Count(string(out), "test line") != 2 || strings.Contains(string(out), "build output") {
				t.Errorf("--stage 'step test' = %q (%v), want both of its lines and nothing else", out, err)
			}
			out, _ = runlog.Filter{Stage: "build be"}.Apply(data)
			if strings.Contains(string(out), "test line") || !strings.Contains(string(out), "build output") {
				t.Errorf("--stage 'build be' = %q, want its own block only", out)
			}
		})
	}
}

// The record says when each stage started and which group a step is in,
// enough to draw the run as a timeline. Both are there from the moment a
// stage begins, not only once it ends.
func TestStagesRecordStartAndGroup(t *testing.T) {
	st, target := setup(t, `name: app
steps:
  - {name: setup, run: "true"}
  - {name: a, group: g, run: make x}
  - {name: b, group: g, run: make x}
  - {name: alone, group: h, run: make alone}
`)
	var midRun []store.RunStage
	runner := &hookRunner{onRun: func(cmd string) {
		if strings.Contains(cmd, "make alone") {
			runs, _ := st.Runs(target.Name, 1)
			midRun = runs[0].Stages
		}
	}}
	run, err := Run(context.Background(), st, target, Options{Runner: runner})
	if err != nil {
		t.Fatal(err)
	}
	if len(midRun) != 4 || midRun[3].Status != "running" || midRun[3].Group != "h" || midRun[3].StartedAt.IsZero() {
		t.Errorf("stages mid-run = %+v, want alone running with its group and start", midRun)
	}
	got, err := st.GetRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var groups []string
	prev := got.StartedAt
	for _, s := range got.Stages {
		groups = append(groups, s.Name+":"+s.Group)
		if s.StartedAt.Before(prev) || s.StartedAt.After(got.FinishedAt) || s.StartedAt.Location() != time.UTC {
			t.Errorf("%s started at %s, want UTC, in order and within the run", s.Name, s.StartedAt)
		}
		prev = s.StartedAt
	}
	if want := "setup: a:g b:g alone:h"; strings.Join(groups, " ") != want {
		t.Errorf("groups = %v, want %s", groups, want)
	}
}
