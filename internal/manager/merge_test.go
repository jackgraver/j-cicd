package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"j-cicd/internal/github"
	"j-cicd/internal/pipeline"
	"j-cicd/internal/store"
)

const prConfig = "name: app\nbranch: main\nremote: origin\nsteps:\n  - name: test\n    run: make pr-test\n"

// fakeGitHub is one pull request: View reports it, Merge records the merge
// and marks it merged.
type fakeGitHub struct {
	pr       github.PR
	merges   []string // "method head" per Merge call
	mergeErr error
	// queued leaves the PR open after Merge, the way auto-merge does.
	queued bool
	// stale is what View reports the first staleViews times: GitHub not
	// having noticed a push yet.
	stale      github.PR
	staleViews int
}

func (f *fakeGitHub) View(ctx context.Context, number int) (github.PR, error) {
	if number != f.pr.Number {
		return github.PR{}, errors.New("no such PR")
	}
	if f.staleViews != 0 {
		f.staleViews--
		return f.stale, nil
	}
	return f.pr, nil
}

func quickHeadWait(t *testing.T, timeout time.Duration) {
	t.Helper()
	interval, wait := headPollInterval, headWaitTimeout
	headPollInterval, headWaitTimeout = time.Millisecond, timeout
	t.Cleanup(func() { headPollInterval, headWaitTimeout = interval, wait })
}

func (f *fakeGitHub) DefaultBranch(ctx context.Context) (string, error) { return "main", nil }

func (f *fakeGitHub) Merge(ctx context.Context, number int, method, headSHA string) error {
	f.merges = append(f.merges, method+" "+headSHA)
	if f.mergeErr != nil {
		return f.mergeErr
	}
	if !f.queued {
		f.pr.State = "MERGED"
		f.pr.MergeCommit = &struct {
			Oid string `json:"oid"`
		}{Oid: "1234567890abcdef1234567890abcdef12345678"}
	}
	return nil
}

// openPR pushes a branch to origin as pull request number (refs/pull/N/head,
// as GitHub keeps it), from main as it is on origin now, adding pr.txt and
// changing the config's step to "make pr-test". It returns the PR as gh
// would report it.
func openPR(t *testing.T, origin string, number int, files map[string]string) github.PR {
	t.Helper()
	other := filepath.Join(t.TempDir(), "pr")
	gitT(t, filepath.Dir(other), "clone", "-q", "-b", "main", origin, other)
	gitT(t, other, "checkout", "-q", "-b", "feature")
	write(t, filepath.Join(other, ".cicd.yaml"), prConfig)
	for name, content := range files {
		write(t, filepath.Join(other, name), content)
	}
	gitT(t, other, "add", ".")
	gitT(t, other, "commit", "-q", "-m", "PR work")
	gitT(t, other, "push", "-q", "origin", "feature", "HEAD:refs/pull/"+strconv.Itoa(number)+"/head")
	return github.PR{Number: number, Title: "PR work", State: "OPEN", Mergeable: "MERGEABLE",
		BaseRefName: "main", HeadRefName: "feature", HeadRefOid: gitT(t, other, "rev-parse", "HEAD")}
}

// pushToMain adds file to origin's main from a separate clone, touching
// nothing else (mergeOnOrigin also rewrites the config).
func pushToMain(t *testing.T, origin, file string) {
	t.Helper()
	other := filepath.Join(t.TempDir(), "main")
	gitT(t, filepath.Dir(other), "clone", "-q", "-b", "main", origin, other)
	write(t, filepath.Join(other, file), "on main\n")
	gitT(t, other, "add", ".")
	gitT(t, other, "commit", "-q", "-m", "main moves on")
	gitT(t, other, "push", "-q", "origin", "main")
}

// prRunner is a recordingRunner that calls before on each command and
// can fail them.
type prRunner struct {
	recordingRunner
	before func()
	err    error
}

func (r *prRunner) Run(ctx context.Context, dir, name string, args ...string) error {
	if r.before != nil {
		r.before()
	}
	_ = r.recordingRunner.Run(ctx, dir, name, args...)
	return r.err
}

func (r *prRunner) Output(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	return nil, r.Run(ctx, dir, name, args...)
}

