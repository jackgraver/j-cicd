package manager

import (
	"context"
	"errors"
	"fmt"
	"os"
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
	DefaultBranch(ctx context.Context) (string, error)
}

// ErrRefused is a merge (or run) j-cicd would not start: a draft or closed
// PR, one aimed at another branch. Fix what the message names.
var ErrRefused = errors.New("refused")

const (
	mergeStageQueue  = "queue"
	mergeStageTrial  = "trial"
	mergeStageGitHub = "github"
)

// Merge lands pull request number only if the project's steps pass on what
// the merge would produce. It fetches the PR's head and its base branch
// from the project's GitHub remote, merges them in a throwaway worktree
// (the "trial" stage), runs the steps the config committed there has, and
// then has GitHub merge the PR with method, provided neither side moved
// since: the base branch must still be at the commit tested against, and
// the PR's head at the commit tested (gh's --match-head-commit). A base
// that moved is fetched and tested again, up to maxBaseRetries times. The
// project directory, its checkout and local branches are never touched.
// Merges of one project run one at a time (see waitForMergeTurn); a
// deploy after the merge isn't part of it. The steps of the projects in
// opts.With run on the same merge, after t's own.
//
// Problems with the PR itself (closed, draft, from a fork, conflicting,
// aimed at a branch other than the one the project releases) are refused
// before a run is recorded; everything after is a run of kind merge.
func Merge(ctx context.Context, st *store.Store, t Target, number int, method string, opts Options) (store.Run, error) {
	if !github.ValidMethod(method) {
		return store.Run{}, fmt.Errorf("unknown merge method %q (merge, squash or rebase)", method)
	}
	m, err := setupMerge(ctx, st, t, number, opts)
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
			BaseCommit: base, Head: head, Method: method, With: m.withNames()},
	}, opts, what, func(env *runEnv) error {
		for _, w := range m.warnings {
			env.warnf("%s", w)
		}
		unlock, err := waitForMergeTurn(ctx, st, t.Name, m, env)
		if err != nil {
			return err
		}
		defer unlock()
		for retries := 0; ; retries++ {
			err := tryMerge(ctx, st, t.Name, m, method, opts, env)
			var moved *baseMovedError
			if !errors.As(err, &moved) || retries == maxBaseRetries {
				return err
			}
			// A merge from outside the queue (another machine, the GitHub
			// UI) landed meanwhile; a conflict with it fails the retried
			// trial like any other.
			env.tracker.ClearFailure()
			env.log.Printf("testing PR #%d again on %s/%s at %s (retry %d of %d)", number, remote, pr.BaseRefName, short(moved.now), retries+1, maxBaseRetries)
			if err := fetchBase(ctx, m); err != nil {
				return err
			}
			env.run.PR.BaseCommit = m.base
		}
	})
}

// waitForMergeTurn takes the project's merge lock, waiting (as stage
// "merge queue") while another merge holds it, so merges made here land one
// at a time instead of each finding the base moved under it. A merge that
// waited fetches the base again: the one ahead of it has likely moved it.
func waitForMergeTurn(ctx context.Context, st *store.Store, project string, m *mergeSetup, env *runEnv) (unlock func(), err error) {
	holder := fmt.Sprintf("run %s (PR #%d)", env.run.ID, m.pr.Number)
	waited := false
	unlock, err = st.LockMerge(ctx, project, holder, func(other string, ahead int) {
		if !waited {
			env.tracker.Begin(pipeline.KindMerge, mergeStageQueue)
		}
		waited = true
		env.log.Print(mergeWaitLine(other, " of "+project, ahead))
		if env.progress != nil {
			fmt.Fprintln(env.progress, mergeWaitLine(other, "", ahead))
		}
	})
	if waited {
		env.tracker.End(err)
	}
	if err != nil {
		return nil, err
	}
	if waited {
		if err := fetchBase(ctx, m); err != nil {
			unlock()
			return nil, err
		}
		env.run.PR.BaseCommit = m.base
	}
	return unlock, nil
}

