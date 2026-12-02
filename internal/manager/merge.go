package manager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"j-cicd/internal/config"
	"j-cicd/internal/github"
	"j-cicd/internal/pipeline"
	"j-cicd/internal/store"
)

// PullRequests reads and merges a repository's pull requests. The real one
// is gh (github.CLI); tests substitute a fake.
type PullRequests interface {
	View(ctx context.Context, number int) (github.PR, error)
	Merge(ctx context.Context, number int, method, headSHA string) error
	// DefaultBranch is the repository's default branch.
	DefaultBranch(ctx context.Context) (string, error)
}

// ErrRefused is a merge (or run) j-cicd would not start: a draft or closed
// PR, one aimed at another branch. Fix what the message names.
var ErrRefused = errors.New("refused")

// Merge stage names.
const (
	mergeStageTrial  = "trial"
	mergeStageGitHub = "github"
)

// Merge lands pull request number only if the project's steps pass on what
// the merge would produce. It fetches the PR's head and its base branch
// from the project's GitHub remote, merges them in a throwaway worktree
// (the "trial" stage), runs the steps the config committed there has, and
// then has GitHub merge the PR with method, provided neither side moved
// since: the base branch must still be at the commit tested against, and
// the PR's head at the commit tested (gh's --match-head-commit). The
// project directory, its checkout and local branches are never touched.
//
// Problems with the PR itself (closed, draft, from a fork, conflicting,
// aimed at a branch other than the one the project releases) are refused
// before a run is recorded; everything after is a run of kind merge.
func Merge(ctx context.Context, st *store.Store, t Target, number int, method string, opts Options) (store.Run, error) {
	if !github.ValidMethod(method) {
		return store.Run{}, fmt.Errorf("unknown merge method %q (merge, squash or rebase)", method)
	}
	m, err := setupMerge(ctx, t, number, opts)
	if m != nil && m.cleanup != nil {
		defer m.cleanup()
	}
	if err != nil {
		return store.Run{}, err
	}
	pr, remote, head, base, headRev := m.pr, m.remote, m.head, m.base, m.headRev

	what := fmt.Sprintf("merge of %q PR #%d (%s at %s) into %s/%s at %s", t.Name, number, pr.HeadRefName, headRev, remote, pr.BaseRefName, short(base))
	return record(ctx, st, store.Run{
		Project:  t.Name,
		Kind:     store.KindMerge,
		Dir:      m.dir,
		Config:   m.configPath,
		Revision: headRev,
		PR: &store.RunPR{Number: number, Title: pr.Title, URL: pr.URL, Base: pr.BaseRefName,
			BaseCommit: base, Head: head, Method: method},
	}, opts, what, func(env *runEnv) error {
		// Steps write build output into the checkout, and merges hold no
		// lock, so the checkout is unique to this run.
		snapDir := filepath.Join(st.Root(), "snapshots", fmt.Sprintf("%s-merge-%d-%d", t.Name, os.Getpid(), time.Now().UnixNano()))

		start := time.Now()
		env.onStage(pipeline.KindMerge, mergeStageTrial)
		prep, err := trialMerge(ctx, snapDir, m, env)
		if err == nil && len(prep.cfg.Steps) == 0 {
			// Merging "because nothing failed" would be merging untested.
			prep.cleanup()
			err = pipeline.NewStageError(pipeline.KindMerge, mergeStageTrial,
				fmt.Errorf("the merged config has no steps:, so nothing would be tested before merging PR #%d; nothing was merged", number))
		}
		trial := finishStage(env, start, err)
		if err != nil {
			return err
		}
		defer prep.cleanup()

		opts.StepsOnly = true
		err = execute(ctx, prep.dir, prep.cfg, headRev, opts, env)
		env.run.Stages = append([]store.RunStage{trial}, env.run.Stages...)
		if err != nil {
			return err
		}

		start = time.Now()
		env.onStage(pipeline.KindMerge, mergeStageGitHub)
		err = mergeOnGitHub(ctx, m.dir, remote, m.prs, pr, method, head, base, env)
		finishStage(env, start, err)
		return err
	})
}

// mergeSetup is a pull request looked up and fetched, ready to be merged
// and tested.
type mergeSetup struct {
	dir, configPath string
	// prefix is the project directory's path inside its repository.
	prefix string
	remote string
	prs    PullRequests
	pr     github.PR
	// wantBase is the branch PRs must merge into: the config's branch:, else
	// the repository's default branch.
	wantBase   string
	head, base string // full SHAs
	headRev    string // short
	cleanup    func() // deletes the fetched PR ref
}

