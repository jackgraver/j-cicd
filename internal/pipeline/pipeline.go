// Package pipeline runs a project's steps in order and packages its
// images, stopping at the first failure.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"j-cicd/internal/config"
	"j-cicd/internal/execx"
	"j-cicd/internal/protocol"
)

// DefaultTimeout bounds a single step or docker command when the project's
// config doesn't say otherwise. It exists so a command that waits on
// something that never arrives can't pin the runner forever; projects with
// genuinely long builds can raise it (or set `timeout: 0` for no limit)
// in their own config.
const DefaultTimeout = 60 * time.Minute

// Options are the parts of a run that come from the invocation rather than
// from the project's config.
type Options struct {
	// Push reports whether built images should be pushed to their
	// registry (false for `build` without --push).
	Push bool
	// Deploy reports whether the config's deploy: stage should run
	// (false for `build`, even with --push). It never runs without Push: the VPS can
	// only pull what was pushed.
	Deploy bool
	// Revision is the per-commit tag this run's images get (from
	// detect.GitRevision, "" if unknown). It is what the deploy stage
	// hands to the VPS.
	Revision string
	// RequestID names this run's deploy or rollback to the agent, so the
	// run record and the agent's record of the operation can be matched
	// (the run id). Empty means one is made up.
	RequestID string
	// StepsOnly runs just the config's steps: no docker check, images,
	// artifacts or deploy. It is what `j-cicd check` uses to ask "would the
	// steps pass?" without publishing or deploying anything.
	StepsOnly bool
	// Runner executes the individual commands. Nil means execx.ExecRunner —
	// tests substitute a fake here.
	Runner execx.CommandRunner
	// Logger receives progress output. Nil means the standard logger.
	Logger *log.Logger
	// HTTPClient makes the post-deploy verify requests. Nil means a client
	// with a short per-request timeout.
	HTTPClient *http.Client
	// VerifyInterval is the pause between verify attempts. Zero means
	// DefaultVerifyInterval.
	VerifyInterval time.Duration
	// Progress, if set, receives one short line per stage ("building
	// image backend") — what a caller that hides the commands' own output
	// still shows. Nil means none.
	Progress io.Writer
	// Stages records the run's stages as they begin and end (see
	// StageTracker; its OnBegin is called for every stage, whether or not
	// it prints a progress line). A caller passes its own to watch stages
	// as they happen or to share one list with stages it runs itself. Nil
	// means a fresh one.
	Stages *StageTracker
	// Detail, if set, receives the lines that explain a stage's outcome but
	// that no command printed (the verify checks' attempts), so a caller can
	// show them with the stage's own output. Nil means none.
	Detail io.Writer
	// Reuse, if set, is asked about each step before it runs: a step with
	// an earlier pass to reuse doesn't run. Nil means every step runs.
	Reuse func(step *config.Step) StepReuse
}

// StepReuse is what a run knows about reusing one step's result.
type StepReuse struct {
	// Key identifies the step on this source tree; "" if it can't be
	// reused (no reuse: in the config, or no clean tree to key it on). A
	// pass is recorded with it.
	Key string
	// From is the run whose pass of the step is reused, "" to run it.
	From string
	// Note says where the pass came from, for the log and the plan
	// ("passed in merge 20261203-053930-d6383d (started 12m ago)").
	Note string
}

// Pipeline runs one project's pipeline.
type Pipeline struct {
	projectDir string
	// opts are the Options New was given, with its defaults filled in.
	opts Options
	// res is what the current Run has produced so far; Run returns it.
	res Result
	// agentWait, if longer than deploy.timeout, is how long a call to the
	// agent may take, and agentGrace how long a cancelled one waits for
	// the agent to roll back: both from the handshake's budgets.
	agentWait, agentGrace time.Duration
	// inspectDocker diagnoses an unreachable Docker daemon. Tests replace
	// it; the real one probes the local socket.
	inspectDocker func() dockerDiagnosis
	// warnings are what warnf said, for CheckAgent.
	warnings []string
	// sayMu serialises progress lines.
	sayMu sync.Mutex
}

// Result is what a Run produced, as far as it got: a failed run still
// reports the images it pushed and the stages it began.
type Result struct {
	// Images are the images pushed, in images: order (whatever order their
	// pushes finished in).
	Images []ImageResult
	// Artifacts are the artifacts: files the steps built, in config order.
	Artifacts []ArtifactResult
	// Deployed reports whether the deploy stage completed.
	Deployed bool
	// Agent is the agent's answer to the run's deploy or rollback, nil if
	// there was none (or no answer arrived).
	Agent *protocol.Result
	// Verified are the post-deploy checks that passed, in order.
	Verified []VerifyResult
	// Stages are the stages begun, in order, with their outcomes. With a
	// shared Options.Stages that is every stage on the tracker, including
	// ones the caller ran itself.
	Stages []StageResult
}

