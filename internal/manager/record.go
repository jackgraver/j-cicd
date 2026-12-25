package manager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"strings"
	"time"

	"j-cicd/internal/config"
	"j-cicd/internal/pipeline"
	"j-cicd/internal/protocol"
	"j-cicd/internal/runlog"
	"j-cicd/internal/store"
)

// runEnv is what a run's body gets from record: where its output goes,
// and the run record it can add results to before it is finished.
type runEnv struct {
	// out receives command output: the run log, plus the echo and the
	// failure tail when those are on.
	out io.Writer
	// log writes timestamped lines to the run log (and the echo).
	log *log.Logger
	// progress is the concise stream, or nil (see Options.Progress).
	progress io.Writer
	// stages is where the pipeline writes its stage lines: the concise
	// stream, or nil.
	stages io.Writer
	// tracker is the run's one record of its stages. The pipeline begins
	// and ends stages on it, and so does anything that runs a stage outside
	// the pipeline (a merge). As each stage begins, record writes its marker
	// to the run log, discards the output kept so far (so a failure's tail
	// is that stage's output alone) and saves the stages to the run, so
	// history shows a running run's progress. The list is the run's stages
	// when it ends.
	tracker *pipeline.StageTracker
	// detail receives lines that explain a stage's outcome but that no
	// command printed: the failure tail includes them.
	detail io.Writer
	run    *store.Run
	// store holds the run, and the earlier runs whose passes it may reuse.
	store *store.Store
	// warnings collects every warnf, for callers that report them
	// themselves (Plan).
	warnings []string
}

// warnf records a warning in the log and, in concise mode, on the
// progress stream, where it would otherwise be lost among hidden output.
func (e *runEnv) warnf(format string, args ...any) {
	e.warnings = append(e.warnings, fmt.Sprintf(format, args...))
	e.log.Printf("warning: "+format, args...)
	if e.progress != nil {
		fmt.Fprintf(e.progress, "warning: "+format+"\n", args...)
	}
}

// tailLines is how much of a failed command's output concise mode shows.
const tailLines = 40

// record starts r in the store, logs its ID and what it is, runs fn with
// the run's output wiring, and records how it ended. A run is recorded
// even when fn fails before doing anything, so it shows up in history.
func record(ctx context.Context, st *store.Store, r store.Run, opts Options, what string, fn func(*runEnv) error) (store.Run, error) {
	h, err := st.StartRun(r)
	if err != nil {
		return store.Run{}, err
	}

	// The tail is kept in every mode: it is recorded with a failed run, so
	// whoever reads the result later needn't fetch the log.
	tail := newTail(tailLines)
	logOut := io.Writer(h.Log)
	var progress io.Writer
	cmdOut := io.MultiWriter(h.Log, tail)
	if opts.Echo != nil {
		logOut = io.MultiWriter(h.Log, opts.Echo)
		cmdOut = io.MultiWriter(logOut, tail)
	} else if opts.Progress != nil {
		progress = opts.Progress
		fmt.Fprintf(progress, "run %s started\n", h.Run.ID)
	}
	logger := log.New(logOut, "", log.LstdFlags)
	logger.Printf("run %s %s", h.Run.ID, what)

	// Stage markers go to the run log in every mode (concise, quiet and Echo
	// alike), because `logs --stage` and a failure's tail rely on them. A
	// stage that prints no progress line still gets one and still starts a
	// fresh tail, so the tail never shows an earlier stage's output.
	//
	// A stage that runs alongside others (a step group, an image build or
	// push) writes its output to a buffer of its own instead, and it
	// reaches the log, the echo and the tail only when the stage ends (or,
	// if a sequential stage is streaming then, when that one ends): marker
	// and output as one block, so the log still reads one stage at a time.
	// The tracker calls these hooks one at a time.
	tracker := &pipeline.StageTracker{}
	// Saved as stages begin and end, not only when the run ends, so history
	// and the dashboard show a running run's progress (and a killed run
	// where it stopped).
	saveStages := func() {
		h.Run.Stages = runStages(tracker.Stages())
		_ = h.Save() // progress only: the final record is written by Finish
	}
	tracker.OnBegin = func(kind, name string, concurrent bool) {
		if !concurrent {
			tail.reset()
			runlog.WriteStageMarker(h.Log, kind, name)
		}
		saveStages()
	}
	tracker.OnEnd = func(e pipeline.StageEnd) {
		runlog.WriteStageMarker(h.Log, e.Kind, e.Name)
		block := e.Log
		if len(block) > 0 && block[len(block)-1] != '\n' {
			// The next marker must start a line of its own.
			block = append(block, '\n')
		}
		_, _ = logOut.Write(block)
		if e.Err != nil && e.First {
			// The run's failure is this stage: its output is the tail, and
			// what other stages print as they are stopped (a step still
			// streaming, a stage that begins before it notices) isn't.
			tail.keep(e.Output)
		}
		saveStages()
	}
	env := &runEnv{out: cmdOut, log: logger, progress: progress, run: &h.Run, stages: progress, tracker: tracker, detail: tail, store: st}
	runErr := fn(env)
	// Whatever began a stage has ended it by now (a pipeline ends its last
	// one as Run returns), so this is every stage with its outcome.
	h.Run.Stages = runStages(tracker.Stages())

	status := store.StatusSuccess
	switch {
	case runErr == nil:
	case ctx.Err() != nil:
		status = store.StatusCancelled
	default:
		status = store.StatusFailed
	}
	errMsg := ""
	if runErr != nil {
		errMsg = runErr.Error()
		logger.Printf("run %s: %v", status, runErr)
		if lines := tailLinesOf(tail); progress != nil && len(lines) > 0 {
			fmt.Fprintf(progress, "--- last %d lines of output (full log: j-cicd logs %s) ---\n%s\n---\n", len(lines), h.Run.ID, strings.Join(lines, "\n"))
		}
		h.Run.Failure = failureOf(ctx, runErr, tailLinesOf(tail))
	} else {
		logger.Printf("run succeeded")
	}

	if err := h.Finish(status, errMsg); err != nil {
		return h.Run, errors.Join(runErr, err)
	}
	return h.Run, runErr
}

