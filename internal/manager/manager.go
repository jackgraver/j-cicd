// Package manager executes a project's pipeline as a recorded run: it
// resolves what to build, records the run in the store, sends all output
// to the run's log, and records how it ended. The CLI and the interactive
// UI both run projects through here, so every run lands in history the
// same way whichever started it.
package manager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"j-cicd/internal/config"
	"j-cicd/internal/detect"
	"j-cicd/internal/execx"
	"j-cicd/internal/pipeline"
	"j-cicd/internal/runlog"
	"j-cicd/internal/store"
)

// Target is what to run: a project name to record the run under, the
// directory the pipeline runs in, and its config.
type Target struct {
	Name       string
	Dir        string
	ConfigPath string
}

// TargetFor returns the target for a registered project.
func TargetFor(p store.Project) Target {
	return Target{Name: p.Name, Dir: p.Dir, ConfigPath: p.ConfigPath()}
}

// Options are the per-invocation settings of a run.
type Options struct {
	Push bool
	// Deploy runs the config's deploy: stage after pushing; DeployDirty
	// allows that for a build of uncommitted changes.
	Deploy, DeployDirty bool
	// Commit pins a release-branch run to one commit (as `run --plan`
	// reports) instead of the branch's tip, so a run can't build something
	// other than what was reviewed. It needs branch: in the config.
	Commit string
	// StepsOnly runs only the config's steps (see pipeline.Options).
	StepsOnly bool
	// Echo, if set, also receives everything written to the run log (the
	// CLI passes stderr so a foreground run is visible as it happens).
	Echo io.Writer
	// Progress, if set (and Echo isn't), receives a concise account of the
	// run instead: one line per stage, any warnings, and, if the run
	// fails, the last lines of the failing command's output. The full
	// output is still recorded in the run log either way.
	Progress io.Writer
	// Runner overrides how commands execute; nil means real processes.
	// Tests substitute a fake here.
	Runner execx.CommandRunner
	// GitHub overrides how Merge reads and merges pull requests; nil means
	// gh, for the repository the project's remote points at.
	GitHub PullRequests
}

// ErrBusy means the project already has a run in progress. Two pipelines
// in one project directory would race on its build output and images.
var ErrBusy = errors.New("already running")

// ConfigError is a run that failed because its config couldn't be loaded,
// as opposed to a pipeline that ran and failed.
type ConfigError struct{ Err error }

func (e *ConfigError) Error() string { return "load config: " + e.Err.Error() }
func (e *ConfigError) Unwrap() error { return e.Err }

// Busy returns the project's in-progress run, if it has one.
func Busy(st *store.Store, project string) (store.Run, bool, error) {
	runs, err := st.Runs(project, 0)
	if err != nil {
		return store.Run{}, false, err
	}
	// The lock, not this, is what excludes a second run. Checks of a commit
	// and merges take none and don't touch what a run builds, so they
	// aren't "busy".
	for _, r := range runs {
		if store.SideRun(r.Kind) {
			continue
		}
		if !r.Status.Done() {
			return r, true, nil
		}
		break
	}
	return store.Run{}, false, nil
}

// Run executes t's pipeline and records it in st. It returns the recorded
// run along with the pipeline's error, if any. A run is recorded even when
// its config fails to load, so a broken config shows up in history rather
// than vanishing.
func Run(ctx context.Context, st *store.Store, t Target, opts Options) (store.Run, error) {
	unlock, err := lock(st, t)
	if err != nil {
		return store.Run{}, err
	}
	defer unlock()

	src, err := resolveBuild(ctx, t, opts.Commit)
	if err != nil {
		return store.Run{}, err
	}

	// How the built commit relates to its remote, so nobody has to guess
	// whether "main" meant the local branch or origin's.
	syncNote := syncWarning(ctx, src.dir, src.rel)

	return record(ctx, st, store.Run{
		Project:  t.Name,
		Dir:      src.dir,
		Config:   src.configPath,
		Revision: src.revision,
		Push:     opts.Push,
	}, opts, fmt.Sprintf("of %q in %s", t.Name, src.dir), func(env *runEnv) error {
		if !src.hasRevision && src.relErr == nil {
			env.log.Printf("no git revision for %s — images will only be tagged \"latest\"", src.dir)
		}
		if src.relErr != nil {
			return src.relErr
		}
		if syncNote != "" {
			env.warnf("%s", syncNote)
		}
		return prepareAndExecute(ctx, src, snapshotDir(st.Root(), t.Name), opts, env)
	})
}

