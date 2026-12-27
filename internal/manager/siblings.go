package manager

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"j-cicd/internal/config"
	"j-cicd/internal/pipeline"
	"j-cicd/internal/store"
)

// sibling is another registered project in the repository a PR belongs to.
type sibling struct {
	Target
	// prefix is its directory inside the repository, "" for the root.
	prefix string
}

func (s sibling) configFile() string { return repoPath(s.prefix, s.Dir, s.ConfigPath) }

func (s sibling) where() string {
	if s.prefix == "" {
		return "the repository root"
	}
	return s.prefix + "/"
}

// repoPath is file, on disk under (or near) dir, as a path inside the
// repository dir is at prefix in.
func repoPath(prefix, dir, file string) string {
	rel, err := filepath.Rel(dir, file)
	if err != nil {
		return file
	}
	return path.Join(prefix, filepath.ToSlash(rel))
}

// findSiblings returns the registered projects that share m's repository
// (from any of its worktrees), without t itself. A project whose directory
// is gone or isn't in git is not one.
func findSiblings(ctx context.Context, st *store.Store, t Target, m *mergeSetup) ([]sibling, error) {
	projects, err := st.Projects()
	if err != nil {
		return nil, err
	}
	repo, _, err := repoOf(ctx, m.dir)
	if err != nil {
		return nil, err
	}
	var found []sibling
	for _, p := range projects {
		pRepo, prefix, err := repoOf(ctx, p.Dir)
		if err != nil || pRepo != repo {
			continue
		}
		s := sibling{Target: TargetFor(p), prefix: prefix}
		// The target may be a path to a registered project's directory in
		// another worktree, under another name.
		if p.Name == t.Name || (prefix == m.prefix && s.configFile() == repoPath(m.prefix, m.dir, m.configPath)) {
			continue
		}
		found = append(found, s)
	}
	return found, nil
}

// repoOf identifies dir's repository, the same for all its worktrees, and
// dir's path inside it.
func repoOf(ctx context.Context, dir string) (repo, prefix string, err error) {
	out, err := git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir", "--show-prefix")
	if err != nil {
		return "", "", err
	}
	repo, prefix, _ = strings.Cut(out, "\n")
	return repo, strings.TrimSuffix(prefix, "/"), nil
}

// pickSiblings returns the siblings named by --with, once each and in the
// order given, and refuses a name that isn't one.
func pickSiblings(st *store.Store, t Target, all []sibling, names []string) ([]sibling, error) {
	var picked []sibling
	for _, name := range names {
		if slices.ContainsFunc(picked, func(s sibling) bool { return s.Name == name }) {
			continue
		}
		i := slices.IndexFunc(all, func(s sibling) bool { return s.Name == name })
		if i < 0 {
			if name == t.Name {
				return nil, fmt.Errorf("%w: --with %s: that is the project being merged; name another one", ErrRefused, name)
			}
			if _, err := st.Project(name); err != nil {
				return nil, fmt.Errorf("--with: %w", err)
			}
			return nil, fmt.Errorf("%w: --with %s: it isn't another project in %s's repository", ErrRefused, name, t.Name)
		}
		picked = append(picked, all[i])
	}
	return picked, nil
}

// touchedSiblings returns the siblings the changed files belong to. A file
// belongs to the projects with the deepest directory containing it. Those
// sharing the target's own directory would be touched by every PR, so they
// count only when their config changes.
func touchedSiblings(all []sibling, targetPrefix string, files []string) []sibling {
	touched := map[string]bool{}
	for _, file := range files {
		deepest := -1
		if within(targetPrefix, file) {
			deepest = len(targetPrefix)
		}
		for _, s := range all {
			if within(s.prefix, file) {
				deepest = max(deepest, len(s.prefix))
			}
		}
		for _, s := range all {
			owns := s.prefix != targetPrefix && within(s.prefix, file) && len(s.prefix) == deepest
			if owns || file == s.configFile() {
				touched[s.Name] = true
			}
		}
	}
	var out []sibling
	for _, s := range all {
		if touched[s.Name] {
			out = append(out, s)
		}
	}
	return out
}

func within(prefix, file string) bool {
	return prefix == "" || strings.HasPrefix(file, prefix+"/")
}