// failureOf describes why a run failed, from the error that stopped it
// and the end of the failing stage's output.
func failureOf(ctx context.Context, err error, tail []string) *store.RunFailure {
	f := &store.RunFailure{Kind: store.FailureRun, Message: err.Error(), Tail: tail}
	var se *pipeline.StageError
	if errors.As(err, &se) {
		f.Kind, f.Stage, f.TimedOut = se.Kind, se.Stage, se.TimedOut
		if se.ExitCode >= 0 {
			code := se.ExitCode
			f.ExitCode = &code
		}
	}
	var ae *pipeline.AgentError
	if errors.As(err, &ae) {
		if kind := agentFailureKind(ae); kind != "" {
			f.Kind = kind
		}
	}
	var ce *ConfigError
	switch {
	case ctx.Err() != nil:
		f.Kind = store.FailureCancelled
	case errors.As(err, &ce):
		f.Kind = store.FailureConfig
	}
	return f
}

// agentFailureKind is the failure kind of a deploy or rollback the agent
// didn't complete, from its outcome, or "" to keep the stage's own kind.
// A rollback whose new release failed and was reverted is still just a
// failed rollback; one that couldn't be reverted is rollback-failed either
// way.
func agentFailureKind(ae *pipeline.AgentError) string {
	if ae.Result == nil {
		return store.FailureDeployOutcomeUnknown
	}
	switch ae.Result.Outcome {
	case protocol.OutcomeRollbackFailed, protocol.OutcomeFailedInPlace:
		return store.FailureRollbackFailed
	case protocol.OutcomeUncommitted:
		return store.FailureDeployUncommitted
	}
	if ae.Operation != protocol.OpDeploy {
		return ""
	}
	switch ae.Result.Outcome {
	case protocol.OutcomeAborted:
		return store.FailureDeployAborted
	case protocol.OutcomeRolledBack:
		return store.FailureDeployRolledBack
	}
	return ""
}

// recordAgent records in run how the agent says its deploy or rollback
// ended: its Result, or, when a request got no answer (err), that the
// outcome is unknown, and where to ask.
func recordAgent(run *store.Run, res *protocol.Result, err error, d *config.Deploy) {
	if a := runAgent(res, d); a != nil {
		run.Agent = a
		return
	}
	var ae *pipeline.AgentError
	if d != nil && errors.As(err, &ae) && ae.Result == nil {
		run.Agent = &store.RunAgent{Host: d.Target(), Project: d.Project, Outcome: "unknown", Error: ae.Error()}
	}
}

// runAgent is the agent's answer as a run records it.
func runAgent(res *protocol.Result, d *config.Deploy) *store.RunAgent {
	if res == nil || d == nil {
		return nil
	}
	rel := func(r *protocol.Release) *store.RunRelease {
		if r == nil {
			return nil
		}
		return &store.RunRelease{Ref: r.Ref, Tag: r.Tag}
	}
	a := &store.RunAgent{Host: d.Target(), Project: d.Project, Outcome: string(res.Outcome),
		PhaseReached: string(res.PhaseReached), FailedPhase: string(res.FailedPhase), Error: res.Error}
	for _, c := range res.Components {
		a.Components = append(a.Components, store.RunComponent{Name: c.Name, Changed: c.Changed, From: rel(c.From), To: rel(c.To), Running: rel(c.Running)})
	}
	return a
}

// recordResult records what a pipeline produced in run. It and runStages
// are the one place pipeline results become store records: store keeps
// its own types (JSON names, seconds rather than durations, a missing
// exit code as null) and doesn't depend on the pipeline. Stages aren't
// here: they come from the run's tracker (see record).
func recordResult(run *store.Run, res pipeline.Result, cfg *config.Config) {
	for _, img := range res.Images {
		run.Images = append(run.Images, store.RunImage{Name: img.Name, Repository: img.Repository, Tags: img.Tags, Digest: img.Digest})
	}
	for _, v := range res.Verified {
		run.Verified = append(run.Verified, store.RunVerify{URL: v.URL, Attempts: v.Attempts, Seconds: seconds(v.Duration)})
	}
	for _, a := range res.Artifacts {
		run.Artifacts = append(run.Artifacts, store.RunArtifact{Name: a.Name, Path: filepath.ToSlash(a.Path), SHA256: a.SHA256, Size: a.Size})
	}
	if res.Deployed {
		run.Deployed, run.DeployHost = true, cfg.Deploy.Target()
	}
}

// seconds is d as a run records it, to a tenth of a second.
func seconds(d time.Duration) float64 { return d.Round(100 * time.Millisecond).Seconds() }

// runStages is the stages as the run records them.
func runStages(stages []pipeline.StageResult) []store.RunStage {
	var out []store.RunStage
	for _, s := range stages {
		rs := store.RunStage{Name: s.Name, Kind: s.Kind, Status: s.Status,
			StartedAt: s.Started.UTC(), Seconds: seconds(s.Duration), TimedOut: s.TimedOut, Group: s.Group,
			ReuseKey: s.ReuseKey, ReusedFrom: s.ReusedFrom}
		if s.ExitCode >= 0 {
			code := s.ExitCode
			rs.ExitCode = &code
		}
		out = append(out, rs)
	}
	return out
}

func tailLinesOf(t *tailWriter) []string {
	if t == nil {
		return nil
	}
	return t.Lines()
}
