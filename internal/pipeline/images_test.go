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
	"testing"
	"time"

	"j-cicd/internal/config"
)

// The groupRunner keys a command by its last argument: a step by its run:,
// a docker build by its context directory and a docker push by its ref.
const (
	buildBE = "/proj/be"
	buildFE = "/proj/fe"
	pushBE  = "r/be:latest"
	pushFE  = "r/fe:latest"
)

// twoImages is a config with a step and two images, be and fe, each built
// from a context of its own and tagged latest only.
func twoImages(t *testing.T, steps ...config.Step) *config.Config {
	if steps == nil {
		steps = []config.Step{{Name: "test", Run: "test"}}
	}
	return loaded(t, &config.Config{
		Name:  "demo",
		Steps: steps,
		Images: []config.Image{
			{Name: "be", Repository: "r/be", Context: "be", Tags: []string{"latest"}},
			{Name: "fe", Repository: "r/fe", Context: "fe", Tags: []string{"latest"}},
		},
	})
}

// imagePipeline is a pipeline whose tracker records the blocks OnEnd gets.
func imagePipeline(runner *groupRunner, push bool) (*Pipeline, *[]blockEnd) {
	var ends []blockEnd
	tr := &StageTracker{OnEnd: func(e StageEnd) {
		ends = append(ends, blockEnd{e.Kind + " " + e.Name, string(e.Log), string(e.Output), e.Err, e.First})
	}}
	p := New("/proj", Options{Push: push, Runner: runner, Logger: log.New(io.Discard, "", 0), Stages: tr})
	return p, &ends
}

// wait blocks until ch is closed, or fails the command after a while so a
// broken test ends rather than hanging.
func wait(ctx context.Context, ch <-chan struct{}, what string) error {
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Second):
		return errors.New(what + " never happened")
	}
}

func stageList(res Result) string {
	var out []string
	for _, s := range res.Stages {
		out = append(out, s.Kind+" "+s.Name+":"+s.Status)
	}
	return strings.Join(out, ", ")
}

// Two images are built at the same time: the first build doesn't finish
// until the second has started.
func TestImagesBuildConcurrently(t *testing.T) {
	feStarted := make(chan struct{})
	runner := newGroupRunner(map[string]func(context.Context) error{
		buildBE: func(ctx context.Context) error { return wait(ctx, feStarted, "the second build") },
		buildFE: func(ctx context.Context) error { close(feStarted); return nil },
	})
	p, ends := imagePipeline(runner, true)
	res, err := p.Run(context.Background(), twoImages(t))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(res.Images) != 2 {
		t.Errorf("images = %+v, want both pushed", res.Images)
	}
	// Each image stage's block is its own output alone.
	for _, e := range *ends {
		if strings.Count(e.out, "output of") != 1 {
			t.Errorf("block %s output = %q, want its own command's only", e.name, e.out)
		}
	}
}

// Result.Images is in images: order even when the second image is pushed
// first.
func TestImagesKeepConfigOrder(t *testing.T) {
	fePushed := make(chan struct{})
	runner := newGroupRunner(map[string]func(context.Context) error{
		buildBE: func(ctx context.Context) error { return wait(ctx, fePushed, "the second push") },
		pushFE:  func(ctx context.Context) error { close(fePushed); return nil },
	})
	p, _ := imagePipeline(runner, true)
	res, err := p.Run(context.Background(), twoImages(t))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(res.Images) != 2 || res.Images[0].Name != "be" || res.Images[1].Name != "fe" {
		t.Errorf("images = %+v, want be then fe", res.Images)
	}
	for _, img := range res.Images {
		if img.Digest != "sha256:"+strings.Repeat("cd", 32) {
			t.Errorf("image %s digest = %q, want the one read back after its push", img.Name, img.Digest)
		}
	}
}

