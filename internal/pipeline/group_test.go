package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"j-cicd/internal/config"
	"j-cicd/internal/execx"
)

// groupRunner runs each step's command as a Go function, so tests can make
// steps wait for each other, fail or hang. It implements WithOutput, and
// every command writes a line naming itself to the output it was given.
type groupRunner struct {
	steps map[string]func(ctx context.Context) error // by the step's run:
	out   io.Writer                                  // nil: the shared output
	mu    *sync.Mutex
	calls *[]string
}

func newGroupRunner(steps map[string]func(ctx context.Context) error) *groupRunner {
	return &groupRunner{steps: steps, mu: &sync.Mutex{}, calls: &[]string{}}
}

func (g *groupRunner) WithOutput(w io.Writer) execx.CommandRunner {
	c := *g
	c.out = w
	return &c
}

func (g *groupRunner) Run(ctx context.Context, dir, name string, args ...string) error {
	cmd := args[len(args)-1]
	g.mu.Lock()
	*g.calls = append(*g.calls, cmd)
	g.mu.Unlock()
	if g.out != nil {
		fmt.Fprintf(g.out, "output of %s\n", cmd)
	}
	if fn := g.steps[cmd]; fn != nil {
		return fn(ctx)
	}
	return nil
}

func (g *groupRunner) Output(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	if name == "docker" && len(args) > 1 && args[0] == "image" && args[1] == "inspect" {
		// Reading back a pushed digest: answered, and not a command of its own.
		repo, _, _ := strings.Cut(args[len(args)-1], ":")
		return []byte(repo + "@sha256:" + strings.Repeat("cd", 32) + "\n"), nil
	}
	return nil, g.Run(ctx, dir, name, args...)
}

func (g *groupRunner) ran() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), *g.calls...)
}

func groupCfg(t *testing.T) *config.Config {
	return loaded(t, &config.Config{
		Name: "demo",
		Steps: []config.Step{
			{Name: "first", Run: "first"},
			{Name: "a", Run: "a", Group: "checks"},
			{Name: "b", Run: "b", Group: "checks"},
			{Name: "last", Run: "last"},
		},
	})
}

type blockEnd struct {
	name, log, out string
	err            error
	first          bool
}

// trackedPipeline is a pipeline whose tracker records the blocks OnEnd gets.
func trackedPipeline(runner execx.CommandRunner, progress io.Writer) (*Pipeline, *[]blockEnd) {
	var ends []blockEnd
	tr := &StageTracker{OnEnd: func(e StageEnd) {
		ends = append(ends, blockEnd{e.Name, string(e.Log), string(e.Output), e.Err, e.First})
	}}
	p := New("/proj", Options{Runner: runner, Logger: log.New(io.Discard, "", 0), Stages: tr, Progress: progress, StepsOnly: true})
	return p, &ends
}

// The steps of a group run at the same time: each waits until the other
// has started, which would never happen if they ran one after another.
func TestGroupRunsStepsConcurrently(t *testing.T) {
	started := map[string]chan struct{}{"a": make(chan struct{}), "b": make(chan struct{})}
	meet := func(me, other string) func(context.Context) error {
		return func(ctx context.Context) error {
			close(started[me])
			select {
			case <-started[other]:
				return nil
			case <-time.After(5 * time.Second):
				return errors.New("the other step never started")
			}
		}
	}
	runner := newGroupRunner(map[string]func(context.Context) error{"a": meet("a", "b"), "b": meet("b", "a")})
	var progress strings.Builder
	p, ends := trackedPipeline(runner, &progress)
	res, err := p.Run(context.Background(), groupCfg(t))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var stages []string
	for _, s := range res.Stages {
		stages = append(stages, s.Name+":"+s.Status)
	}
	if want := "first:ok a:ok b:ok last:ok"; strings.Join(stages, " ") != want {
		t.Errorf("stages = %v, want %s", stages, want)
	}
	// Each concurrent step's own output, and only that, reaches OnEnd.
	if len(*ends) != 2 {
		t.Fatalf("OnEnd calls = %+v, want one per grouped step", *ends)
	}
	for _, e := range *ends {
		if e.err != nil || !strings.Contains(e.log, "["+e.name+"] "+e.name+"\n") || !strings.HasSuffix(e.log, "output of "+e.name+"\n") || strings.Count(e.log, "output of") != 1 {
			t.Errorf("block for %s = %q, want its log line and its own output only", e.name, e.log)
		}
		// The output (the tail's source) is only what the command printed.
		if e.out != "output of "+e.name+"\n" {
			t.Errorf("output of %s = %q, want the command's alone", e.name, e.out)
		}
	}
	for _, want := range []string{"• step first\n", "• step a\n", "• step b\n", "• step last\n"} {
		if !strings.Contains(progress.String(), want) {
			t.Errorf("progress lacks %q:\n%s", want, progress.String())
		}
	}
	if got := runner.ran(); got[0] != "first" || got[3] != "last" {
		t.Errorf("commands = %v, want first before the group and last after it", got)
	}
}