func stageList(run store.Run) string {
	var s []string
	for _, st := range run.Stages {
		s = append(s, st.Kind+" "+st.Name+":"+st.Status)
	}
	return strings.Join(s, ", ")
}

// The steps run on the PR merged into origin's current main, with the
// merged config, and only then is the PR merged on GitHub, pinned to the
// tested head. Nothing local moves.
func TestMergeTestsTheMergeResultThenMerges(t *testing.T) {
	st, target, origin, mainRev := remoteRepo(t)
	pr := openPR(t, origin, 7, map[string]string{"pr.txt": "from the PR\n"})
	pushToMain(t, origin, "merged.txt") // main moves on after the PR branched
	gh := &fakeGitHub{pr: pr}
	rr := &prRunner{}

	run, err := Merge(context.Background(), st, target, 7, github.MethodSquash, Options{Runner: rr, GitHub: gh})
	if err != nil {
		t.Fatal(err)
	}
	step := rr.find(t, "sh -c make pr-test")
	files := strings.Join(step.files, " ")
	if !strings.Contains(files, "pr.txt") || !strings.Contains(files, "merged.txt") {
		t.Errorf("trial merge held %v, want the PR's files and origin main's", step.files)
	}
	if len(gh.merges) != 1 || gh.merges[0] != "squash "+pr.HeadRefOid {
		t.Errorf("merges = %v, want one squash of %s", gh.merges, pr.HeadRefOid)
	}
	if run.Kind != store.KindMerge || run.Status != store.StatusSuccess || run.PR == nil || !run.PR.Merged ||
		run.PR.MergeCommit == "" || run.PR.Head != pr.HeadRefOid || run.Revision != pr.HeadRefOid[:12] {
		t.Errorf("run = %+v pr %+v", run, run.PR)
	}
	if got, want := stageList(run), "merge trial:ok, step test:ok, merge github:ok"; got != want {
		t.Errorf("stages = %s, want %s", got, want)
	}
	if got := gitT(t, target.Dir, "rev-parse", "--short=12", "main"); got != mainRev {
		t.Errorf("local main moved to %s", got)
	}
	if out := gitT(t, target.Dir, "for-each-ref", "refs/j-cicd"); out != "" {
		t.Errorf("PR ref left behind: %s", out)
	}
	if entries, _ := os.ReadDir(filepath.Join(st.Root(), "snapshots")); len(entries) != 0 {
		t.Errorf("snapshot left behind: %v", entries)
	}
}

func TestMergeFailingStepsDontMerge(t *testing.T) {
	st, target, origin, _ := remoteRepo(t)
	gh := &fakeGitHub{pr: openPR(t, origin, 3, nil)}
	rr := &prRunner{err: errors.New("exit status 1")}

	run, err := Merge(context.Background(), st, target, 3, github.MethodMerge, Options{Runner: rr, GitHub: gh})
	if err == nil {
		t.Fatal("merge passed with failing steps")
	}
	if len(gh.merges) != 0 {
		t.Errorf("merged anyway: %v", gh.merges)
	}
	if run.Status != store.StatusFailed || run.PR.Merged || run.Failure == nil || run.Failure.Kind != pipeline.KindStep {
		t.Errorf("run = %+v failure %+v", run, run.Failure)
	}
	if got, want := stageList(run), "merge trial:ok, step test:failed"; got != want {
		t.Errorf("stages = %s, want %s", got, want)
	}
}

func TestMergeConflictFailsTrial(t *testing.T) {
	st, target, origin, _ := remoteRepo(t)
	gh := &fakeGitHub{pr: openPR(t, origin, 4, map[string]string{"merged.txt": "the PR's version\n"})}
	mergeOnOrigin(t, origin) // writes merged.txt differently on main
	rr := &prRunner{}

	run, err := Merge(context.Background(), st, target, 4, github.MethodMerge, Options{Runner: rr, GitHub: gh})
	if err == nil || !strings.Contains(err.Error(), "doesn't merge cleanly") {
		t.Fatalf("err = %v, want a conflict", err)
	}
	if len(rr.calls) != 0 || len(gh.merges) != 0 {
		t.Errorf("ran %v / merged %v after a conflict", rr.calls, gh.merges)
	}
	if run.Failure == nil || run.Failure.Kind != pipeline.KindMerge || run.Failure.Stage != "trial" {
		t.Errorf("failure = %+v", run.Failure)
	}
	if !strings.Contains(strings.Join(run.Failure.Tail, "\n"), "CONFLICT") {
		t.Errorf("tail doesn't show the conflict: %v", run.Failure.Tail)
	}
}

