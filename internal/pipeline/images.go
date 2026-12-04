package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"j-cicd/internal/config"
	"j-cicd/internal/execx"
)

// stepsAndImages runs cfg's steps and builds and pushes its images.
//
// Every image is built alongside the others. An image with after: is built
// as soon as that step has passed, alongside the steps that follow; the
// rest are built once every step has passed. A push waits for its own
// build and for every step: an image the tests then reject must never
// reach the registry. Whichever fails first, a step or an image stage, is
// the run's failure and stops the rest: a failed step cancels the builds
// in flight (and nothing is pushed), a failed build cancels the running
// steps.
func (p *Pipeline) stepsAndImages(ctx context.Context, cfg *config.Config) error {
	images := p.startImages(ctx, cfg)
	stepCtx, stopSteps := context.WithCancel(ctx)
	defer stopSteps()
	images.onFail = stopSteps

	if err := p.runSteps(stepCtx, cfg, images.after); err != nil {
		images.stop(err)
		imgErr := images.wait()
		p.res.Images = images.pushed()
		if images.failedFirst() {
			// A build failed, and the steps were stopped because of it.
			return imgErr
		}
		return err
	}
	// Every step passed. Waiting for the images isn't part of the last one.
	p.closeStage(nil)
	images.stepsPassed()
	var rest []int
	for i := range cfg.Images {
		if cfg.Images[i].After == "" {
			rest = append(rest, i)
		}
	}
	images.start(rest...)
	err := images.wait()
	p.res.Images = images.pushed()
	return err
}

// imageRun builds and pushes a run's images, each in a goroutine of its
// own and each build and push as a stage of its own (StageTracker.Start),
// so their output reaches the run log as one block per stage rather than
// interleaved with each other's or the steps'.
//
// An image is built as soon as it is started (start, after); its push
// waits until its own build has finished and every step has passed
// (stepsPassed). The first image stage to fail cancels the rest, calls
// onFail and is the error wait returns.
type imageRun struct {
	p       *Pipeline
	cfg     *config.Config
	timeout time.Duration
	// ctx is cancelled when an image stage fails or when stop is called
	// (a step failed): in-flight builds and pushes stop and none starts.
	ctx    context.Context
	cancel context.CancelFunc
	// parent is the run's own context.
	parent context.Context
	// onFail, if set, is called when an image stage fails first.
	onFail func()
	// steps is closed once every step has passed: what pushes wait for.
	steps     chan struct{}
	stepsOnce sync.Once
	wg        sync.WaitGroup

	// mu orders starting a stage against the first failure cancelling the
	// rest, and guards what follows.
	mu sync.Mutex
	// first is the first image stage's failure; isFirst is whether it was
	// the first of the run's stages to fail (not a build stopped because
	// a step failed).
	first   error
	isFirst bool
	// why is what stopped the images: the stage that failed first ("build
	// backend", "step test").
	why     string
	started []bool
	results []*ImageResult // by index in cfg.Images
}

// startImages returns an imageRun for cfg's images. None is built until
// start is called for it.
func (p *Pipeline) startImages(ctx context.Context, cfg *config.Config) *imageRun {
	r := &imageRun{
		p: p, cfg: cfg, parent: ctx, timeout: cfg.ImageTimeout(DefaultTimeout),
		steps:   make(chan struct{}),
		started: make([]bool, len(cfg.Images)),
		results: make([]*ImageResult, len(cfg.Images)),
	}
	r.ctx, r.cancel = context.WithCancel(ctx)
	return r
}

// start begins building the images at the given indexes in cfg.Images, in
// that order, unless they have already started or the images have been
// cancelled.
func (r *imageRun) start(indexes ...int) {
	for _, i := range indexes {
		img := &r.cfg.Images[i]
		r.mu.Lock()
		if r.started[i] || r.ctx.Err() != nil {
			r.mu.Unlock()
			continue
		}
		r.started[i] = true
		st := r.p.opts.Stages.Start(KindBuild, img.Label())
		r.p.say("building image %s", img.Label())
		r.mu.Unlock()

		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			r.image(i, img, st)
		}()
	}
}