// buildSource is what a run of a target builds, worked out once before the
// run starts: the project directory and its config as on disk, and, when
// the config names a release branch:, the commit of it to build instead.
type buildSource struct {
	dir, configPath string
	// revision tags each image with the commit it was built from, so a
	// deploy has something immutable to pin even though "latest" moves:
	// the release's commit, else the directory's (possibly "-dirty").
	// hasRevision is false outside git.
	revision    string
	hasRevision bool
	// cfg is the config as on disk, loaded with the directory's revision;
	// cfgErr is why it didn't load (a run records that as a config error).
	cfg    *config.Config
	cfgErr error
	// rel is the release to build from a clean checkout, nil to build the
	// directory itself; relErr is why the release couldn't be resolved.
	rel    *release
	relErr error
}

// localBuild is t's directory as it is on disk, with its config.
func localBuild(t Target) (*buildSource, error) {
	dir, configPath, err := absPaths(t)
	if err != nil {
		return nil, err
	}
	src := &buildSource{dir: dir, configPath: configPath}
	src.revision, src.hasRevision = detect.GitRevision(dir)
	src.cfg, src.cfgErr = config.Load(configPath, src.revision)
	return src, nil
}

// resolveBuild is what Run builds for t: the directory, or, with branch: in
// its config, that branch's commit (pinned to commit, if set), so the
// revision is the branch's, never "-dirty".
func resolveBuild(ctx context.Context, t Target, commit string) (*buildSource, error) {
	src, err := localBuild(t)
	if err != nil || src.cfgErr != nil {
		return src, err
	}
	switch {
	case src.cfg.Branch != "":
		src.rel, src.relErr = resolveRelease(ctx, src.dir, src.cfg.Branch, src.cfg.Remote, commit)
		if src.relErr == nil {
			src.revision, src.hasRevision = src.rel.revision, true
		}
	case commit != "":
		src.relErr = errors.New("--commit needs branch: in the config, so there is a release history to take the commit from")
	}
	return src, nil
}

// Rollback reverts t's last deploy: the deploy host's agent puts each
// service the last deploy changed back on the release it replaced, and
// health-checks it. It's recorded like a run (kind rollback) and holds the
// project's lock, so it can't interleave with a build of the same project.
// The deploy: section comes from the project's config as it is on disk.
func Rollback(ctx context.Context, st *store.Store, t Target, opts Options) (store.Run, error) {
	unlock, err := lock(st, t)
	if err != nil {
		return store.Run{}, err
	}
	defer unlock()

	dir, configPath, err := absPaths(t)
	if err != nil {
		return store.Run{}, err
	}
	return record(ctx, st, store.Run{
		Project: t.Name,
		Kind:    store.KindRollback,
		Dir:     dir,
		Config:  configPath,
	}, opts, fmt.Sprintf("rolling back %q's last deploy", t.Name), func(env *runEnv) error {
		cfg, err := config.Load(configPath, "")
		if err != nil {
			return &ConfigError{Err: err}
		}
		p := pipeline.New(dir, pipeline.Options{Runner: runnerFor(opts, env.out), Logger: env.log, Progress: env.stages, Stages: env.tracker, Detail: env.detail})
		err = p.Rollback(ctx, cfg)
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("cancelled: %w", err)
			}
			return err
		}
		return nil
	})
}

// lock takes the project's run lock. The lock, not the run history, is
// what makes a run exclusive: two launches a moment apart would both see
// no run in progress.
func lock(st *store.Store, t Target) (func(), error) {
	unlock, err := st.LockProject(t.Name)
	if errors.Is(err, store.ErrLocked) {
		if active, busy, _ := Busy(st, t.Name); busy {
			return nil, fmt.Errorf("%s: %w (run %s)", t.Name, ErrBusy, active.ID)
		}
		return nil, fmt.Errorf("%s: %w", t.Name, ErrBusy)
	}
	return unlock, err
}

func absPaths(t Target) (dir, configPath string, err error) {
	if dir, err = filepath.Abs(t.Dir); err != nil {
		return "", "", err
	}
	if configPath, err = filepath.Abs(t.ConfigPath); err != nil {
		return "", "", err
	}
	return dir, configPath, nil
}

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
	tracker := &pipeline.StageTracker{}
	tracker.OnBegin = func(kind, name string) {
		tail.reset()
		runlog.WriteStageMarker(h.Log, kind, name)
		// Saved now, not only when the run ends, so history and the
		// dashboard show a running run's progress (and a killed run where
		// it stopped).
		h.Run.Stages = runStages(tracker.Stages())
		_ = h.Save() // progress only: the final record is written by Finish
	}
	env := &runEnv{out: cmdOut, log: logger, progress: progress, run: &h.Run, stages: progress, tracker: tracker, detail: tail}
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
	var ce *ConfigError
	switch {
	case ctx.Err() != nil:
		f.Kind = store.FailureCancelled
	case errors.As(err, &ce):
		f.Kind = store.FailureConfig
	}
	return f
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
		rs := store.RunStage{Name: s.Name, Kind: s.Kind, Status: s.Status, Seconds: seconds(s.Duration), TimedOut: s.TimedOut}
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