// setupMerge looks the PR up, refuses one that shouldn't be merged, and
// fetches it and its base. On a refusal (ErrRefused) the returned setup
// holds whatever was learned before it, for a plan to show.
func setupMerge(ctx context.Context, t Target, number int, opts Options) (*mergeSetup, error) {
	dir, configPath, err := absPaths(t)
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(configPath, "")
	if err != nil {
		return nil, &ConfigError{Err: err}
	}
	prefix, err := git(ctx, dir, "rev-parse", "--show-prefix")
	if err != nil {
		return nil, fmt.Errorf("%w: merge needs a git repository, but %s is not in one", ErrRefused, dir)
	}
	m := &mergeSetup{dir: dir, configPath: configPath, prefix: strings.TrimSuffix(prefix, "/"), remote: mergeRemote(ctx, dir, cfg), prs: opts.GitHub}
	if m.prs == nil {
		url, err := git(ctx, dir, "remote", "get-url", m.remote)
		if err != nil {
			return m, fmt.Errorf("%w: merge needs the GitHub remote %q in %s: %v", ErrRefused, m.remote, dir, err)
		}
		repo, ok := github.RepoFromURL(url)
		if !ok {
			return m, fmt.Errorf("%w: remote %q (%s) is not on GitHub", ErrRefused, m.remote, url)
		}
		m.prs = github.CLI{Repo: repo, Dir: dir}
	}

	if m.pr, err = m.prs.View(ctx, number); err != nil {
		return m, err
	}
	if m.wantBase = cfg.Branch; m.wantBase == "" {
		if m.wantBase, err = m.prs.DefaultBranch(ctx); err != nil {
			return m, fmt.Errorf("finding the repository's default branch (or set branch: in the config): %w", err)
		}
	}
	if err := mergeable(m.pr, m.wantBase, cfg.Branch != ""); err != nil {
		return m, err
	}

	m.head, m.base, m.cleanup, err = fetchPR(ctx, dir, m.remote, m.pr)
	if err != nil {
		return m, err
	}
	m.headRev = short(m.head)
	return m, nil
}

// CheckMergeDeploy refuses `merge --deploy` for a project whose merge
// commit couldn't then be deployed, before the PR is merged: one without
// deploy: or branch:, or whose release branch is built from the local
// branch rather than fetched from the remote the PR merges on (the merge
// commit would not be in its history).
func CheckMergeDeploy(ctx context.Context, t Target) error {
	dir, configPath, err := absPaths(t)
	if err != nil {
		return err
	}
	cfg, err := config.Load(configPath, "")
	if err != nil {
		return &ConfigError{Err: err}
	}
	switch {
	case cfg.Deploy == nil:
		return fmt.Errorf("%w: --deploy: %s has no deploy: section", ErrRefused, t.Name)
	case cfg.Branch == "":
		return fmt.Errorf("%w: --deploy needs branch: in %s's config, so the merge commit is what gets built", ErrRefused, t.Name)
	}
	if releaseRemote(ctx, dir, cfg.Branch, cfg.Remote) == "" {
		remote := mergeRemote(ctx, dir, cfg)
		return fmt.Errorf("%w: --deploy: %s builds its local branch %s rather than fetching %s/%s, so the merge commit wouldn't be in what it deploys: set remote: %s in the config",
			ErrRefused, t.Name, cfg.Branch, remote, cfg.Branch, remote)
	}
	return nil
}

// mergeRemote is the remote PRs are merged on: config's remote:, else the
// one the release branch tracks, else origin.
func mergeRemote(ctx context.Context, dir string, cfg *config.Config) string {
	if cfg.Remote != "" && cfg.Remote != config.RemoteNone {
		return cfg.Remote
	}
	if cfg.Branch != "" {
		if r := releaseRemote(ctx, dir, cfg.Branch, ""); r != "" {
			return r
		}
	}
	return "origin"
}