// The first step to fail cancels the rest of its group and is the run's
// failure; the cancelled sibling is recorded as failed but never reported,
// and nothing after the group runs.
func TestGroupFailureCancelsSiblings(t *testing.T) {
	exit3 := exec.Command("sh", "-c", "exit 3").Run()
	bStarted := make(chan struct{})
	runner := newGroupRunner(map[string]func(context.Context) error{
		"a": func(ctx context.Context) error {
			<-bStarted
			return exit3
		},
		"b": func(ctx context.Context) error {
			close(bStarted)
			<-ctx.Done()
			return errors.New("signal: killed")
		},
	})
	p, ends := trackedPipeline(runner, nil)
	res, err := p.Run(context.Background(), groupCfg(t))

	var se *StageError
	if !errors.As(err, &se) || se.Kind != KindStep || se.Stage != "a" || se.ExitCode != 3 {
		t.Fatalf("error = %#v, want step a's exit 3", err)
	}
	if want := `step "a" failed: exit status 3`; err.Error() != want {
		t.Errorf("error = %q, want %q", err, want)
	}
	var stages []string
	for _, s := range res.Stages {
		stages = append(stages, fmt.Sprintf("%s:%s:%d", s.Name, s.Status, s.ExitCode))
	}
	if want := "first:ok:-1 a:failed:3 b:failed:-1"; strings.Join(stages, " ") != want {
		t.Errorf("stages = %v, want %s (and no last)", stages, want)
	}
	for _, c := range runner.ran() {
		if c == "last" {
			t.Error("a step after the failed group ran")
		}
	}
	// The failure is the first block to end failed, so it gets the tail.
	if len(*ends) != 2 || (*ends)[0].name != "a" || (*ends)[1].name != "b" {
		t.Fatalf("OnEnd calls = %+v, want a then b", *ends)
	}
	if !strings.Contains((*ends)[1].log, `step "a" failed first`) || strings.Contains((*ends)[1].out, "failed first") {
		t.Errorf("the cancelled sibling's block should say why it stopped (as a log line, not output): %+v", (*ends)[1])
	}
}

// A step's timeout is its own, and a timeout fails the group like any
// other failure.
func TestGroupStepTimeout(t *testing.T) {
	cfg := loaded(t, &config.Config{
		Name: "demo",
		Steps: []config.Step{
			{Name: "hang", Run: "hang", Group: "g", Timeout: &config.Duration{Duration: 20 * time.Millisecond}},
			{Name: "slow", Run: "slow", Group: "g"},
		},
	})
	wait := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	p, _ := trackedPipeline(newGroupRunner(map[string]func(context.Context) error{"hang": wait, "slow": wait}), nil)
	res, err := p.Run(context.Background(), cfg)
	var se *StageError
	if !errors.As(err, &se) || se.Stage != "hang" || !se.TimedOut {
		t.Fatalf("error = %#v, want hang timed out", err)
	}
	for _, s := range res.Stages {
		if s.TimedOut != (s.Name == "hang") || s.Status != StageFailed {
			t.Errorf("stage %+v: only hang should have timed out, and both failed", s)
		}
	}
}

// A run cancelled before a group starts runs none of it and records no
// stage for it.
func TestGroupCancelledBeforeStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	runner := newGroupRunner(nil)
	p, _ := trackedPipeline(runner, nil)
	cfg := loaded(t, &config.Config{Name: "demo", Steps: []config.Step{{Name: "a", Run: "a", Group: "g"}, {Name: "b", Run: "b", Group: "g"}}})
	res, err := p.Run(ctx, cfg)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if len(res.Stages) != 0 || len(runner.ran()) != 0 {
		t.Errorf("stages %+v, commands %v: want none", res.Stages, runner.ran())
	}
}

// A runner that can't redirect output still runs the group (its output then
// goes where it always does).
func TestGroupWithPlainRunner(t *testing.T) {
	runner := &fakeRunner{}
	p, ends := trackedPipeline(runner, nil)
	if _, err := p.Run(context.Background(), groupCfg(t)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(runner.calls) != 4 || len(*ends) != 2 {
		t.Errorf("calls %v, ends %+v", runner.calls, *ends)
	}
}

func TestPlanShowsGroups(t *testing.T) {
	cfg := loaded(t, &config.Config{Name: "demo", Steps: []config.Step{
		{Name: "first", Run: "first"},
		{Name: "a", Run: "a", Group: "checks"},
		{Name: "b", Run: "b", Group: "checks"},
		{Name: "solo", Run: "solo", Group: "one"},
	}})
	plan := testPipeline("/proj", &fakeRunner{}, false).Plan(cfg)
	data, err := json.Marshal(plan.Steps)
	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"name":"first","run":"first"},{"name":"a","run":"a","group":"checks"},{"name":"b","run":"b","group":"checks"},{"name":"solo","run":"solo","group":"one"}]`; string(data) != want {
		t.Errorf("steps JSON = %s, want %s", data, want)
	}
	want := []string{
		"step 1:  first: first",
		"step 2:  a: a  [parallel group checks: runs alongside the other 1]",
		"step 3:  b: b  [parallel group checks: runs alongside the other 1]",
		"step 4:  solo: solo  [group one: the only step in it, so it runs alone]",
	}
	if got := DescribeSteps(plan.Steps); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("DescribeSteps =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
