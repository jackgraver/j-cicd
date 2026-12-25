package pipeline

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"time"

	"j-cicd/internal/config"
)

// Stage kinds, as recorded in a run and reported to agents. A stage with
// nothing to name besides its kind (the docker check, the preflight, the
// artifacts check) uses the kind as its name.
const (
	KindPreflight = "preflight"
	KindDocker    = "docker-check"
	KindStep      = "step"
	KindBuild     = "build"
	KindPush      = "push"
	KindArtifacts = "artifacts"
	KindDeploy    = "deploy"
	KindVerify    = "verify"
	KindRollback  = "rollback"
	// KindMerge is a pull request's merge: the trial merge a `j-cicd
	// merge` tests, and the merge on GitHub that follows.
	KindMerge = "merge"
)

// Stage statuses.
const (
	StageRunning = "running"
	StageOK      = "ok"
	StageFailed  = "failed"
)

// StageResult is how one stage of a run went.
type StageResult struct {
	Name, Kind, Status string
	Started            time.Time
	Duration           time.Duration
	// ExitCode is the failing command's exit status, or -1 if the stage
	// didn't fail on one (it passed, timed out, or failed some other way).
	ExitCode int
	TimedOut bool
	// Group is the step's group:, "" for a step without one and for
	// stages that aren't steps.
	Group string
	// ReuseKey identifies a step that may be reused (see StepReuse): a
	// passed stage with one is a pass a later run can reuse.
	ReuseKey string
	// ReusedFrom is the run whose pass of this step was reused, so the
	// step didn't run.
	ReusedFrom string
}

// StageError is a failure attributed to one stage. Its text is the same
// message the run always had; the fields are what a program can read
// without parsing it.
type StageError struct {
	Kind, Stage string
	// ExitCode is the command's exit status, or -1 if it didn't exit
	// (not found, killed, timed out) or this wasn't a command.
	ExitCode int
	TimedOut bool
	msg      string
	err      error
}

func (e *StageError) Error() string { return e.msg }
func (e *StageError) Unwrap() error { return e.err }

// stageErr wraps err as a failure of the given stage with message msg.
func stageErr(kind, stage string, err error, format string, args ...any) *StageError {
	e := &StageError{Kind: kind, Stage: stage, ExitCode: -1, msg: fmt.Sprintf(format, args...), err: err}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() >= 0 {
		e.ExitCode = exit.ExitCode()
	}
	var to *timeoutError
	e.TimedOut = errors.As(err, &to)
	return e
}

// NewStageError attributes err to a stage that runs outside the pipeline
// (a pull request's merge), so it is recorded and reported like any other
// stage failure.
func NewStageError(kind, stage string, err error) *StageError {
	return stageErr(kind, stage, err, "%s", err.Error())
}

// timeoutError is a command that outlived its deadline.
type timeoutError struct{ after time.Duration }

func (e *timeoutError) Error() string { return fmt.Sprintf("timed out after %s", e.after) }

// StageTracker is the one record of a run's stages: which have begun, in
// order, and how each ended. A pipeline begins and ends its stages on it;
// a caller that runs stages of its own around a pipeline (a merge's trial
// and GitHub merge) shares the same tracker, so every stage of a run is in
// one list.
//
// Most stages are sequential (Begin): one runs at a time, and beginning the
// next ends it. Stages that run alongside each other (a step group, image
// builds and pushes) are started with Start and end on their own; they can
// also run alongside a sequential stage (a build during the steps). It is
// safe for concurrent use, and its hooks are never called concurrently.
type StageTracker struct {
	// OnBegin, if set, is called as each stage begins, sequential or
	// concurrent (kind is one of the Kind* constants, name the step or
	// image or target), after a sequential stage's predecessor has been
	// closed, so Stages already includes the new one. It is how a caller
	// marks where a stage's output starts and saves progress. A concurrent
	// stage's output doesn't follow its OnBegin: it arrives with OnEnd.
	OnBegin func(kind, name string, concurrent bool)
	// OnEnd, if set, is called as each concurrent stage ends, with what
	// was written to it (see StageEnd). Stages already shows it ended. A
	// stage that ends while a sequential stage is running is held until
	// that one ends (and before the next stage's OnBegin), because the
	// sequential stage's output is still streaming to wherever the caller
	// writes the block: the block would land in the middle of it.
	OnEnd func(StageEnd)

	mu     sync.Mutex
	stages []StageResult
	// seq is the index of the last sequential stage, if seqSet.
	seq    int
	seqSet bool
	// failed is whether a stage has failed: no later one is the first.
	failed bool
	// held are the concurrent stages' ends waiting for the running
	// sequential stage to end.
	held []StageEnd
	// hooks serialises OnBegin and OnEnd, and keeps them in the order the
	// stages began and ended. It is taken before mu, never after.
	hooks sync.Mutex
}

// Stages returns a copy of the stages begun so far, in the order they
// began.
func (t *StageTracker) Stages() []StageResult {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]StageResult(nil), t.stages...)
}

// Begin starts a new sequential stage, closing the previous sequential one
// as passed (never a concurrent stage). Whatever fails next is attributed
// to it until another begins.
func (t *StageTracker) Begin(kind, name string) { t.begin(newStage(kind, name)) }

func (t *StageTracker) begin(s StageResult) {
	t.hooks.Lock()
	defer t.hooks.Unlock()
	held := t.endSequential(nil)
	t.mu.Lock()
	t.add(s)
	t.seq, t.seqSet = len(t.stages)-1, true
	t.mu.Unlock()
	t.deliver(held)
	if t.OnBegin != nil {
		t.OnBegin(s.Kind, s.Name, false)
	}
}

func newStage(kind, name string) StageResult {
	return StageResult{Name: name, Kind: kind, Status: StageRunning, ExitCode: -1}
}