// mergeWaitLine says what a queued merge waits for: the lock's holder ("" if
// unknown), followed by of, and the ahead merges queued before this one.
func mergeWaitLine(holder, of string, ahead int) string {
	queued := fmt.Sprintf("%d merges", ahead)
	if ahead == 1 {
		queued = "1 merge"
	}
	switch {
	case ahead == 0 && holder == "":
		return fmt.Sprintf("waiting for another merge%s to finish", of)
	case ahead == 0:
		return fmt.Sprintf("waiting for %s%s to finish", holder, of)
	case holder == "":
		return fmt.Sprintf("waiting for %s%s queued ahead of this one", queued, of)
	default:
		return fmt.Sprintf("waiting for %s%s to finish, then %s queued ahead of this one", holder, of, queued)
	}
}

// maxBaseRetries is how many times a merge is tested again when its base
// branch moved while its steps ran.
const maxBaseRetries = 1

// tryMerge merges the PR into m.base in a throwaway checkout, runs the
// merged config's steps there, and, if they pass, merges the PR on GitHub.
// A base branch that moved meanwhile is a *baseMovedError.
func tryMerge(ctx context.Context, st *store.Store, project string, m *mergeSetup, method string, opts Options, env *runEnv) error {
	// Steps write build output into the checkout, so it is unique to this
	// run.
	snapDir := filepath.Join(st.Root(), "snapshots", fmt.Sprintf("%s-merge-%d-%d", project, os.Getpid(), time.Now().UnixNano()))

	env.tracker.Begin(pipeline.KindMerge, mergeStageTrial)
	prep, err := trialMerge(ctx, snapDir, m, env)
	if err == nil && len(prep.cfg.Steps) == 0 {
		// Merging "because nothing failed" would be merging untested.
		prep.cleanup()
		err = pipeline.NewStageError(pipeline.KindMerge, mergeStageTrial,
			fmt.Errorf("the merged config has no steps:, so nothing would be tested before merging PR #%d; nothing was merged", m.pr.Number))
	}
	var siblings []siblingRun
	if err == nil {
		if siblings, err = prepareSiblings(m, snapDir); err != nil {
			prep.cleanup()
			err = pipeline.NewStageError(pipeline.KindMerge, mergeStageTrial, fmt.Errorf("%w; nothing was merged", err))
		}
	}
	env.tracker.End(err)
	if err != nil {
		return err
	}
	defer prep.cleanup()

	opts.StepsOnly = true
	if err := execute(ctx, prep, opts, env); err != nil {
		return err
	}
	if err := runSiblings(ctx, siblings, snapDir, m.headRev, opts, env); err != nil {
		return err
	}

	env.tracker.Begin(pipeline.KindMerge, mergeStageGitHub)
	err = mergeOnGitHub(ctx, m.dir, m.remote, m.prs, m.pr, method, m.head, m.base, env)
	env.tracker.End(err)
	return err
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
	head, base string    // full SHAs
	headRev    string    // short
	cleanup    func()    // deletes the fetched PR ref
	with       []sibling // the other projects to test
	warnings   []string
}

func (m *mergeSetup) withNames() []string {
	var names []string
	for _, s := range m.with {
		names = append(names, s.Name)
	}
	return names
}

