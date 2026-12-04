package pipeline

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"j-cicd/internal/config"
	"j-cicd/internal/execx"
)

// imageRun builds and pushes a run's images, each in a goroutine of its
// own and each build and push as a stage of its own (StageTracker.Start),
// so their output reaches the run log as one block per stage rather than
// interleaved.
//
// Every image is built as soon as it is started (see start), alongside the
// others; its push waits until its own build has finished and every step
// has passed (stepsPassed), so nothing reaches a registry that the tests
// then reject. The first image stage to fail cancels the rest and is the
// error wait returns.
type imageRun struct {
	p       *Pipeline
	cfg     *config.Config
	timeout time.Duration
	// ctx is cancelled when an image stage fails or when cancel is called
	// (a step failed): in-flight builds and pushes stop and none starts.
	ctx    context.Context
	cancel context.CancelFunc
	// parent is the run's own context.
	parent context.Context
	// steps is closed once every step has passed: what pushes wait for.
	steps     chan struct{}
	stepsOnce sync.Once
	wg        sync.WaitGroup

	// mu orders starting a stage against the first failure cancelling the
	// rest, and guards what follows.
	mu sync.Mutex
	// first is the first image stage's failure, and firstName that stage's
	// text ("build backend").
	first     error
	firstName string
	started   []bool
	results   []*ImageResult // by index in cfg.Images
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
// the rest and is the error wait returns; one stopped because of it says
// so in its own log.
func (r *imageRun) fail(st *Stage, kind, name string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.first == nil {
		r.first, r.firstName = err, kind+" "+name
		st.End(err)
		r.cancel()
		return
	}
	if r.parent.Err() == nil {
		fmt.Fprintf(st.Log(), "[%s] stopped: %s failed first\n", name, r.firstName)
	}
	st.End(err)
}

// allImages is the index of every image in cfg.Images.
func allImages(cfg *config.Config) []int {
	all := make([]int, len(cfg.Images))
	for i := range all {
		all[i] = i
	}
	return all
}
