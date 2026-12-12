package manager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"j-cicd/internal/config"
	"j-cicd/internal/detect"
	"j-cicd/internal/pipeline"
)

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

// ErrNoBranch is a deploy of a project whose config has no branch:.
var ErrNoBranch = errors.New("deploy needs branch: in the config")

// resolveBuild is what Run builds for t with opts: the directory, or, with
// branch: in its config, that branch's commit (pinned to opts.Commit, if
// set), so the revision is the branch's, never "-dirty". A deploy needs
// branch:, so it never ships the working tree.
func resolveBuild(ctx context.Context, t Target, opts Options) (*buildSource, error) {
	src, err := localBuild(t)
	if err != nil || src.cfgErr != nil {
		return src, err
	}
	switch {
	case src.cfg.Branch != "":
		src.rel, src.relErr = resolveRelease(ctx, src.dir, src.cfg.Branch, src.cfg.Remote, opts.Commit)
		if src.relErr == nil {
			src.revision, src.hasRevision = src.rel.revision, true
		}
	case opts.Deploy && src.cfg.Deploy != nil:
		src.relErr = fmt.Errorf("%w: a deploy ships a commit of the release branch, never the working tree; add branch: (e.g. branch: main) and commit it (build and check still work on the working tree)", ErrNoBranch)
	case opts.Commit != "":
		src.relErr = errors.New("--commit needs branch: in the config, so there is a release history to take the commit from")
	}
	return src, nil
}

// prepared is a pipeline ready to run: the directory to run it in, its
// config, the revision it builds, and how to clean up (remove the
// snapshot, if there is one).
type prepared struct {
	dir      string
	cfg      *config.Config
	revision string
	// fresh is whether dir is a clean checkout of a commit (a snapshot),
	// rather than the project directory as it is on disk.
	fresh   bool
	cleanup func()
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
	return &prepared{dir: buildDir, cfg: cfg, revision: src.revision, fresh: true, cleanup: cleanup}, nil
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
	env.run.Tree = checkoutTree(ctx, prep)
	reuse := newReuser(env.store, env.run.Project, env.run.Tree, env.run.ID, cfg, opts.NoReuse)
	p := pipeline.New(prep.dir, pipeline.Options{
		Push:      opts.Push,
		Deploy:    opts.Deploy,
		Revision:  revision,
		RequestID: env.run.ID,
		StepsOnly: opts.StepsOnly,
		Runner:    runnerFor(opts, env.out, stepEnv(cfg.Name, revision)...),
		Logger:    env.log,
		Progress:  env.stages,
		Stages:    env.tracker,
		Detail:    env.detail,
		Reuse:     reuse.reuse,
	})
	res, err := p.Run(ctx, cfg)
	recordResult(env.run, res, cfg)
	recordAgent(env.run, res.Agent, err, cfg.Deploy)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("cancelled: %w", err)
		}
		return err
	}
	return nil
}

// committedConfig loads the config as committed in a checkout whose project
// directory is buildDir, unless it lives outside the project (--config
// elsewhere), in which case configPath itself is loaded.
func committedConfig(dir, configPath, buildDir, revision string) (*config.Config, error) {
	if inside, err := filepath.Rel(dir, configPath); err == nil && inside != ".." && !strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
		configPath = filepath.Join(buildDir, inside)
	}
	cfg, err := config.Load(configPath, revision)
	if err != nil {
		return nil, &ConfigError{Err: fmt.Errorf("at %s: %w", revision, err)}
	}
	return cfg, nil
}