// after starts the images built after: the named step, which has passed.
func (r *imageRun) after(step string) {
	for i := range r.cfg.Images {
		if r.cfg.Images[i].After == step {
			r.start(i)
		}
	}
}

// stop cancels the images because the steps failed with err.
func (r *imageRun) stop(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.why == "" {
		r.why = "a step"
		var se *StageError
		if errors.As(err, &se) {
			r.why = "step " + se.Stage
		}
	}
	r.cancel()
}

// failedFirst is whether an image stage was the run's first failure.
func (r *imageRun) failedFirst() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.isFirst
}

// stepsPassed lets the pushes go ahead: every step has passed.
func (r *imageRun) stepsPassed() { r.stepsOnce.Do(func() { close(r.steps) }) }

// wait waits for every started image to be built and pushed (or to fail
// or stop), and returns the first failure.
func (r *imageRun) wait() error {
	r.wg.Wait()
	r.cancel()
	return r.first
}

// pushed is the images pushed so far, in images: order.
func (r *imageRun) pushed() []ImageResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []ImageResult
	for _, res := range r.results {
		if res != nil {
			out = append(out, *res)
		}
	}
	return out
}

// image builds image i (whose build stage is st) and, once the steps have
// passed, pushes it.
func (r *imageRun) image(i int, img *config.Image, st *Stage) {
	p := r.p
	runner, logger := r.stageIO(st)
	if err := p.buildImage(r.ctx, runner, logger, r.timeout, img); err != nil {
		r.fail(st, KindBuild, img.Label(), stageErr(KindBuild, img.Label(), err, "docker build (%s) failed: %v", img.Label(), err))
		return
	}
	if !p.opts.Push {
		logger.Printf("skipping push for %s (build without --push)", img.Label())
		st.End(nil)
		return
	}
	st.End(nil)

	select {
	case <-r.steps:
	case <-r.ctx.Done():
		return
	}
	r.mu.Lock()
	if r.ctx.Err() != nil {
		r.mu.Unlock()
		return
	}
	st = p.opts.Stages.Start(KindPush, img.Label())
	p.say("pushing image %s", img.Label())
	r.mu.Unlock()

	runner, logger = r.stageIO(st)
	if err := p.pushImage(r.ctx, runner, logger, r.timeout, img); err != nil {
		r.fail(st, KindPush, img.Label(), stageErr(KindPush, img.Label(), err, "docker push (%s) failed: %v", img.Label(), err))
		return
	}
	res := &ImageResult{Name: img.Label(), Repository: img.Repository, Tags: img.Tags,
		Digest: p.pushedDigest(r.ctx, runner, logger, img)}
	st.End(nil)
	r.mu.Lock()
	r.results[i] = res
	r.mu.Unlock()
}

// stageIO is the runner and logger of a stage: what they write goes to
// that stage's own output.
func (r *imageRun) stageIO(st *Stage) (execx.CommandRunner, *log.Logger) {
	l := r.p.opts.Logger
	return execx.WithOutput(r.p.opts.Runner, st), log.New(st.Log(), l.Prefix(), l.Flags())
}

// fail ends st as failed with err. The first image stage to fail cancels
// the rest, calls onFail and is the error wait returns; one stopped because
// of it, or because a step failed, says so in its own log.
func (r *imageRun) fail(st *Stage, kind, name string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil && r.parent.Err() == nil && r.why != "" {
		fmt.Fprintf(st.Log(), "[%s] stopped: %s failed first\n", name, r.why)
	}
	first := st.End(err)
	if r.first != nil {
		return
	}
	r.first, r.isFirst = err, first
	if r.why == "" {
		r.why = kind + " " + name
	}
	r.cancel()
	if r.onFail != nil {
		r.onFail()
	}
}

// allImages is the index of every image in cfg.Images.
func allImages(cfg *config.Config) []int {
	all := make([]int, len(cfg.Images))
	for i := range all {
		all[i] = i
	}
	return all
}
