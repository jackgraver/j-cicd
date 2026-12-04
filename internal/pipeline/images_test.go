package pipeline

import (
	"context"
	"errors"
	"io"
	"log"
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
		ends = append(ends, blockEnd{e.Kind + " " + e.Name, string(e.Log), string(e.Output), e.Err})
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