// A failing build cancels the other image's build and nothing is pushed;
// the failure is the build that failed, not the one it stopped.
func TestImageBuildFailureCancelsTheOthers(t *testing.T) {
	feStarted := make(chan struct{})
	runner := newGroupRunner(map[string]func(context.Context) error{
		buildBE: func(ctx context.Context) error {
			if err := wait(ctx, feStarted, "the second build"); err != nil {
				return err
			}
			return errors.New("exit status 1")
		},
		buildFE: func(ctx context.Context) error {
			close(feStarted)
			<-ctx.Done()
			return errors.New("signal: killed")
		},
	})
	p, ends := imagePipeline(runner, true)
	res, err := p.Run(context.Background(), twoImages(t))
	var se *StageError
	if !errors.As(err, &se) || se.Kind != KindBuild || se.Stage != "be" {
		t.Fatalf("error = %#v, want build be", err)
	}
	for _, c := range runner.ran() {
		if strings.HasPrefix(c, "r/") {
			t.Errorf("pushed %s after a build failed", c)
		}
	}
	if len(res.Images) != 0 {
		t.Errorf("images = %+v, want none", res.Images)
	}
	if want := "docker-check docker-check:ok, step test:ok, build be:failed, build fe:failed"; stageList(res) != want {
		t.Errorf("stages = %s, want %s", stageList(res), want)
	}
	if len(*ends) != 2 || (*ends)[0].name != "build be" || !strings.Contains((*ends)[1].log, "stopped: build be failed first") {
		t.Errorf("OnEnd = %+v, want build be first, then fe saying why it stopped", *ends)
	}
}

// A failing push cancels the other push; the images pushed before it are
// still reported.
func TestImagePushFailure(t *testing.T) {
	runner := newGroupRunner(map[string]func(context.Context) error{
		pushFE: func(ctx context.Context) error { return errors.New("denied") },
	})
	p, _ := imagePipeline(runner, true)
	_, err := p.Run(context.Background(), twoImages(t))
	var se *StageError
	if !errors.As(err, &se) || se.Kind != KindPush || se.Stage != "fe" {
		t.Fatalf("error = %#v, want push fe", err)
	}
}

// A build without push builds every image and pushes none; a check builds
// nothing.
func TestImagesWithoutPushAndStepsOnly(t *testing.T) {
	runner := newGroupRunner(nil)
	p, _ := imagePipeline(runner, false)
	res, err := p.Run(context.Background(), twoImages(t))
	if err != nil {
		t.Fatal(err)
	}
	if want := "docker-check docker-check:ok, step test:ok, build be:ok, build fe:ok"; stageList(res) != want {
		t.Errorf("stages = %s, want %s", stageList(res), want)
	}
	if len(res.Images) != 0 {
		t.Errorf("images = %+v, want none", res.Images)
	}

	runner = newGroupRunner(nil)
	check := New("/proj", Options{Push: true, StepsOnly: true, Runner: runner, Logger: log.New(io.Discard, "", 0)})
	if _, err := check.Run(context.Background(), twoImages(t)); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(runner.ran(), " "); got != "test" {
		t.Errorf("a check ran %q, want only the step", got)
	}
}

// Cancelling the run stops an in-flight build, and nothing is pushed.
func TestImagesStopWhenTheRunIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	runner := newGroupRunner(map[string]func(context.Context) error{
		buildBE: func(c context.Context) error { cancel(); <-c.Done(); return c.Err() },
		buildFE: func(c context.Context) error { <-c.Done(); return c.Err() },
	})
	p, _ := imagePipeline(runner, true)
	res, err := p.Run(ctx, twoImages(t))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want cancelled", err)
	}
	for _, c := range runner.ran() {
		if strings.HasPrefix(c, "r/") {
			t.Errorf("pushed %s after cancellation", c)
		}
	}
	if len(res.Images) != 0 {
		t.Errorf("images = %+v", res.Images)
	}
}

// afterCfg has three steps, stamp, test and e2e, and two images: be built
// after stamp, fe after all steps.
func afterCfg(t *testing.T) *config.Config {
	return loaded(t, &config.Config{
		Name: "demo",
		Steps: []config.Step{
			{Name: "stamp", Run: "stamp"},
			{Name: "test", Run: "test"},
			{Name: "e2e", Run: "e2e"},
		},
		Images: []config.Image{
			{Name: "be", Repository: "r/be", Context: "be", Tags: []string{"latest"}, After: "stamp"},
			{Name: "fe", Repository: "r/fe", Context: "fe", Tags: []string{"latest"}},
		},
	})
}

// flag is a bool set once, safe to read from another goroutine.
type flag struct{ ch chan struct{} }