// setupMerge looks the PR up, refuses one that shouldn't be merged, and
// fetches it and its base. On a refusal (ErrRefused) the returned setup
// holds whatever was learned before it, for a plan to show.
func setupMerge(ctx context.Context, st *store.Store, t Target, number int, opts Options) (*mergeSetup, error) {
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

	if err := viewPushedPR(ctx, m, number, opts); err != nil {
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
	return m, setupSiblings(ctx, st, t, m, opts.With)
}

// Variables so tests don't wait.
var (
	headPollInterval = 2 * time.Second
	headWaitTimeout  = 30 * time.Second
)

// viewPushedPR reads the PR into m.pr, waiting for GitHub to catch up with a
// push to its branch: until then the PR's head, its refs/pull ref and whether
// it conflicts can all describe the commit before the push.
func viewPushedPR(ctx context.Context, m *mergeSetup, number int, opts Options) error {
	deadline := time.Now().Add(headWaitTimeout)
	for waited := false; ; waited = true {
		pr, err := m.prs.View(ctx, number)
		if err != nil {
			return err
		}
		m.pr = pr
		if pr.State != "OPEN" || pr.IsCrossRepository || pr.HeadRefOid == "" {
			return nil // refused by mergeable; a fork's branch isn't on this remote
		}
		pushed, err := remoteBranchCommit(ctx, m.dir, m.remote, pr.HeadRefName)
		if err != nil {
			return fmt.Errorf("reading PR #%d's branch: %w", number, err)
		}
		if pushed == pr.HeadRefOid {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("%w: GitHub still has PR #%d at %s, but its branch %s is at %s: run the merge again once the PR shows that commit",
				ErrRefused, number, short(pr.HeadRefOid), pr.HeadRefName, short(pushed))
		}
		if !waited {
			out := opts.Echo
			if out == nil {
				out = opts.Progress
			}
			if out != nil {
				fmt.Fprintf(out, "waiting for GitHub to update PR #%d from %s to %s, the commit pushed to %s\n", number, short(pr.HeadRefOid), short(pushed), pr.HeadRefName)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(headPollInterval):
		}
	}
}

func remoteBranchCommit(ctx context.Context, dir, remote, branch string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	out, err := gitWith(ctx, dir, fetchEnv(ctx, dir), "ls-remote", remote, "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	commit, _, _ := strings.Cut(out, "\t")
	if commit == "" {
		return "", fmt.Errorf("%s has no branch %s", remote, branch)
	}
	return commit, nil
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
// and its head, and returns both commits. The head comes from the PR's
// branch, since refs/pull/N/head can lag a push, and must be the one GitHub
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
		"+refs/heads/"+pr.HeadRefName+":"+headRef); err != nil {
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

// fetchBase fetches the PR's base branch again, after it moved, and makes
// its new commit m.base.
func fetchBase(ctx context.Context, m *mergeSetup) error {
	baseRef := "refs/remotes/" + m.remote + "/" + m.pr.BaseRefName
	fctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	if _, err := gitWith(fctx, m.dir, fetchEnv(ctx, m.dir), "fetch", "--quiet", "--no-tags", m.remote,
		"+refs/heads/"+m.pr.BaseRefName+":"+baseRef); err != nil {
		return fmt.Errorf("fetching %s from %s again: %w; nothing was merged", m.pr.BaseRefName, m.remote, err)
	}
	base, err := git(ctx, m.dir, "rev-parse", "--verify", "--quiet", baseRef+"^{commit}")
	if err != nil {
		return fmt.Errorf("%s/%s wasn't fetched; nothing was merged", m.remote, m.pr.BaseRefName)
	}
	m.base = base
	return nil
}

// baseMovedError is a base branch that moved from the commit a PR was
// tested on to now before it was merged.
type baseMovedError struct {
	remote, branch string
	pr             int
	was, now       string
}

func (e *baseMovedError) Error() string {
	return fmt.Sprintf("%s/%s moved from %s to %s while PR #%d was being tested, so what passed isn't what would merge; nothing was merged: run the merge again",
		e.remote, e.branch, short(e.was), short(e.now), e.pr)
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
	return &prepared{dir: buildDir, cfg: cfg, revision: m.headRev, fresh: true, cleanup: cleanup}, nil
}

// mergeOnGitHub merges the PR, provided the base branch hasn't moved since
// the trial merge was made on it (the PR's head is held by
// --match-head-commit), and confirms that GitHub actually merged it rather
// than queueing it.
func mergeOnGitHub(ctx context.Context, dir, remote string, prs PullRequests, pr github.PR, method, head, base string, env *runEnv) error {
	fail := func(err error) error { return pipeline.NewStageError(pipeline.KindMerge, mergeStageGitHub, err) }

	now, err := remoteBranchCommit(ctx, dir, remote, pr.BaseRefName)
	if err != nil {
		return fail(fmt.Errorf("reading %s/%s before merging: %w; nothing was merged", remote, pr.BaseRefName, err))
	}
	if now != base {
		return fail(&baseMovedError{remote: remote, branch: pr.BaseRefName, pr: pr.Number, was: base, now: now})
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
