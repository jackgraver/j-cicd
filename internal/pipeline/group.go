package pipeline

import (
	"context"
	"fmt"
	"log"
	"sync"

	"j-cicd/internal/config"
	"j-cicd/internal/execx"
)

// runGroup runs a step group's steps at the same time, each as a stage of
// its own (StageTracker.Start) whose commands write to that stage, so each
// step's output reaches the run log as one block when it ends rather than
// interleaved with its siblings'.
//
// The first step to fail cancels the others and is the group's error; the
// pipeline stops there, as it does after any failed step. It is ended
// before any sibling it cancelled, so it is also the first failed stage
// the tracker's OnEnd sees. A sibling cancelled before it began is not
// started at all, so it isn't recorded as a stage. A step with a pass to
// reuse isn't run: its stage passes as it starts. Each step that passes is
// handed to passed, if set, as it passes (see runSteps).
func (p *Pipeline) runGroup(ctx context.Context, cfg *config.Config, group []config.Step, passed func(name string)) error {
	// The stage before the group passed; nothing in the group belongs to it.
	p.closeStage(nil)

	gctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// mu orders starting a step against the first failure cancelling the
	// rest, and keeps the steps' progress lines and Ends one at a time.
	var mu sync.Mutex
	var first error // the first step's failure
	firstName := ""
	var wg sync.WaitGroup
	// The steps start here, in config order (so that is their order in the
	// run's stages and progress lines), each launched as soon as it has.
	for i := range group {
		step := &group[i]
		r := p.reuse(step)
		mu.Lock()
		if gctx.Err() != nil {
			mu.Unlock()
			break
		}
		st := p.opts.Stages.Start(KindStep, step.Name)
		st.mark(r)
		if r.From != "" {
			p.say("step %s: reused, %s", step.Name, r.Note)
			fmt.Fprintf(st.Log(), "[%s] not run: %s, on the same source tree\n", step.Name, r.Note)
			st.End(nil)
			if passed != nil {
				passed(step.Name)
			}
			mu.Unlock()
			continue
		}
		p.say("step %s", step.Name)
		mu.Unlock()

		wg.Add(1)
		go func() {
			defer wg.Done()
			logger := log.New(st.Log(), p.opts.Logger.Prefix(), p.opts.Logger.Flags())
			err := p.runStep(gctx, cfg, step, execx.WithOutput(p.opts.Runner, st), logger)

			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				st.End(nil)
				if passed != nil {
					passed(step.Name)
				}
			case first == nil:
				first, firstName = err, step.Name
				st.End(err)
				cancel()
			default:
				if ctx.Err() == nil {
					fmt.Fprintf(st.Log(), "[%s] step %q failed first, so the rest of its group was stopped\n", step.Name, firstName)
				}
				st.End(err)
			}
		}()
	}
	wg.Wait()
	if first == nil {
		// Cancelled before any step could start: none ran, so none failed.
		return ctx.Err()
	}
	return first
}
