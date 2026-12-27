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
	"path/filepath"

	"j-cicd/internal/execx"
	"j-cicd/internal/pipeline"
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
	// Deploy runs the config's deploy: stage after pushing. It needs
	// branch: in the config: a deploy ships a commit of the release
	// branch, never the working tree.
	Deploy bool
	// Commit pins a release-branch run to one commit (as `deploy --plan`
	// reports) instead of the branch's tip, so a run can't build something
	// other than what was reviewed. It needs branch: in the config.
	Commit string
	// StepsOnly runs only the config's steps (see pipeline.Options).
	StepsOnly bool
	// NoReuse runs every step, even one with an earlier pass to reuse
	// (reuse: in the config). Its passes are still recorded.
	NoReuse bool
	// With names other registered projects of the same repository whose
	// steps Merge runs too.
	With []string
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

	src, err := resolveBuild(ctx, t, opts)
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

// Rollback reverts t's last deploy: the deploy host's agent puts each
// service the last deploy changed back on the release it replaced, and
// health-checks it. It's recorded like a run (kind rollback) and holds the
// project's lock, so it can't interleave with a build of the same project.
// With a release branch:, the deploy: section comes from the config
// committed on its tip, checked out like a run's (a command deploy's
// rollback: runs in that checkout); if the branch can't be checked out, or
// without branch:, from the config on disk.
func Rollback(ctx context.Context, st *store.Store, t Target, opts Options) (store.Run, error) {
	unlock, err := lock(st, t)
	if err != nil {
		return store.Run{}, err
	}
	defer unlock()

	src, err := resolveBuild(ctx, t, Options{})
	if err != nil {
		return store.Run{}, err
	}
	return record(ctx, st, store.Run{
		Project: t.Name,
		Kind:    store.KindRollback,
		Dir:     src.dir,
		Config:  src.configPath,
	}, opts, fmt.Sprintf("rolling back %q's last deploy", t.Name), func(env *runEnv) error {
		if src.relErr != nil && src.cfgErr == nil {
			// A rollback is for when things are already wrong: an
			// unreachable remote shouldn't also block it.
			env.warnf("can't check out the release branch (%v); rolling back with the config on disk", src.relErr)
			src.rel = nil
		}
		prep, err := prepare(ctx, src, snapshotDir(st.Root(), t.Name), env)
		if err != nil {
			return err
		}
		defer prep.cleanup()
		cfg := prep.cfg
		p := pipeline.New(prep.dir, pipeline.Options{RequestID: env.run.ID, Runner: runnerFor(opts, env.out, stepEnv(cfg.Name, "")...), Logger: env.log, Progress: env.stages, Stages: env.tracker, Detail: env.detail})
		err = p.Rollback(ctx, cfg)
		recordAgent(env.run, p.AgentResult(), err, cfg.Deploy)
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

// runnerFor is opts.Runner, else real processes writing to out. One
// writer for both streams keeps stdout and stderr in the order they were
// written.
func runnerFor(opts Options, out io.Writer, env ...string) execx.CommandRunner {
	if opts.Runner != nil {
		return opts.Runner
	}
	return execx.ExecRunner{Stdout: out, Stderr: out, Env: env}
}

// stepEnv is what every step, docker command and deploy command gets on
// top of j-cicd's own environment: J_CICD_PROJECT, the config's name:,
// and J_CICD_REVISION, the revision the images are tagged with, so a step
// can stamp it into what it builds (a version.json that a deploy.verify
// check then looks for).
func stepEnv(project, revision string) []string {
	env := []string{"J_CICD_PROJECT=" + project}
	if revision != "" {
		env = append(env, "J_CICD_REVISION="+revision)
	}
	return env
}