// newStepStage is step's stage. It has the step's group and reuse from the
// start, so they are in what OnBegin saves.
func newStepStage(step *config.Step, r StepReuse) StageResult {
	s := newStage(KindStep, step.Name)
	s.Group, s.ReuseKey, s.ReusedFrom = step.Group, r.Key, r.From
	return s
}

// add appends s, started now. The caller holds mu.
func (t *StageTracker) add(s StageResult) {
	s.Started = time.Now()
	t.stages = append(t.stages, s)
}

func (t *StageTracker) hook(fn func()) {
	t.hooks.Lock()
	defer t.hooks.Unlock()
	fn()
}

// Current is the name of the sequential stage most recently begun.
func (t *StageTracker) Current() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.seqSet {
		return ""
	}
	return t.stages[t.seq].Name
}

// ClearFailure forgets that a stage failed, for a run that retries after
// it: the next stage to fail is the run's failure (StageEnd.First), not
// the one retried past. The failed stage keeps its status.
func (t *StageTracker) ClearFailure() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.failed = false
}

// End ends the running sequential stage, if there is one: failed if err is
// non-nil (with the exit code and timeout a *StageError carries), else
// passed. Concurrent stages that ended while it ran reach OnEnd now.
func (t *StageTracker) End(err error) {
	t.hooks.Lock()
	defer t.hooks.Unlock()
	t.deliver(t.endSequential(err))
}

// endSequential ends the running sequential stage and returns the ends
// held while it ran. The caller holds hooks.
func (t *StageTracker) endSequential(err error) []StageEnd {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.seqSet && endStage(&t.stages[t.seq], err) && err != nil {
		t.failed = true
	}
	held := t.held
	t.held = nil
	return held
}

// deliver hands ends to OnEnd, in order. The caller holds hooks.
func (t *StageTracker) deliver(ends []StageEnd) {
	if t.OnEnd == nil {
		return
	}
	for _, e := range ends {
		t.OnEnd(e)
	}
}

// endStage records how s ended, unless it already has.
func endStage(s *StageResult, err error) bool {
	if s.Status != StageRunning {
		return false
	}
	s.Duration = time.Since(s.Started)
	if err == nil {
		s.Status = StageOK
		return true
	}
	s.Status = StageFailed
	var se *StageError
	if errors.As(err, &se) {
		s.ExitCode, s.TimedOut = se.ExitCode, se.TimedOut
	}
	return true
}

// StageEnd is how a concurrent stage ended, and what it wrote.
type StageEnd struct {
	Kind, Name string
	// Log is everything written to the stage, in order: its log lines and
	// its commands' output, which the caller wants in its log as one block.
	Log []byte
	// Output is only what its commands wrote, the stage's own tail.
	Output []byte
	Err    error
	// First is whether this is the first of the run's stages to fail,
	// sequential or concurrent: the stage the run's failure names, whose
	// Output is the failure's tail. A stage stopped because of another's
	// failure ends after it, so it never is.
	First bool
}

// Stage is a stage started with Start, running alongside others. It is an
// io.Writer for its commands' output; Log is another for lines about it.
// Both are kept and handed to OnEnd when it ends.
type Stage struct {
	t          *StageTracker
	i          int
	kind, name string
	mu         sync.Mutex
	log, out   bytes.Buffer
}

// Start begins a stage that runs alongside others: it closes no other
// stage, and other stages don't close it. End it with its End.
func (t *StageTracker) Start(kind, name string) *Stage { return t.start(newStage(kind, name)) }

func (t *StageTracker) start(r StageResult) *Stage {
	t.mu.Lock()
	t.add(r)
	s := &Stage{t: t, i: len(t.stages) - 1, kind: r.Kind, name: r.Name}
	t.mu.Unlock()
	t.hook(func() {
		if t.OnBegin != nil {
			t.OnBegin(r.Kind, r.Name, true)
		}
	})
	return s
}

// Write implements io.Writer, keeping p as part of the stage's output.
func (s *Stage) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out.Write(p)
	return s.log.Write(p)
}

// Log returns a writer for lines about the stage that no command printed
// (what it runs, why it stopped): they go in its log block but not in its
// Output.
func (s *Stage) Log() io.Writer { return stageLog{s} }

type stageLog struct{ s *Stage }

func (l stageLog) Write(p []byte) (int, error) {
	l.s.mu.Lock()
	defer l.s.mu.Unlock()
	return l.s.log.Write(p)
}

// End ends the stage, failed if err is non-nil (as for StageTracker.End),
// and hands its output to OnEnd. Only the first call counts. It reports
// whether the stage is the first of the run's stages to fail (see
// StageEnd.First).
func (s *Stage) End(err error) bool {
	t := s.t
	t.hooks.Lock()
	defer t.hooks.Unlock()
	t.mu.Lock()
	if !endStage(&t.stages[s.i], err) {
		t.mu.Unlock()
		return false
	}
	first := err != nil && !t.failed
	if err != nil {
		t.failed = true
	}
	s.mu.Lock()
	e := StageEnd{Kind: s.kind, Name: s.name, Err: err, First: first,
		Log: bytes.Clone(s.log.Bytes()), Output: bytes.Clone(s.out.Bytes())}
	s.mu.Unlock()
	if t.seqSet && t.stages[t.seq].Status == StageRunning {
		t.held = append(t.held, e)
		t.mu.Unlock()
		return first
	}
	t.mu.Unlock()
	t.deliver([]StageEnd{e})
	return first
}

func (p *Pipeline) stage(kind, name string) { p.opts.Stages.Begin(kind, name) }
func (p *Pipeline) currentStage() string    { return p.opts.Stages.Current() }
func (p *Pipeline) closeStage(err error)    { p.opts.Stages.End(err) }