// If main moves while the steps run, what passed isn't what would merge:
// the PR is tested again on the new main, and merged if that passes.
func TestMergeRetriesWhenBaseMovedDuringTest(t *testing.T) {
	st, target, origin, _ := remoteRepo(t)
	gh := &fakeGitHub{pr: openPR(t, origin, 5, nil)}
	rr := &prRunner{}
	rr.before = func() {
		if len(rr.calls) == 0 {
			pushToMain(t, origin, "landed.txt")
		}
	}

	run, err := Merge(context.Background(), st, target, 5, github.MethodMerge, Options{Runner: rr, GitHub: gh})
	if err != nil {
		t.Fatal(err)
	}
	if len(rr.calls) != 2 || strings.Contains(strings.Join(rr.calls[0].files, " "), "landed.txt") ||
		!strings.Contains(strings.Join(rr.calls[1].files, " "), "landed.txt") {
		t.Errorf("steps ran %+v, want once without landed.txt and once on the main that has it", rr.calls)
	}
	if len(gh.merges) != 1 || !run.PR.Merged {
		t.Errorf("merges = %v, run.PR = %+v", gh.merges, run.PR)
	}
	if now := gitT(t, origin, "rev-parse", "main"); run.PR.BaseCommit != now {
		t.Errorf("base_commit = %s, want the main it was retested on, %s", run.PR.BaseCommit, now)
	}
	want := "merge trial:ok, step test:ok, merge github:failed, merge trial:ok, step test:ok, merge github:ok"
	if got := stageList(run); got != want {
		t.Errorf("stages = %s, want %s", got, want)
	}
	if run.Status != store.StatusSuccess || run.Failure != nil {
		t.Errorf("run = %s failure %+v", run.Status, run.Failure)
	}
}

// A base that keeps moving is retried only so often.
func TestMergeGivesUpWhenBaseKeepsMoving(t *testing.T) {
	st, target, origin, _ := remoteRepo(t)
	gh := &fakeGitHub{pr: openPR(t, origin, 5, nil)}
	rr := &prRunner{}
	rr.before = func() { pushToMain(t, origin, "landed"+strconv.Itoa(len(rr.calls))+".txt") }

	run, err := Merge(context.Background(), st, target, 5, github.MethodMerge, Options{Runner: rr, GitHub: gh})
	if err == nil || !strings.Contains(err.Error(), "moved") {
		t.Fatalf("err = %v, want base moved", err)
	}
	if len(rr.calls) != 1+maxBaseRetries || len(gh.merges) != 0 {
		t.Errorf("ran steps %d times / merged %v", len(rr.calls), gh.merges)
	}
	if run.Failure == nil || run.Failure.Kind != pipeline.KindMerge || run.Failure.Stage != "github" {
		t.Errorf("failure = %+v", run.Failure)
	}
}

// The new base conflicting with the PR fails the retried trial, as a
// conflict at the start would, and its tail shows the conflict.
func TestMergeRetryConflictFailsTrial(t *testing.T) {
	st, target, origin, _ := remoteRepo(t)
	gh := &fakeGitHub{pr: openPR(t, origin, 5, map[string]string{"merged.txt": "the PR's version\n"})}
	rr := &prRunner{}
	rr.before = func() {
		if len(rr.calls) == 0 {
			mergeOnOrigin(t, origin) // writes merged.txt differently on main
		}
	}

	run, err := Merge(context.Background(), st, target, 5, github.MethodMerge, Options{Runner: rr, GitHub: gh})
	if err == nil || !strings.Contains(err.Error(), "doesn't merge cleanly") {
		t.Fatalf("err = %v, want a conflict", err)
	}
	if len(rr.calls) != 1 || len(gh.merges) != 0 {
		t.Errorf("ran %v / merged %v", rr.calls, gh.merges)
	}
	if run.Failure == nil || run.Failure.Stage != "trial" || !strings.Contains(strings.Join(run.Failure.Tail, "\n"), "CONFLICT") {
		t.Errorf("failure = %+v", run.Failure)
	}
}