// mergeable refuses a PR that can't or shouldn't be merged, before anything
// is fetched or run. wantBase is the branch PRs must merge into, and
// fromConfig whether that is the config's branch: (else the repository's
// default branch).
func mergeable(pr github.PR, wantBase string, fromConfig bool) error {
	switch {
	case pr.State == "MERGED":
		return fmt.Errorf("%w: PR #%d is already merged", ErrRefused, pr.Number)
	case pr.State != "OPEN":
		return fmt.Errorf("%w: PR #%d is %s, not open", ErrRefused, pr.Number, strings.ToLower(pr.State))
	case pr.IsDraft:
		return fmt.Errorf("%w: PR #%d is a draft: mark it ready for review first", ErrRefused, pr.Number)
	case pr.IsCrossRepository:
		// Its steps would run on this machine: someone else's code.
		from := "a fork"
		if owner := pr.ForkOwner(); owner != "" {
			from = owner + "'s fork"
		}
		return fmt.Errorf("%w: PR #%d comes from %s; merge runs a PR's steps on this machine, so it only merges branches of the repository itself", ErrRefused, pr.Number, from)
	case pr.BaseRefName != wantBase && fromConfig:
		return fmt.Errorf("%w: PR #%d merges into %s, but the project releases %s (branch: in the config)", ErrRefused, pr.Number, pr.BaseRefName, wantBase)
	case pr.BaseRefName != wantBase:
		return fmt.Errorf("%w: PR #%d merges into %s, not the default branch %s (set branch: in the config to release another)", ErrRefused, pr.Number, pr.BaseRefName, wantBase)
	case pr.Mergeable == "CONFLICTING":
		return fmt.Errorf("%w: PR #%d conflicts with %s: rebase or merge %s into it first", ErrRefused, pr.Number, pr.BaseRefName, pr.BaseRefName)
	case pr.HeadRefOid == "":
		return fmt.Errorf("PR #%d has no head commit", pr.Number)
	}
	return nil
}

// prRef is where a PR's fetched head is kept while it's being tested: out
// of the way of branches and remote-tracking refs, and deleted afterwards.
func prRef(number int) string { return fmt.Sprintf("refs/j-cicd/pull/%d", number) }

// fetchPR fetches the PR's base branch (as the usual remote-tracking ref)
// and its head, and returns both commits. The head must be the one GitHub
// reported, so a push in between can't swap in something else.
func fetchPR(ctx context.Context, dir, remote string, pr github.PR) (head, base string, cleanup func(), err error) {
	baseRef := "refs/remotes/" + remote + "/" + pr.BaseRefName
	if _, err := git(ctx, dir, "check-ref-format", baseRef); err != nil {
		return "", "", nil, fmt.Errorf("base branch %q with remote %q is not a valid ref name", pr.BaseRefName, remote)
	}
	headRef := prRef(pr.Number)
	fctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	if _, err := gitWith(fctx, dir, fetchEnv(ctx, dir), "fetch", "--quiet", "--no-tags", remote,
		"+refs/heads/"+pr.BaseRefName+":"+baseRef,
		fmt.Sprintf("+refs/pull/%d/head:%s", pr.Number, headRef)); err != nil {
		return "", "", nil, fmt.Errorf("fetching PR #%d and %s from %s: %w", pr.Number, pr.BaseRefName, remote, err)
	}
	cleanup = func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = git(ctx, dir, "update-ref", "-d", headRef)
	}
	if head, err = git(ctx, dir, "rev-parse", "--verify", "--quiet", headRef+"^{commit}"); err != nil {
		cleanup()
		return "", "", nil, fmt.Errorf("PR #%d's head wasn't fetched", pr.Number)
	}
	if head != pr.HeadRefOid {
		cleanup()
		return "", "", nil, fmt.Errorf("%w: PR #%d's head changed while it was being read (GitHub said %s, the fetch got %s): run the merge again", ErrRefused, pr.Number, short(pr.HeadRefOid), short(head))
	}
	if base, err = git(ctx, dir, "rev-parse", "--verify", "--quiet", baseRef+"^{commit}"); err != nil {
		cleanup()
		return "", "", nil, fmt.Errorf("%s/%s wasn't fetched", remote, pr.BaseRefName)
	}
	return head, base, cleanup, nil
}

