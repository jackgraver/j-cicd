package pipeline

import (
	"context"
	"slices"
	"strings"
	"testing"

	"j-cicd/internal/config"
)

// reuseOf reuses the steps in from (by name, the run id their pass is
// from) and keys every step by its name.
func reuseOf(from map[string]string) func(*config.Step) StepReuse {
	return func(s *config.Step) StepReuse {
		r := StepReuse{Key: "key-" + s.Name}
		if id := from[s.Name]; id != "" {
			r.From, r.Note = id, "passed in merge "+id
		}
		return r
	}
}

// A reused step doesn't run, passes, and says where its pass came from;
// in a group, only its siblings run. Every stage carries its key.
func TestReusedStepsDontRun(t *testing.T) {
	runner := newGroupRunner(nil)
	var progress strings.Builder
	p, ends := trackedPipeline(runner, &progress)
	p.opts.Reuse = reuseOf(map[string]string{"first": "run-1", "a": "run-2"})
	res, err := p.Run(context.Background(), groupCfg(t))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := runner.ran(); !slices.Equal(got, []string{"b", "last"}) {
		t.Errorf("commands = %v, want only b and last", got)
	}
	var stages []string
	for _, s := range res.Stages {
		stages = append(stages, s.Name+":"+s.Status+":"+s.ReusedFrom+":"+s.ReuseKey)
	}
	want := "first:ok:run-1:key-first a:ok:run-2:key-a b:ok::key-b last:ok::key-last"
	if strings.Join(stages, " ") != want {
		t.Errorf("stages = %v, want %s", stages, want)
	}
	for _, line := range []string{"• step first: reused, passed in merge run-1\n", "• step a: reused, passed in merge run-2\n", "• step b\n"} {
		if !strings.Contains(progress.String(), line) {
			t.Errorf("progress lacks %q:\n%s", line, progress.String())
		}
	}
	if len(*ends) != 2 || !strings.Contains((*ends)[0].log, "[a] not run: passed in merge run-2") {
		t.Errorf("group blocks = %+v, want a's saying it wasn't run", *ends)
	}
}

// A group whose steps are all reused runs none of them.
func TestWholeGroupReused(t *testing.T) {
	runner := newGroupRunner(nil)
	p, _ := trackedPipeline(runner, nil)
	p.opts.Reuse = reuseOf(map[string]string{"a": "r", "b": "r"})
	if _, err := p.Run(context.Background(), groupCfg(t)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := runner.ran(); !slices.Equal(got, []string{"first", "last"}) {
		t.Errorf("commands = %v, want first and last", got)
	}
}

func TestPlanShowsReuse(t *testing.T) {
	cfg := groupCfg(t)
	cfg.Steps[1].Reuse = &config.Duration{Duration: 6 * 3600e9}
	cfg.Steps[2].Reuse = &config.Duration{Duration: 90 * 60e9}
	steps := PlanSteps(cfg, reuseOf(map[string]string{"a": "run-2"}))
	if steps[1].Reuse != "6h" || steps[1].ReusedFrom != "run-2" || steps[2].Reuse != "1h30m" || steps[2].ReusedFrom != "" {
		t.Errorf("plan steps = %+v", steps)
	}
	lines := DescribeSteps(steps)
	if !strings.Contains(lines[1], "[reused: passed in merge run-2]") || !strings.Contains(lines[2], "[reuse within 1h30m: no pass to reuse, so it runs]") {
		t.Errorf("plan lines = %q", lines)
	}
	if lines := DescribeSteps(PlanSteps(cfg, nil)); !strings.HasSuffix(lines[1], "[reuse within 6h]") {
		t.Errorf("unchecked plan line = %q", lines[1])
	}
}