func TestMergeQueuedIsNotMerged(t *testing.T) {
	st, target, origin, _ := remoteRepo(t)
	gh := &fakeGitHub{pr: openPR(t, origin, 6, nil), queued: true}
	run, err := Merge(context.Background(), st, target, 6, github.MethodMerge, Options{Runner: &prRunner{}, GitHub: gh})
	if err == nil || !strings.Contains(err.Error(), "hasn't merged") {
		t.Fatalf("err = %v, want not merged", err)
	}
	if run.PR.Merged {
		t.Error("recorded as merged")
	}
}

// Right after a push GitHub still describes the PR as it was before: the old
// head (in refs/pull too) and its conflicts. The merge waits for the pushed
// commit and tests that.
func TestMergeWaitsForGitHubToSeeAPush(t *testing.T) {
	quickHeadWait(t, time.Minute)
	st, target, origin, _ := remoteRepo(t)
	stale := openPR(t, origin, 5, map[string]string{"pr.txt": "x\n"})
	stale.Mergeable = "CONFLICTING"

	other := filepath.Join(t.TempDir(), "push")
	gitT(t, filepath.Dir(other), "clone", "-q", "-b", "feature", origin, other)
	write(t, filepath.Join(other, "fixed.txt"), "x\n")
	gitT(t, other, "add", ".")
	gitT(t, other, "commit", "-q", "-m", "resolve conflict")
	gitT(t, other, "push", "-q", "origin", "feature") // refs/pull/5/head stays behind
	pr := stale
	pr.Mergeable, pr.HeadRefOid = "UNKNOWN", gitT(t, other, "rev-parse", "HEAD")

	gh := &fakeGitHub{pr: pr, stale: stale, staleViews: 2}
	rr := &prRunner{}
	var progress strings.Builder
	run, err := Merge(context.Background(), st, target, 5, github.MethodMerge, Options{Runner: rr, GitHub: gh, Progress: &progress})
	if err != nil {
		t.Fatal(err)
	}
	if files := strings.Join(rr.find(t, "sh -c make pr-test").files, " "); !strings.Contains(files, "fixed.txt") {
		t.Errorf("tested %s, want the pushed commit's files", files)
	}
	if run.PR.Head != pr.HeadRefOid || len(gh.merges) != 1 || gh.merges[0] != "merge "+pr.HeadRefOid {
		t.Errorf("head = %s, merges = %v, want %s", run.PR.Head, gh.merges, pr.HeadRefOid)
	}
	if n := strings.Count(progress.String(), "waiting for GitHub to update PR #5"); n != 1 {
		t.Errorf("said it was waiting %d times, want once:\n%s", n, progress.String())
	}
}

func TestMergeRefusals(t *testing.T) {
	quickHeadWait(t, 0)
	st, target, origin, _ := remoteRepo(t)
	base := openPR(t, origin, 2, nil)
	for name, tc := range map[string]struct {
		edit func(*github.PR)
		want string
	}{
		"draft":       {func(p *github.PR) { p.IsDraft = true }, "draft"},
		"closed":      {func(p *github.PR) { p.State = "CLOSED" }, "closed"},
		"merged":      {func(p *github.PR) { p.State = "MERGED" }, "already merged"},
		"other base":  {func(p *github.PR) { p.BaseRefName = "develop" }, "merges into develop"},
		"conflicting": {func(p *github.PR) { p.Mergeable = "CONFLICTING" }, "conflicts"},
		"fork":        {func(p *github.PR) { p.IsCrossRepository = true }, "comes from a fork"},
		"head behind": {func(p *github.PR) { p.HeadRefOid = strings.Repeat("a", 40) }, "GitHub still has PR #2 at aaaaaaaaaaaa"},
	} {
		t.Run(name, func(t *testing.T) {
			pr := base
			tc.edit(&pr)
			gh := &fakeGitHub{pr: pr}
			run, err := Merge(context.Background(), st, target, 2, github.MethodMerge, Options{Runner: &prRunner{}, GitHub: gh})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if run.ID != "" || len(gh.merges) != 0 {
				t.Errorf("recorded %q / merged %v", run.ID, gh.merges)
			}
			if !errors.Is(err, ErrRefused) {
				t.Errorf("err isn't ErrRefused: %v", err)
			}
		})
	}
}