// trialMerge checks the base out at snapDir, merges the PR's head into it
// there, and loads the config the merged tree has: what the PR would put on
// the base branch, ready for its steps to run.
func trialMerge(ctx context.Context, snapDir string, m *mergeSetup, env *runEnv) (*prepared, error) {
	baseName := m.remote + "/" + m.pr.BaseRefName
	env.log.Printf("merging PR #%d (%s at %s) into %s at %s in a clean checkout", m.pr.Number, m.pr.HeadRefName, m.headRev, baseName, short(m.base))
	snap, err := createSnapshot(ctx, snapDir, m.dir, &release{branch: baseName, commit: m.base, revision: short(m.base)})
	if err != nil {
		return nil, pipeline.NewStageError(pipeline.KindMerge, mergeStageTrial, err)
	}
	cleanup := func() {
		if err := snap.remove(); err != nil {
			env.warnf("couldn't remove snapshot %s: %v", snap.dir, err)
		}
	}
	// The merge commit only exists in this checkout, so whose name is on it
	// doesn't matter; setting one means a repo without user.name still works,
	// and it is never signed (a signing prompt would hang the run). The
	// repository's hooks don't run either: a commit-msg or pre-merge-commit
	// hook meant for people would fail or alter a merge nobody will push.
	msg := fmt.Sprintf("j-cicd trial merge of PR #%d into %s", m.pr.Number, m.pr.BaseRefName)
	if err := gitStream(ctx, snap.dir, env.out, "-c", "user.name=j-cicd", "-c", "user.email=j-cicd@localhost", "-c", "commit.gpgsign=false",
		"-c", "core.hooksPath="+os.DevNull, "merge", "--no-ff", "--no-edit", "--no-verify", "-m", msg, m.head); err != nil {
		cleanup()
		return nil, pipeline.NewStageError(pipeline.KindMerge, mergeStageTrial,
			fmt.Errorf("PR #%d doesn't merge cleanly into %s at %s (%v): rebase or merge %s into it first", m.pr.Number, baseName, short(m.base), err, m.pr.BaseRefName))
	}
	buildDir := filepath.Join(snap.dir, m.prefix)
	cfg, err := committedConfig(m.dir, m.configPath, buildDir, m.headRev)
	if err != nil {
		cleanup()
		return nil, err
	}
	return &prepared{dir: buildDir, cfg: cfg, cleanup: cleanup}, nil
}

// mergeOnGitHub merges the PR, provided the base branch hasn't moved since
// the trial merge was made on it (the PR's head is held by
// --match-head-commit), and confirms that GitHub actually merged it rather
// than queueing it.
func mergeOnGitHub(ctx context.Context, dir, remote string, prs PullRequests, pr github.PR, method, head, base string, env *runEnv) error {
	fail := func(err error) error { return pipeline.NewStageError(pipeline.KindMerge, mergeStageGitHub, err) }

	lctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	out, err := gitWith(lctx, dir, fetchEnv(ctx, dir), "ls-remote", "--exit-code", remote, "refs/heads/"+pr.BaseRefName)
	if err != nil {
		return fail(fmt.Errorf("reading %s/%s before merging: %w; nothing was merged", remote, pr.BaseRefName, err))
	}
	if now, _, _ := strings.Cut(out, "\t"); now != base {
		return fail(fmt.Errorf("%s/%s moved from %s to %s while PR #%d was being tested, so what passed isn't what would merge; nothing was merged: run the merge again",
			remote, pr.BaseRefName, short(base), short(now), pr.Number))
	}

	env.log.Printf("merging PR #%d on GitHub (%s, head %s)", pr.Number, method, short(head))
	if err := prs.Merge(ctx, pr.Number, method, head); err != nil {
		return fail(fmt.Errorf("GitHub refused to merge PR #%d: %w", pr.Number, err))
	}
	after, err := prs.View(ctx, pr.Number)
	if err != nil {
		return fail(fmt.Errorf("merged PR #%d, but couldn't read it back: %w", pr.Number, err))
	}
	if after.State != "MERGED" {
		return fail(fmt.Errorf("GitHub took the merge request for PR #%d but hasn't merged it (state %s): it may be waiting on required checks, auto-merge or a merge queue, which merge later without j-cicd's test of the then-current %s", pr.Number, after.State, pr.BaseRefName))
	}
	env.run.PR.Merged = true
	env.run.PR.MergeCommit = after.MergeCommitSHA()
	env.log.Printf("merged PR #%d into %s as %s", pr.Number, pr.BaseRefName, short(after.MergeCommitSHA()))
	return nil
}

// finishStage ends the stage onStage last began, which runs outside the
// pipeline, as failed (err) or passed, and returns it.
func finishStage(env *runEnv, start time.Time, err error) store.RunStage {
	n := len(env.run.Stages)
	if n == 0 {
		return store.RunStage{}
	}
	s := &env.run.Stages[n-1]
	s.Seconds = time.Since(start).Round(100 * time.Millisecond).Seconds()
	s.Status = pipeline.StageOK
	if err != nil {
		s.Status = pipeline.StageFailed
		var se *pipeline.StageError
		if errors.As(err, &se) {
			s.TimedOut = se.TimedOut
		}
	}
	return *s
}

// gitStream runs git in dir with its output sent to w (the run log), for a
// command whose output is worth keeping, like a merge's conflicts.
func gitStream(ctx context.Context, dir string, w io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	cmd.Stdout, cmd.Stderr = w, w
	cmd.WaitDelay = 5 * time.Second
	return cmd.Run()
}

// short is a commit's 12-character form, the one revisions use.
func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