func newFlag() *flag { return &flag{make(chan struct{})} }
func (f *flag) set() { close(f.ch) }
func (f *flag) isSet() bool {
	select {
	case <-f.ch:
		return true
	default:
		return false
	}
}

// An after: image is built once its step has passed, while the later steps
// run (test can't finish until be's build has started); an image without
// after: is built only once every step has passed; and neither is pushed
// before the last step has finished, though be's build finished long
// before.
func TestAfterBuildsDuringTheSteps(t *testing.T) {
	stampDone, e2eDone := newFlag(), newFlag()
	beStarted, beBuilt := newFlag(), newFlag()
	var p *Pipeline
	fail := func(format string, args ...any) error { return fmt.Errorf(format, args...) }
	runner := newGroupRunner(map[string]func(context.Context) error{
		"stamp": func(ctx context.Context) error { stampDone.set(); return nil },
		buildBE: func(ctx context.Context) error {
			if !stampDone.isSet() {
				return fail("be built before stamp passed")
			}
			beStarted.set()
			beBuilt.set()
			return nil
		},
		"test": func(ctx context.Context) error { return wait(ctx, beStarted.ch, "be's build") },
		"e2e": func(ctx context.Context) error {
			// Wait until be's build stage has ended: its push would start now
			// if it didn't wait for the steps.
			if err := wait(ctx, beBuilt.ch, "be's build"); err != nil {
				return err
			}
			if err := waitFor(ctx, func() bool { return stageStatus(p, KindBuild, "be") == StageOK }); err != nil {
				return err
			}
			e2eDone.set()
			return nil
		},
		buildFE: func(ctx context.Context) error {
			if !e2eDone.isSet() {
				return fail("fe built before the steps passed")
			}
			return nil
		},
		pushBE: func(ctx context.Context) error {
			if !e2eDone.isSet() {
				return fail("be pushed before the steps passed")
			}
			return nil
		},
	})
	p, _ = imagePipeline(runner, true)
	res, err := p.Run(context.Background(), afterCfg(t))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(res.Images) != 2 || res.Images[0].Name != "be" {
		t.Errorf("images = %+v", res.Images)
	}
	// The stage timings show the overlap: be's build started before the
	// last step ended.
	var beBuild, e2e StageResult
	for _, s := range res.Stages {
		switch s.Kind + " " + s.Name {
		case "build be":
			beBuild = s
		case "step e2e":
			e2e = s
		}
	}
	if !beBuild.Started.Before(e2e.Started.Add(e2e.Duration)) {
		t.Errorf("be's build started %v, after e2e ended", beBuild.Started)
	}
}