// New returns a Pipeline that runs commands against projectDir.
func New(projectDir string, opts Options) *Pipeline {
	p := &Pipeline{projectDir: projectDir, opts: opts, inspectDocker: inspectDockerHost}
	if p.opts.Stages == nil {
		p.opts.Stages = &StageTracker{}
	}
	if p.opts.Runner == nil {
		p.opts.Runner = execx.ExecRunner{}
	}
	if p.opts.Logger == nil {
		p.opts.Logger = log.Default()
	}
	if p.opts.HTTPClient == nil {
		p.opts.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	if p.opts.VerifyInterval <= 0 {
		p.opts.VerifyInterval = DefaultVerifyInterval
	}
	return p
}

// Run executes cfg's steps in order, then builds (and optionally pushes)
// each configured image, then (optionally) has the deploy host roll out
// what was pushed. It stops at the first failure, and returns ctx.Err()
// if the run is cancelled.
func (p *Pipeline) Run(ctx context.Context, cfg *config.Config) (Result, error) {
	p.res = Result{}
	err := p.run(ctx, cfg)
	p.closeStage(err)
	p.res.Stages = p.opts.Stages.Stages()
	return p.res, err
}

func (p *Pipeline) run(ctx context.Context, cfg *config.Config) error {
	p.opts.Logger.Printf("running pipeline for %q", cfg.Name)

	deploying := cfg.Deploy != nil && p.opts.Push && p.opts.Deploy && !p.opts.StepsOnly
	var deployRefs []string
	if deploying {
		// Checked up front: finding out after a long build and a push
		// that the result can't be deployed is the expensive way round.
		p.stage(KindPreflight, KindPreflight)
		refs, err := p.deployRefs(cfg)
		if err != nil {
			return stageErr(KindPreflight, KindPreflight, err, "cannot deploy this build: %v", err)
		}
		deployRefs = refs
		if !cfg.Deploy.IsCommand() {
			if err := p.handshake(ctx, cfg); err != nil {
				return stageErr(KindPreflight, KindPreflight, err, "cannot deploy this build: %v", err)
			}
		}
	}

	if len(cfg.Images) > 0 && !p.opts.StepsOnly {
		// Before the steps, not at the first docker build: a daemon that
		// isn't reachable should fail the run in a second, with the
		// reason as the run's error, not after a full build and test.
		p.stage(KindDocker, KindDocker)
		if err := p.checkDocker(ctx); err != nil {
			return stageErr(KindDocker, KindDocker, err, "%v", err)
		}
	}

	if p.opts.StepsOnly || len(cfg.Images) == 0 {
		if err := p.runSteps(ctx, cfg, nil); err != nil {
			return err
		}
	} else if err := p.stepsAndImages(ctx, cfg); err != nil {
		return err
	}

	if p.opts.StepsOnly {
		p.opts.Logger.Printf("steps of %q completed successfully (check only: no images, artifacts or deploy)", cfg.Name)
		return nil
	}

	if len(cfg.Artifacts) > 0 {
		p.stage(KindArtifacts, KindArtifacts)
	}
	if err := p.collectArtifacts(cfg); err != nil {
		return stageErr(KindArtifacts, KindArtifacts, err, "%v", err)
	}

	switch {
	case cfg.Deploy == nil:
	case !p.opts.Push || !p.opts.Deploy:
		p.opts.Logger.Printf("skipping deploy (build: use deploy to deploy)")
	case cfg.Deploy.IsCommand():
		p.stage(KindDeploy, config.CommandTarget)
		p.say("deploying with %s", cfg.Deploy.Run)
		if err := p.runCommandDeploy(ctx, cfg); err != nil {
			return stageErr(KindDeploy, config.CommandTarget, err, "deploy command failed: %v (it isn't rolled back automatically)", err)
		}
		p.res.Deployed = true
		if err := p.verify(ctx, cfg); err != nil {
			return stageErr(KindVerify, p.currentStage(), err, "deployed, but %v (revert it with: j-cicd rollback %s)", err, cfg.Name)
		}
	default:
		target := cfg.Deploy.Target()
		p.stage(KindDeploy, target)
		p.say("deploying to %s", target)
		if err := p.runDeploy(ctx, cfg, deployRefs); err != nil {
			// The new release passed and runs, though the agent couldn't
			// record it: it is deployed, and what a rollback would undo.
			var ae *AgentError
			if errors.As(err, &ae) && ae.Result != nil && ae.Result.Outcome == protocol.OutcomeUncommitted {
				p.res.Deployed = true
			}
			return stageErr(KindDeploy, target, err, "deploy to %s failed: %v", target, err)
		}
		p.res.Deployed = true
		if err := p.verify(ctx, cfg); err != nil {
			// verify opens a stage for each check before it can fail, so the
			// current stage is the check that failed.
			return stageErr(KindVerify, p.currentStage(), err, "deployed to %s, but %v (the new release is running; revert it with: j-cicd rollback %s)", target, err, cfg.Name)
		}
	}

	p.opts.Logger.Printf("pipeline for %q completed successfully", cfg.Name)
	return nil
}

// say writes one progress line, if anyone is listening. Image stages run
// alongside the steps and each other, so it is safe for concurrent use.
func (p *Pipeline) say(format string, args ...any) {
	p.sayMu.Lock()
	defer p.sayMu.Unlock()
	if p.opts.Progress != nil {
		fmt.Fprintf(p.opts.Progress, "• "+format+"\n", args...)
	}
}

// ImageResult is an image Run pushed.
type ImageResult struct {
	Name, Repository string
	Tags             []string
	// Digest is the registry's content hash (sha256:...), "" if it
	// couldn't be read back.
	Digest string
}

// runSteps runs cfg's steps in order, a group's steps at the same time,
// and stops at the first failure. If passed is set, it is called with the
// name of each step that passes, as it passes (an image built after: it
// starts then), and the step's stage is closed first. A failed step's
// stage is ended as it fails, so it is the run's first failed stage even
// when an image build it stops ends before runSteps returns.
func (p *Pipeline) runSteps(ctx context.Context, cfg *config.Config, passed func(name string)) error {
	for _, group := range cfg.StepGroups() {
		// Stopped (an image build failed, or the run was cancelled): begin
		// no step that would only be killed.
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(group) > 1 {
			if err := p.runGroup(ctx, cfg, group, passed); err != nil {
				return err
			}
			continue
		}
		step := &group[0]
		r := p.reuse(step)
		p.opts.Stages.begin(newStepStage(step, r))
		if r.From != "" {
			p.say("step %s: reused, %s", step.Name, r.Note)
			p.opts.Logger.Printf("[%s] not run: %s, on the same source tree", step.Name, r.Note)
			p.closeStage(nil)
			if passed != nil {
				passed(step.Name)
			}
			continue
		}
		p.say("step %s", step.Name)
		if err := p.runStep(ctx, cfg, step, p.opts.Runner, p.opts.Logger); err != nil {
			p.closeStage(err)
			return err
		}
		if passed != nil {
			p.closeStage(nil)
			passed(step.Name)
		}
	}
	return nil
}

func (p *Pipeline) reuse(step *config.Step) StepReuse {
	if p.opts.Reuse == nil {
		return StepReuse{}
	}
	return p.opts.Reuse(step)
}

// StepShellEnv names the program that runs steps instead of sh. It is called
// as sh would be, with -c and the command. A sandbox sets it, so that merging
// or deploying doesn't run a repo's scripts with more access than the caller.
const StepShellEnv = "J_CICD_STEP_SHELL"

func stepShell() string {
	if s := os.Getenv(StepShellEnv); s != "" {
		return s
	}
	return "sh"
}

// runStep runs one step's command through runner, logging it to logger.
func (p *Pipeline) runStep(ctx context.Context, cfg *config.Config, step *config.Step, runner execx.CommandRunner, logger *log.Logger) error {
	dir := p.projectDir
	if step.Dir != "" {
		dir = filepath.Join(p.projectDir, step.Dir)
	}
	logger.Printf("[%s] %s", step.Name, step.Run)
	timeout := cfg.StepTimeout(step, DefaultTimeout)
	if err := execOn(ctx, runner, timeout, dir, stepShell(), "-c", step.Run); err != nil {
		return stageErr(KindStep, step.Name, err, "step %q failed: %v", step.Name, err)
	}
	return nil
}

// exec runs one command under its own deadline, turning an expired
// deadline into a message that says so rather than the runner's bare
// "signal: killed".
func (p *Pipeline) exec(ctx context.Context, timeout time.Duration, dir, name string, args ...string) error {
	return execOn(ctx, p.opts.Runner, timeout, dir, name, args...)
}

// execOn is exec through a given runner.
func execOn(ctx context.Context, runner execx.CommandRunner, timeout time.Duration, dir, name string, args ...string) error {
	_, err := withDeadline(ctx, timeout, func(ctx context.Context) ([]byte, error) {
		return nil, runner.Run(ctx, dir, name, args...)
	})
	return err
}

func withDeadline(ctx context.Context, timeout time.Duration, fn func(context.Context) ([]byte, error)) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	out, err := fn(ctx)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, &timeoutError{after: timeout}
	}
	return out, err
}