// setupSiblings fills in m.with, and m.warnings for the projects the PR
// changes that the merge won't test.
func setupSiblings(ctx context.Context, st *store.Store, t Target, m *mergeSetup, names []string) error {
	all, err := findSiblings(ctx, st, t, m)
	if err != nil {
		return err
	}
	if m.with, err = pickSiblings(st, t, all, names); err != nil {
		return err
	}
	if len(all) == len(m.with) {
		return nil
	}
	// Three dots: what the PR changes, not what its base gained since.
	// --no-renames: otherwise a file moved out of a project is not listed there.
	out, err := git(ctx, m.dir, "diff", "--name-only", "--no-renames", "--no-relative", "-z", m.base+"..."+m.head)
	if err != nil {
		m.warnings = append(m.warnings, fmt.Sprintf("couldn't tell whether PR #%d changes other projects in this repository: %v", m.pr.Number, err))
		return nil
	}
	files := strings.FieldsFunc(out, func(r rune) bool { return r == 0 })
	for _, s := range touchedSiblings(all, m.prefix, files) {
		if slices.ContainsFunc(m.with, func(w sibling) bool { return w.Name == s.Name }) {
			continue
		}
		m.warnings = append(m.warnings, fmt.Sprintf("PR #%d also changes project %s (%s), whose steps this merge doesn't run: add --with %s to test it too", m.pr.Number, s.Name, s.where(), s.Name))
	}
	return nil
}

// siblingSteps is cfg with its steps (and groups) named after the project,
// so they can't be mistaken for the target's in the run's stages. They
// always run: a pass is looked up in the history of the project a run
// belongs to, and this run isn't the sibling's.
func siblingSteps(name string, cfg *config.Config) (*config.Config, error) {
	if len(cfg.Steps) == 0 {
		return nil, fmt.Errorf("the merged config of %s has no steps:, so --with %s would test nothing", name, name)
	}
	named := *cfg
	named.Steps = slices.Clone(cfg.Steps)
	for i := range named.Steps {
		s := &named.Steps[i]
		s.Name = name + "/" + s.Name
		if s.Group != "" {
			s.Group = name + "/" + s.Group
		}
		s.Reuse = nil
	}
	return &named, nil
}

// siblingRun is a sibling's steps, ready to run in the trial checkout.
type siblingRun struct {
	name, dir string
	cfg       *config.Config
}

func prepareSiblings(m *mergeSetup, snapDir string) ([]siblingRun, error) {
	var runs []siblingRun
	for _, s := range m.with {
		dir := filepath.Join(snapDir, filepath.FromSlash(s.prefix))
		cfg, err := committedConfig(s.Dir, s.ConfigPath, dir, m.headRev)
		if err != nil {
			return nil, fmt.Errorf("--with %s: %w", s.Name, err)
		}
		if cfg, err = siblingSteps(s.Name, cfg); err != nil {
			return nil, err
		}
		runs = append(runs, siblingRun{name: s.Name, dir: dir, cfg: cfg})
	}
	return runs, nil
}

// runSiblings runs each project's steps in the trial checkout at snapDir,
// first putting it back to the merge result, so no project passes thanks to
// what another's steps left behind.
func runSiblings(ctx context.Context, runs []siblingRun, snapDir, revision string, opts Options, env *runEnv) error {
	for _, r := range runs {
		if err := resetCheckout(ctx, snapDir); err != nil {
			env.warnf("couldn't clean the checkout before %s's steps: %v", r.name, err)
		}
		env.log.Printf("running the steps of %s on the same merge", r.name)
		p := pipeline.New(r.dir, pipeline.Options{
			Revision:  revision,
			RequestID: env.run.ID,
			StepsOnly: true,
			Runner:    runnerFor(opts, env.out, stepEnv(r.cfg.Name, revision)...),
			Logger:    env.log,
			Progress:  env.stages,
			Stages:    env.tracker,
			Detail:    env.detail,
		})
		if _, err := p.Run(ctx, r.cfg); err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("cancelled: %w", err)
			}
			return err
		}
	}
	return nil
}

func resetCheckout(ctx context.Context, dir string) error {
	if _, err := git(ctx, dir, "reset", "--hard", "--quiet"); err != nil {
		return err
	}
	_, err := git(ctx, dir, "clean", "-ffdxq")
	return err
}