// waitFor polls cond until it holds; it bounds a wait on another
// goroutine's progress that no channel signals.
func waitFor(ctx context.Context, cond func() bool) error {
	for range 5000 {
		if cond() {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		time.Sleep(time.Millisecond)
	}
	return errors.New("condition never held")
}

func stageStatus(p *Pipeline, kind, name string) string {
	for _, s := range p.opts.Stages.Stages() {
		if s.Kind == kind && s.Name == name {
			return s.Status
		}
	}
	return ""
}

// An after: naming a step of a group starts the build when that step has
// passed, not the whole group.
func TestAfterAGroupedStep(t *testing.T) {
	beStarted := newFlag()
	runner := newGroupRunner(map[string]func(context.Context) error{
		buildBE: func(ctx context.Context) error { beStarted.set(); return nil },
		"slow":  func(ctx context.Context) error { return wait(ctx, beStarted.ch, "be's build") },
	})
	cfg := loaded(t, &config.Config{
		Name: "demo",
		Steps: []config.Step{
			{Name: "vet", Run: "vet", Group: "g"},
			{Name: "slow", Run: "slow", Group: "g"},
		},
		Images: []config.Image{{Name: "be", Repository: "r/be", Context: "be", Tags: []string{"latest"}, After: "vet"}},
	})
	p, _ := imagePipeline(runner, true)
	if _, err := p.Run(context.Background(), cfg); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// A step that fails while an after: build is running cancels the build,
// nothing is pushed, and the run's failure is the step, not the build it
// stopped.
func TestFailingStepCancelsBuilds(t *testing.T) {
	beStarted := newFlag()
	exit3 := exec.Command("sh", "-c", "exit 3").Run()
	runner := newGroupRunner(map[string]func(context.Context) error{
		buildBE: func(ctx context.Context) error { beStarted.set(); <-ctx.Done(); return errors.New("signal: killed") },
		"test": func(ctx context.Context) error {
			if err := wait(ctx, beStarted.ch, "be's build"); err != nil {
				return err
			}
			return exit3
		},
	})
	p, ends := imagePipeline(runner, true)
	res, err := p.Run(context.Background(), afterCfg(t))
	var se *StageError
	if !errors.As(err, &se) || se.Kind != KindStep || se.Stage != "test" || se.ExitCode != 3 {
		t.Fatalf("error = %#v, want step test's exit 3", err)
	}
	if want := "docker-check docker-check:ok, step stamp:ok, build be:failed, step test:failed"; stageList(res) != want {
		t.Errorf("stages = %s, want %s (no e2e, no fe, no push)", stageList(res), want)
	}
	for _, c := range runner.ran() {
		if strings.HasPrefix(c, "r/") || c == "e2e" || c == buildFE {
			t.Errorf("ran %s after test failed", c)
		}
	}
	if len(*ends) != 1 || (*ends)[0].name != "build be" || (*ends)[0].first || !strings.Contains((*ends)[0].log, "stopped: step test failed first") {
		t.Errorf("OnEnd = %+v, want be's build, not the first failure, saying why it stopped", *ends)
	}
}

// A build that fails while a step is running cancels the step and is the
// run's failure; its block reaches OnEnd only once the step has ended, so
// it never lands in the middle of the step's output.
func TestFailingBuildCancelsSteps(t *testing.T) {
	testRunning := newFlag()
	runner := newGroupRunner(map[string]func(context.Context) error{
		buildBE: func(ctx context.Context) error {
			if err := wait(ctx, testRunning.ch, "step test"); err != nil {
				return err
			}
			return errors.New("exit status 1")
		},
		"test": func(ctx context.Context) error { testRunning.set(); <-ctx.Done(); return errors.New("signal: killed") },
	})
	var events []string
	tr := &StageTracker{
		OnBegin: func(kind, name string, _ bool) { events = append(events, "begin "+kind+" "+name) },
		OnEnd: func(e StageEnd) {
			events = append(events, fmt.Sprintf("end %s %s first=%v", e.Kind, e.Name, e.First))
		},
	}
	p := New("/proj", Options{Push: true, Runner: runner, Logger: log.New(io.Discard, "", 0), Stages: tr})
	res, err := p.Run(context.Background(), afterCfg(t))
	var se *StageError
	if !errors.As(err, &se) || se.Kind != KindBuild || se.Stage != "be" {
		t.Fatalf("error = %#v, want build be", err)
	}
	if want := "docker-check docker-check:ok, step stamp:ok, build be:failed, step test:failed"; stageList(res) != want {
		t.Errorf("stages = %s, want %s", stageList(res), want)
	}
	// be's block is held until test (still streaming when be failed) ended,
	// and it is the run's first failure.
	want := "begin docker-check docker-check|begin step stamp|begin build be|begin step test|end build be first=true"
	if strings.Join(events, "|") != want {
		t.Errorf("hooks = %v\nwant %s", events, want)
	}
	for _, c := range runner.ran() {
		if strings.HasPrefix(c, "r/") || c == "e2e" {
			t.Errorf("ran %s after be failed", c)
		}
	}
}

func TestPlanShowsWhenImagesBuild(t *testing.T) {
	cfg := afterCfg(t)
	plan := testPipeline("/proj", &fakeRunner{}, true).Plan(cfg)
	data, err := json.Marshal(plan.Images)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"push":true,"after":"stamp"}`) || strings.Count(string(data), `"after"`) != 1 {
		t.Errorf("images JSON = %s, want after on be only", data)
	}
	if got := DescribeImage(plan.Images[0]); got != "build after step stamp, push after all steps" {
		t.Errorf("be: %q", got)
	}
	if got := DescribeImage(plan.Images[1]); got != "build after all steps, then push" {
		t.Errorf("fe: %q", got)
	}
	if got := DescribeImage(PlanImage{After: "stamp"}); got != "build after step stamp" {
		t.Errorf("without push: %q", got)
	}
}
