package manager

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"j-cicd/internal/config"
	"j-cicd/internal/pipeline"
	"j-cicd/internal/store"
)

// Check runs only t's steps, the way a pipeline run would, without building
// images, pushing or deploying: "will this pass the pipeline?" as one
// command that reads the same config. With ref == "" the project directory
// is checked as it is on disk (under the project's lock, since steps write
// build output there). With a ref (any commit-ish: a branch, a PR head, a
// SHA) that commit is checked out into a throwaway worktree and its own
// committed config is used, so a feature branch can be checked while a
// release branch is configured. It is recorded as a run of kind check.
func Check(ctx context.Context, st *store.Store, t Target, ref string, opts Options) (store.Run, error) {
	// The directory as on disk, whatever branch: says: a check of the
	// working tree is a check of what is on disk.
	src, err := localBuild(t)
	if err != nil {
		return store.Run{}, err
	}
	dir, configPath, revision := src.dir, src.configPath, src.revision
	opts.StepsOnly = true

	var rel *release
	if ref == "" {
		unlock, err := lock(st, t)
		if err != nil {
			return store.Run{}, err
		}
		defer unlock()
	} else {
		if rel, err = resolveRef(ctx, dir, ref); err != nil {
			return store.Run{}, err
		}
		revision = rel.revision
	}

	what := fmt.Sprintf("check of %q in %s", t.Name, dir)
	if rel != nil {
		what = fmt.Sprintf("check of %q at %s (%s)", t.Name, ref, rel.revision)
	}
	return record(ctx, st, store.Run{
		Project:  t.Name,
		Kind:     store.KindCheck,
		Dir:      dir,
		Config:   configPath,
		Revision: revision,
	}, opts, what, func(env *runEnv) error {
		if rel == nil {
			return prepareAndExecute(ctx, src, snapshotDir(st.Root(), t.Name), opts, env)
		}
		// A check of a ref holds no lock, so its snapshot is unique per run:
		// it can't collide with a release run's, and two checks of one
		// commit can't remove each other's checkout (createSnapshot clears
		// whatever it finds).
		snapDir := filepath.Join(st.Root(), "snapshots", fmt.Sprintf("%s-check-%d-%d", t.Name, os.Getpid(), time.Now().UnixNano()))
		prep, err := prepareRef(ctx, snapDir, dir, configPath, rel, env)
		if err != nil {
			return err
		}
		defer prep.cleanup()
		return execute(ctx, prep, opts, env)
	})
}

// PlanCheck is what Check(t, ref) would run, worked out without running
// it: the source (the directory as on disk, or ref's commit) and the steps
// of the config that would be used. A ref that isn't a commit is a problem
// in the plan; a config that doesn't load is a *ConfigError.
func PlanCheck(ctx context.Context, st *store.Store, t Target, ref string, noReuse bool) (*Plan, error) {
	src, err := localBuild(t)
	if err != nil {
		return nil, err
	}
	if src.cfgErr != nil {
		return nil, &ConfigError{Err: src.cfgErr}
	}
	plan := &Plan{Project: t.Name, Dir: src.dir, Revision: src.revision, stepsOnly: true}
	cfg := src.cfg
	var reuse func(*config.Step) pipeline.StepReuse
	if ref == "" {
		// Only a check of the directory takes the project's lock.
		if active, busy, _ := Busy(st, t.Name); busy {
			plan.Busy = active.ID
		}
		plan.Dirty = strings.HasSuffix(src.revision, "-dirty")
	} else {
		rel, err := resolveRef(ctx, src.dir, ref)
		if err != nil {
			plan.Problems = append(plan.Problems, err.Error())
			return plan, nil
		}
		plan.Ref, plan.Revision = ref, rel.revision
		env := &runEnv{out: io.Discard, log: log.New(io.Discard, "", 0), run: &store.Run{}}
		snapDir := filepath.Join(st.Root(), "plans", fmt.Sprintf("%s-check-%d", t.Name, os.Getpid()))
		prep, err := prepareRef(ctx, snapDir, src.dir, src.configPath, rel, env)
		if err != nil {
			return nil, err
		}
		defer prep.cleanup()
		cfg = prep.cfg
		reuse = newReuser(st, t.Name, checkoutTree(ctx, prep), "", cfg, noReuse).reuse
	}
	plan.Steps = append(plan.Steps, pipeline.PlanSteps(cfg, reuse)...)
	return plan, nil
}

// resolveRef turns a commit-ish into the commit to check out.
func resolveRef(ctx context.Context, dir, ref string) (*release, error) {
	prefix, err := git(ctx, dir, "rev-parse", "--show-prefix")
	if err != nil {
		return nil, fmt.Errorf("--ref needs a git repository, but %s is not in one", dir)
	}
	if strings.HasPrefix(ref, "-") {
		return nil, fmt.Errorf("--ref %q is not a commit", ref)
	}
	commit, err := git(ctx, dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return nil, fmt.Errorf("--ref %s is not a commit in %s", ref, dir)
	}
	revision, err := git(ctx, dir, "rev-parse", "--short=12", commit)
	if err != nil {
		return nil, err
	}
	return &release{branch: ref, commit: commit, revision: revision, prefix: strings.TrimSuffix(prefix, "/")}, nil
}

// prepareRef checks rel out at snapDir and loads the config committed
// there.
func prepareRef(ctx context.Context, snapDir, dir, configPath string, rel *release, env *runEnv) (*prepared, error) {
	env.log.Printf("checking %s at %s from a clean checkout (uncommitted changes in %s are not included)", rel.branch, rel.revision, dir)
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
	cfg, err := committedConfig(dir, configPath, buildDir, rel.revision)
	if err != nil {
		cleanup()
		return nil, err
	}
	return &prepared{dir: buildDir, cfg: cfg, revision: rel.revision, fresh: true, cleanup: cleanup}, nil
}
