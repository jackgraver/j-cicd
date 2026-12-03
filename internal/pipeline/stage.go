package pipeline

import (
	"errors"
	"fmt"
	"os/exec"
	"time"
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

// StageResult is how one stage of the last Run went.
type StageResult struct {
	Name, Kind, Status string
	Started            time.Time
	Duration           time.Duration
	// ExitCode is the failing command's exit status, or -1 if the stage
	// didn't fail on one (it passed, timed out, or failed some other way).
	ExitCode int
	TimedOut bool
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
type StageTracker struct {
	// OnBegin, if set, is called as each stage begins (kind is one of the
	// Kind* constants, name the step or image or target), after the previous
	// stage has been closed, so Stages already includes the new one. It is
	// how a caller marks where a stage's output starts and saves progress.
	OnBegin func(kind, name string)
	stages  []StageResult
}

// Stages returns the stages begun so far, in order.
func (t *StageTracker) Stages() []StageResult { return t.stages }

// Begin starts a new stage, closing the previous one as passed. Whatever
// fails next is attributed to it until another begins.
func (t *StageTracker) Begin(kind, name string) {
	t.End(nil)
	t.stages = append(t.stages, StageResult{Name: name, Kind: kind, Status: StageRunning, Started: time.Now(), ExitCode: -1})
	if t.OnBegin != nil {
		t.OnBegin(kind, name)
	}
}

// Current is the name of the stage most recently begun.
func (t *StageTracker) Current() string {
	if len(t.stages) == 0 {
		return ""
	}
	return t.stages[len(t.stages)-1].Name
}

// End ends the running stage, if there is one: failed if err is non-nil
// (with the exit code and timeout a *StageError carries), else passed.
func (t *StageTracker) End(err error) {
	if len(t.stages) == 0 {
		return
	}
	s := &t.stages[len(t.stages)-1]
	if s.Status != StageRunning {
		return
	}
	s.Duration = time.Since(s.Started)
	if err == nil {
		s.Status = StageOK
		return
	}
	s.Status = StageFailed
	var se *StageError
	if errors.As(err, &se) {
		s.ExitCode, s.TimedOut = se.ExitCode, se.TimedOut
	}
}

// Stages returns the stages the last Run started, in order.
func (p *Pipeline) Stages() []StageResult { return p.stages.Stages() }

func (p *Pipeline) stage(kind, name string) { p.stages.Begin(kind, name) }
func (p *Pipeline) currentStage() string    { return p.stages.Current() }
func (p *Pipeline) closeStage(err error)    { p.stages.End(err) }