// Without branch: a PR must merge into the repository's default branch.
func TestMergeWithoutBranchNeedsDefaultBranch(t *testing.T) {
	st, target, origin, _ := remoteRepo(t)
	write(t, target.ConfigPath, "name: app\nsteps:\n  - name: test\n    run: make test\n")
	pr := openPR(t, origin, 8, nil)
	pr.BaseRefName = "develop"
	_, err := Merge(context.Background(), st, target, 8, github.MethodMerge, Options{Runner: &prRunner{}, GitHub: &fakeGitHub{pr: pr}})
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "not the default branch main") {
		t.Fatalf("err = %v, want refused for a non-default base", err)
	}
}

func TestPlanMergeShowsMergedStepsAndRunsNothing(t *testing.T) {
	_, target, origin, _ := remoteRepo(t)
	pr := openPR(t, origin, 9, map[string]string{"pr.txt": "x\n"})
	pushToMain(t, origin, "merged.txt")
	gh := &fakeGitHub{pr: pr}

	plan, err := PlanMerge(context.Background(), target, 9, github.MethodMerge, true, Options{GitHub: gh})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Problems) != 0 || !plan.MergesCleanly || plan.Head != pr.HeadRefOid || plan.BaseCommit == "" {
		t.Errorf("plan = %+v", plan)
	}
	if len(plan.Steps) != 1 || plan.Steps[0].Run != "make pr-test" {
		t.Errorf("steps = %+v, want the merged config's", plan.Steps)
	}
	if len(gh.merges) != 0 {
		t.Errorf("a plan merged: %v", gh.merges)
	}
	if out := gitT(t, target.Dir, "for-each-ref", "refs/j-cicd"); out != "" {
		t.Errorf("PR ref left behind: %s", out)
	}
	if d := plan.Describe(); !strings.Contains(d, "step 1:  test: make pr-test") || !strings.Contains(d, "deploy:") {
		t.Errorf("describe:\n%s", d)
	}
}