// runnerFor is opts.Runner, else real processes writing to out. One
// writer for both streams keeps stdout and stderr in the order they were
// written.
func runnerFor(opts Options, out io.Writer, env ...string) execx.CommandRunner {
	if opts.Runner != nil {
		return opts.Runner
	}
	return execx.ExecRunner{Stdout: out, Stderr: out, Env: env}
}

// stepEnv is what every step and docker command gets on top of j-cicd's
// own environment: J_CICD_REVISION, the revision the images are tagged
// with, so a step can stamp it into what it builds (a version.json that a
// deploy.verify check then looks for).
func stepEnv(revision string) []string {
	if revision == "" {
		return nil
	}
	return []string{"J_CICD_REVISION=" + revision}
}

// prepared is a pipeline ready to run: the directory to run it in, its
// config, the revision it builds, and how to clean up (remove the
// snapshot, if there is one).
type prepared struct {
	dir      string
	cfg      *config.Config
	revision string
	cleanup  func()
}

// prepare resolves what a run of src builds. Without a release it's the
// project directory and its config. With one it's a fresh snapshot of the
// release commit at snapDir, with the config as committed there.
func prepare(ctx context.Context, src *buildSource, snapDir string, env *runEnv) (*prepared, error) {
	if src.cfgErr != nil {
		return nil, &ConfigError{Err: src.cfgErr}
	}
	rel, dir, configPath := src.rel, src.dir, src.configPath
	if rel == nil {
		return &prepared{dir: dir, cfg: src.cfg, revision: src.revision, cleanup: func() {}}, nil
	}

	env.log.Printf("building %s at %s from a clean checkout (uncommitted changes and other branches in %s are not included)", rel.source(), rel.revision, dir)
	snap, err := createSnapshot(ctx, snapDir, dir, rel)
	if err != nil {
		return nil, err
	}
	cleanup := func() {
		if err := snap.remove(); err != nil {
			env.warnf("couldn't remove snapshot %s: %v", snap.dir, err)
		}
	}
	buildDir := filepath.Join(snap.dir, rel.prefix)

	// The config is part of what's released, so it comes from the commit
	// too, unless it lives outside the project (--config elsewhere).
	if inside, err := filepath.Rel(dir, configPath); err == nil && inside != ".." && !strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
		configPath = filepath.Join(buildDir, inside)
		if _, err := os.Stat(configPath); errors.Is(err, os.ErrNotExist) {
			cleanup()
			if rel.remote != "" {
				return nil, &ConfigError{Err: fmt.Errorf("%s/%s at %s has no %s: push it to %s (if it's only committed locally) or set remote: none to build the local branch", rel.remote, rel.branch, rel.revision, inside, rel.remote)}
			}
			return nil, &ConfigError{Err: fmt.Errorf("%s at %s has no %s: commit it to %s", rel.branch, rel.revision, inside, rel.branch)}
		}
	}
	cfg, err := config.Load(configPath, src.revision)
	if err != nil {
		cleanup()
		return nil, &ConfigError{Err: err}
	}
	if cfg.Branch != rel.branch {
		env.warnf("the config committed on %s doesn't say branch: %s (only your working copy does) — commit it so the setting is part of the project", rel.branch, rel.branch)
	}
	if cfg.Remote != rel.setting {
		env.warnf("the config committed on %s doesn't say remote: %q (only your working copy does) — commit it so the setting is part of the project", rel.branch, rel.setting)
	}
	return &prepared{dir: buildDir, cfg: cfg, revision: src.revision, cleanup: cleanup}, nil
}

// prepareAndExecute runs the pipeline in src's directory, or, with a
// release, in a fresh snapshot of its commit at snapDir that is removed
// afterwards.
func prepareAndExecute(ctx context.Context, src *buildSource, snapDir string, opts Options, env *runEnv) error {
	prep, err := prepare(ctx, src, snapDir, env)
	if err != nil {
		return err
	}
	defer prep.cleanup()
	return execute(ctx, prep, opts, env)
}

// execute runs the pipeline prep is ready for and records its results.
func execute(ctx context.Context, prep *prepared, opts Options, env *runEnv) error {
	cfg, revision := prep.cfg, prep.revision
	p := pipeline.New(prep.dir, pipeline.Options{
		Push:        opts.Push,
		Deploy:      opts.Deploy,
		Revision:    revision,
		DeployDirty: opts.DeployDirty,
		StepsOnly:   opts.StepsOnly,
		Runner:      runnerFor(opts, env.out, stepEnv(revision)...),
		Logger:      env.log,
		Progress:    env.stages,
		Stages:      env.tracker,
		Detail:      env.detail,
	})
	res, err := p.Run(ctx, cfg)
	recordResult(env.run, res, cfg)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("cancelled: %w", err)
		}
		return err
	}
	return nil
}