func TestPlanMergeReportsProblems(t *testing.T) {
	_, target, origin, _ := remoteRepo(t)
	pr := openPR(t, origin, 4, map[string]string{"merged.txt": "the PR's version\n"})
	mergeOnOrigin(t, origin)

	plan, err := PlanMerge(context.Background(), target, 4, github.MethodMerge, false, Options{GitHub: &fakeGitHub{pr: pr}})
	if err != nil {
		t.Fatal(err)
	}
	if plan.MergesCleanly || len(plan.Problems) != 1 || !strings.Contains(plan.Problems[0], "doesn't merge cleanly") {
		t.Errorf("plan = %+v, want a conflict problem", plan)
	}

	pr.IsDraft = true
	plan, err = PlanMerge(context.Background(), target, 4, github.MethodMerge, false, Options{GitHub: &fakeGitHub{pr: pr}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Problems) != 1 || !strings.Contains(plan.Problems[0], "draft") || strings.HasPrefix(plan.Problems[0], "refused") || plan.Title == "" {
		t.Errorf("plan = %+v, want a draft problem with the PR's details", plan)
	}
}

// A merged config with no steps would "pass" without testing anything, so
// the PR isn't merged.
func TestMergeWithoutStepsDoesntMerge(t *testing.T) {
	st, target, origin, _ := remoteRepo(t)
	gh := &fakeGitHub{pr: openPR(t, origin, 4, map[string]string{
		".cicd.yaml": "name: app\nbranch: main\nremote: origin\nimages: [{repository: example.com/app}]\n"})}

	run, err := Merge(context.Background(), st, target, 4, github.MethodMerge, Options{Runner: &prRunner{}, GitHub: gh})
	if err == nil || !strings.Contains(err.Error(), "no steps") {
		t.Fatalf("err = %v, want a refusal naming the missing steps", err)
	}
	if len(gh.merges) != 0 {
		t.Errorf("merged untested: %v", gh.merges)
	}
	if got, want := stageList(run), "merge trial:failed"; got != want {
		t.Errorf("stages = %s, want %s", got, want)
	}
}

// The repository's own hooks (here a commit-msg hook that rejects every
// message) don't run on the trial merge.
func TestMergeTrialIgnoresRepoHooks(t *testing.T) {
	st, target, origin, _ := remoteRepo(t)
	hooks := gitT(t, target.Dir, "rev-parse", "--path-format=absolute", "--git-path", "hooks")
	for _, h := range []string{"commit-msg", "pre-merge-commit", "post-merge"} {
		write(t, filepath.Join(hooks, h), "#!/bin/sh\nexit 1\n")
		if err := os.Chmod(filepath.Join(hooks, h), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gh := &fakeGitHub{pr: openPR(t, origin, 5, nil)}

	if _, err := Merge(context.Background(), st, target, 5, github.MethodMerge, Options{Runner: &prRunner{}, GitHub: gh}); err != nil {
		t.Fatal(err)
	}
	if len(gh.merges) != 1 {
		t.Errorf("merges = %v, want one", gh.merges)
	}
}

// --deploy is refused up front when the merge commit couldn't be deployed
// afterwards: a release built from the local branch never sees it.
func TestCheckMergeDeploy(t *testing.T) {
	_, target, _, _ := remoteRepo(t)
	withDeploy := "deploy:\n  host: vps\nimages: [{repository: example.com/app}]\n"

	write(t, target.ConfigPath, remoteConfig)
	if err := CheckMergeDeploy(context.Background(), target); err == nil || !strings.Contains(err.Error(), "no deploy:") {
		t.Errorf("without deploy: err = %v", err)
	}
	write(t, target.ConfigPath, remoteConfig+withDeploy)
	if err := CheckMergeDeploy(context.Background(), target); err != nil {
		t.Errorf("fetching origin/main: %v", err)
	}
	write(t, target.ConfigPath, strings.Replace(remoteConfig, "remote: origin", "remote: none", 1)+withDeploy)
	if err := CheckMergeDeploy(context.Background(), target); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "local branch") {
		t.Errorf("remote: none: err = %v", err)
	}
}

// waitForStage waits until project's newest run has stage ("kind name")
// running.
func waitForStage(t *testing.T, st *store.Store, project, stage string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if runs, _ := st.Runs(project, 1); len(runs) == 1 && strings.Contains(stageList(runs[0]), stage+":running") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no run reached stage %s", stage)
}

// A merge waits while another holds the project's merge lock, then tests on
// the base that merge left, without a retry.
func TestMergeWaitsForTheMergeAhead(t *testing.T) {
	st, target, origin, _ := remoteRepo(t)
	gh := &fakeGitHub{pr: openPR(t, origin, 5, nil)}
	rr := &prRunner{}
	ahead, err := st.LockMerge(context.Background(), target.Name, "run ahead (PR #4)", nil)
	if err != nil {
		t.Fatal(err)
	}

	type result struct {
		run store.Run
		err error
	}
	done := make(chan result)
	go func() {
		run, err := Merge(context.Background(), st, target, 5, github.MethodMerge, Options{Runner: rr, GitHub: gh})
		done <- result{run, err}
	}()
	waitForStage(t, st, target.Name, "merge queue")
	pushToMain(t, origin, "landed.txt") // the merge ahead lands
	ahead()

	res := <-done
	if res.err != nil {
		t.Fatal(res.err)
	}
	if want := "merge queue:ok, merge trial:ok, step test:ok, merge github:ok"; stageList(res.run) != want {
		t.Errorf("stages = %s, want %s", stageList(res.run), want)
	}
	if len(rr.calls) != 1 || !strings.Contains(strings.Join(rr.calls[0].files, " "), "landed.txt") {
		t.Errorf("steps ran %+v, want once, on the main that has landed.txt", rr.calls)
	}
	if now := gitT(t, origin, "rev-parse", "main"); res.run.PR.BaseCommit != now || !res.run.PR.Merged {
		t.Errorf("pr = %+v, want merged on %s", res.run.PR, now)
	}
	log, _ := os.ReadFile(filepath.Join(st.Root(), "runs", res.run.ID, "output.log"))
	if !strings.Contains(string(log), "waiting for run ahead (PR #4)") {
		t.Errorf("log doesn't name the merge it waited for:\n%s", log)
	}
}

// waitForLog waits until the output of project's newest run contains want.
func waitForLog(t *testing.T, st *store.Store, project, want string) {
	t.Helper()
	var log []byte
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if runs, _ := st.Runs(project, 1); len(runs) == 1 {
			log, _ = os.ReadFile(filepath.Join(st.Root(), "runs", runs[0].ID, "output.log"))
			if strings.Contains(string(log), want) {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("log never said %q:\n%s", want, log)
}

// Each merge that holds the lock while another waits is named in that one's
// log, all within one stage.
func TestMergeNamesEachMergeAhead(t *testing.T) {
	st, target, origin, _ := remoteRepo(t)
	gh := &fakeGitHub{pr: openPR(t, origin, 5, nil)}
	releaseFirst, err := st.LockMerge(context.Background(), target.Name, "run first (PR #3)", nil)
	if err != nil {
		t.Fatal(err)
	}
	queued := make(chan struct{}, 10)
	second := make(chan func(), 1)
	go func() {
		unlock, err := st.LockMerge(context.Background(), target.Name, "run second (PR #4)", func(string, int) { queued <- struct{}{} })
		if err != nil {
			t.Error(err)
		}
		second <- unlock
	}()
	<-queued

	type result struct {
		run store.Run
		err error
	}
	done := make(chan result)
	go func() {
		run, err := Merge(context.Background(), st, target, 5, github.MethodMerge, Options{Runner: &prRunner{}, GitHub: gh})
		done <- result{run, err}
	}()
	waitForLog(t, st, target.Name, "waiting for run first (PR #3) of "+target.Name+" to finish, then 1 merge queued ahead of this one\n")
	releaseFirst()
	releaseSecond := <-second
	if releaseSecond == nil {
		t.FailNow()
	}
	waitForLog(t, st, target.Name, "waiting for run second (PR #4) of "+target.Name+" to finish")
	pushToMain(t, origin, "landed.txt")
	releaseSecond()

	res := <-done
	if res.err != nil {
		t.Fatal(res.err)
	}
	if want := "merge queue:ok, merge trial:ok, step test:ok, merge github:ok"; stageList(res.run) != want {
		t.Errorf("stages = %s, want %s", stageList(res.run), want)
	}
	if now := gitT(t, origin, "rev-parse", "main"); res.run.PR.BaseCommit != now {
		t.Errorf("base = %s, want %s, as the second merge left it", res.run.PR.BaseCommit, now)
	}
}

func TestMergeWaitLine(t *testing.T) {
	for _, tt := range []struct {
		holder string
		ahead  int
		want   string
	}{
		{"run a (PR #1)", 0, "waiting for run a (PR #1) of app to finish"},
		{"run a (PR #1)", 1, "waiting for run a (PR #1) of app to finish, then 1 merge queued ahead of this one"},
		{"run a (PR #1)", 2, "waiting for run a (PR #1) of app to finish, then 2 merges queued ahead of this one"},
		{"", 0, "waiting for another merge of app to finish"},
		{"", 1, "waiting for 1 merge of app queued ahead of this one"},
	} {
		if got := mergeWaitLine(tt.holder, " of app", tt.ahead); got != tt.want {
			t.Errorf("%q, %d ahead: %q, want %q", tt.holder, tt.ahead, got, tt.want)
		}
	}
}

// Cancelling a merge while it waits records it cancelled, with nothing run.
func TestMergeCancelledWhileQueued(t *testing.T) {
	st, target, origin, _ := remoteRepo(t)
	gh := &fakeGitHub{pr: openPR(t, origin, 5, nil)}
	rr := &prRunner{}
	ahead, err := st.LockMerge(context.Background(), target.Name, "run ahead (PR #4)", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ahead()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan store.Run)
	go func() {
		run, _ := Merge(ctx, st, target, 5, github.MethodMerge, Options{Runner: rr, GitHub: gh})
		done <- run
	}()
	waitForStage(t, st, target.Name, "merge queue")
	cancel()

	run := <-done
	if run.Status != store.StatusCancelled || len(rr.calls) != 0 || len(gh.merges) != 0 {
		t.Errorf("run %s, steps %d, merges %v: want cancelled with nothing run", run.Status, len(rr.calls), gh.merges)
	}
}
