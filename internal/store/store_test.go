package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func openTemp(t *testing.T) *Store {
	t.Helper()
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestProjectsRoundTrip(t *testing.T) {
	st := openTemp(t)
	dir := t.TempDir()

	if ps, err := st.Projects(); err != nil || len(ps) != 0 {
		t.Fatalf("fresh store: projects = %v, %v; want none", ps, err)
	}
	if _, err := st.AddProject(Project{Name: "zeta", Dir: dir}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddProject(Project{Name: "alpha", Dir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}

	ps, err := st.Projects()
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 2 || ps[0].Name != "alpha" || ps[1].Name != "zeta" {
		t.Fatalf("projects = %+v, want alpha then zeta", ps)
	}
	if p, ok, err := st.ProjectByDir(dir); err != nil || !ok || p.Name != "zeta" {
		t.Errorf("ProjectByDir = %+v, %v, %v; want zeta", p, ok, err)
	}

	if err := st.RemoveProject("zeta"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Project("zeta"); !errors.Is(err, ErrNotFound) {
		t.Errorf("removed project still found: %v", err)
	}
	if err := st.RemoveProject("zeta"); !errors.Is(err, ErrNotFound) {
		t.Errorf("removing twice: err = %v, want ErrNotFound", err)
	}
}

func TestAddProjectRejectsDuplicates(t *testing.T) {
	st := openTemp(t)
	dir := t.TempDir()
	if _, err := st.AddProject(Project{Name: "app", Dir: dir}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddProject(Project{Name: "app", Dir: t.TempDir()}); err == nil {
		t.Error("same name registered twice")
	}
	// Spelling out the default config is the same registration.
	if _, err := st.AddProject(Project{Name: "app2", Dir: dir, Config: filepath.Join(dir, ".cicd.yaml")}); err == nil {
		t.Error("same dir+config registered twice under different names")
	}
	// A different config in the same dir is a different pipeline.
	if _, err := st.AddProject(Project{Name: "app-staging", Dir: dir, Config: filepath.Join(dir, "staging.yaml")}); err != nil {
		t.Errorf("second config in the same dir rejected: %v", err)
	}
}

func TestValidName(t *testing.T) {
	for _, ok := range []string{"app", "my-app", "app_2", "a.b", "9lives"} {
		if err := ValidName(ok); err != nil {
			t.Errorf("ValidName(%q) = %v, want ok", ok, err)
		}
	}
	// Names have to be distinguishable from paths on the command line.
	for _, bad := range []string{"", ".", "..", ".hidden", "-flag", "a/b", "has space", `a\b`} {
		if err := ValidName(bad); err == nil {
			t.Errorf("ValidName(%q) succeeded, want an error", bad)
		}
	}
}

func TestRunLifecycle(t *testing.T) {
	st := openTemp(t)
	h, err := st.StartRun(Run{Project: "app", Dir: "/x", Push: true})
	if err != nil {
		t.Fatal(err)
	}
	if h.Run.ID == "" || h.Run.Status != StatusRunning || h.Run.PID != os.Getpid() {
		t.Fatalf("started run = %+v", h.Run)
	}
	if _, err := h.Log.WriteString("hello\n"); err != nil {
		t.Fatal(err)
	}

	got, err := st.GetRun(h.Run.ID)
	if err != nil || got.Status != StatusRunning {
		t.Fatalf("in-progress run read back as %+v, %v", got, err)
	}

	if err := h.Finish(StatusFailed, "step \"test\" failed"); err != nil {
		t.Fatal(err)
	}
	got, err = st.GetRun(h.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusFailed || got.Error == "" || got.FinishedAt.IsZero() || !got.Push {
		t.Errorf("finished run = %+v", got)
	}
	if data, _ := os.ReadFile(st.LogPath(h.Run.ID)); string(data) != "hello\n" {
		t.Errorf("log = %q", data)
	}
}

func TestGetRunRejectsPaths(t *testing.T) {
	st := openTemp(t)
	for _, id := range []string{"", ".", "..", "../projects.json", "a/b"} {
		if _, err := st.GetRun(id); !errors.Is(err, ErrNotFound) {
			t.Errorf("GetRun(%q) err = %v, want ErrNotFound", id, err)
		}
	}
}

// writeRun records a finished run directly, with a chosen start time, so
// ordering tests don't depend on the clock.
func writeRun(t *testing.T, st *Store, r Run) {
	t.Helper()
	if err := os.MkdirAll(st.runDir(r.ID), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(st.runPath(r.ID), r); err != nil {
		t.Fatal(err)
	}
}

func TestRunsNewestFirstAndFiltered(t *testing.T) {
	st := openTemp(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, project := range []string{"a", "b", "a", "b", "a"} {
		start := base.Add(time.Duration(i) * time.Minute)
		id, _ := newRunID(start)
		writeRun(t, st, Run{ID: id, Project: project, Status: StatusSuccess, StartedAt: start})
	}

	all, err := st.Runs("", 0)
	if err != nil || len(all) != 5 {
		t.Fatalf("Runs = %d runs, %v", len(all), err)
	}
	for i := 1; i < len(all); i++ {
		if all[i].StartedAt.After(all[i-1].StartedAt) {
			t.Fatalf("runs not newest-first: %v before %v", all[i-1].StartedAt, all[i].StartedAt)
		}
	}

	as, _ := st.Runs("a", 2)
	if len(as) != 2 || as[0].Project != "a" || !as[0].StartedAt.Equal(base.Add(4*time.Minute)) {
		t.Errorf("Runs(a, 2) = %+v", as)
	}

	last, _ := st.LastRuns()
	if !last["b"].StartedAt.Equal(base.Add(3 * time.Minute)) {
		t.Errorf("LastRuns[b] = %+v", last["b"])
	}
}

func TestDeadRunIsInterrupted(t *testing.T) {
	st := openTemp(t)
	// A PID far beyond any real pid_max: no such process.
	writeRun(t, st, Run{ID: "20260101-000000-aaaaaa", Project: "a", Status: StatusRunning, PID: 1 << 30, StartedAt: time.Now()})

	r, err := st.GetRun("20260101-000000-aaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != StatusInterrupted {
		t.Fatalf("status = %s, want interrupted", r.Status)
	}
	// And it's saved, not just reported.
	var onDisk Run
	if err := readJSON(st.runPath(r.ID), &onDisk); err != nil || onDisk.Status != StatusInterrupted {
		t.Errorf("on disk: %+v, %v", onDisk, err)
	}
}

func TestPruneKeepsNewestFinishedRuns(t *testing.T) {
	st := openTemp(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 5 {
		start := base.Add(time.Duration(i) * time.Minute)
		id, _ := newRunID(start)
		writeRun(t, st, Run{ID: id, Project: "a", Status: StatusSuccess, StartedAt: start})
	}
	other, _ := newRunID(base)
	writeRun(t, st, Run{ID: other, Project: "b", Status: StatusSuccess, StartedAt: base})

	if err := st.prune("a", 2); err != nil {
		t.Fatal(err)
	}
	as, _ := st.Runs("a", 0)
	if len(as) != 2 || !as[1].StartedAt.Equal(base.Add(3*time.Minute)) {
		t.Errorf("after prune: %+v", as)
	}
	if bs, _ := st.Runs("b", 0); len(bs) != 1 {
		t.Errorf("prune of a touched b: %+v", bs)
	}
}

func TestLockProjectIsExclusive(t *testing.T) {
	st := openTemp(t)
	unlock, err := st.LockProject("app")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.LockProject("app"); !errors.Is(err, ErrLocked) {
		t.Errorf("second lock: err = %v, want ErrLocked", err)
	}
	other, err := st.LockProject("other")
	if err != nil {
		t.Errorf("unrelated project blocked: %v", err)
	} else {
		other()
	}
	unlock()
	again, err := st.LockProject("app")
	if err != nil {
		t.Errorf("lock not released: %v", err)
	} else {
		again()
	}
}

// A second merge lock waits for the first, told who holds it, and gives
// up when its context ends.
func TestLockMergeWaitsForTheHolder(t *testing.T) {
	st := openTemp(t)
	shortMergePoll(t)

	unlock, err := st.LockMerge(context.Background(), "app", "run a (PR #1)", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	var told []mergeWait
	if _, err := st.LockMerge(ctx, "app", "run b (PR #2)", func(h string, n int) { told = append(told, mergeWait{h, n}) }); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the context's deadline", err)
	}
	if len(told) != 1 || told[0] != (mergeWait{"run a (PR #1)", 0}) {
		t.Errorf("waiting told %v, want the holder once", told)
	}
	other, err := st.LockMerge(context.Background(), "other", "run c", nil)
	if err != nil {
		t.Fatalf("unrelated project blocked: %v", err)
	}
	other()

	got := make(chan error)
	go func() {
		unlock, err := st.LockMerge(context.Background(), "app", "run b (PR #2)", nil)
		if err == nil {
			unlock()
		}
		got <- err
	}()
	time.Sleep(30 * time.Millisecond)
	unlock()
	select {
	case err := <-got:
		if err != nil {
			t.Errorf("after release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter didn't get the lock after it was released")
	}
}

func mergeTickets(t *testing.T, st *Store, project string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(st.Root(), "locks", project+".merge.queue"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func shortMergePoll(t *testing.T) {
	t.Helper()
	mergeLockPoll = 10 * time.Millisecond
	t.Cleanup(func() { mergeLockPoll = time.Second })
}

func within[T any](t *testing.T, c <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// mergeWaiter is a LockMerge running in the background. It stays in its
// waiting callback, so doesn't poll, until resume is closed.
type mergeWaiter struct {
	queued chan mergeWait
	resume chan struct{}
	got    chan error
	unlock func()
}

func startMergeWaiter(ctx context.Context, st *Store, holder string) *mergeWaiter {
	w := &mergeWaiter{queued: make(chan mergeWait, 10), resume: make(chan struct{}), got: make(chan error, 1)}
	go func() {
		unlock, err := st.LockMerge(ctx, "app", holder, func(h string, n int) {
			w.queued <- mergeWait{h, n}
			<-w.resume
		})
		w.unlock = unlock
		w.got <- err
	}()
	return w
}

// The first waiter is kept from polling when the lock is released, so the
// second would take it if only polling decided.
func TestLockMergeServesWaitersInOrder(t *testing.T) {
	st := openTemp(t)
	shortMergePoll(t)
	unlock, err := st.LockMerge(context.Background(), "app", "run a", nil)
	if err != nil {
		t.Fatal(err)
	}
	first := startMergeWaiter(context.Background(), st, "run b")
	within(t, first.queued, "the first waiter to queue")
	second := startMergeWaiter(context.Background(), st, "run c")
	within(t, second.queued, "the second waiter to queue")
	close(second.resume)

	unlock()
	select {
	case err := <-second.got:
		t.Fatalf("second waiter got past the first (err = %v)", err)
	case <-time.After(20 * mergeLockPoll):
	}
	close(first.resume)
	if err := within(t, first.got, "the first waiter's turn"); err != nil {
		t.Fatal(err)
	}
	first.unlock()
	if err := within(t, second.got, "the second waiter's turn"); err != nil {
		t.Fatal(err)
	}
	second.unlock()
	if left := mergeTickets(t, st, "app"); len(left) != 0 {
		t.Errorf("tickets left behind: %v", left)
	}
}

func TestLockMergeNewcomerDoesNotPassAWaiter(t *testing.T) {
	st := openTemp(t)
	shortMergePoll(t)
	unlock, err := st.LockMerge(context.Background(), "app", "run a", nil)
	if err != nil {
		t.Fatal(err)
	}
	first := startMergeWaiter(context.Background(), st, "run b")
	within(t, first.queued, "the waiter to queue")
	unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*mergeLockPoll)
	defer cancel()
	var told []mergeWait
	if _, err := st.LockMerge(ctx, "app", "run c", func(h string, n int) { told = append(told, mergeWait{h, n}) }); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("newcomer: err = %v, want the context's deadline", err)
	}
	if len(told) != 1 || told[0] != (mergeWait{"", 1}) {
		t.Errorf("newcomer told %v, want one call that doesn't name the finished run a", told)
	}
	close(first.resume)
	if err := within(t, first.got, "the waiter's turn"); err != nil {
		t.Fatal(err)
	}
	first.unlock()
}

func TestLockMergeSkipsACancelledWaiter(t *testing.T) {
	st := openTemp(t)
	shortMergePoll(t)
	unlock, err := st.LockMerge(context.Background(), "app", "run a", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := startMergeWaiter(ctx, st, "run b")
	within(t, first.queued, "the first waiter to queue")
	close(first.resume)
	second := startMergeWaiter(context.Background(), st, "run c")
	within(t, second.queued, "the second waiter to queue")

	cancel()
	if err := within(t, first.got, "the cancelled waiter to return"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled waiter: err = %v", err)
	}
	if left := mergeTickets(t, st, "app"); len(left) != 1 {
		t.Errorf("tickets = %v, want only the second waiter's", left)
	}
	unlock()
	close(second.resume)
	if err := within(t, second.got, "the second waiter's turn"); err != nil {
		t.Fatal(err)
	}
	second.unlock()
}

// A killed waiter leaves its ticket file, but not the lock on it.
func TestLockMergeSkipsADeadWaiter(t *testing.T) {
	st := openTemp(t)
	queue := filepath.Join(st.Root(), "locks", "app.merge.queue")
	if err := os.MkdirAll(queue, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(queue, "00000007"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	unlock, err := st.LockMerge(context.Background(), "app", "run a", func(string, int) {
		t.Error("waited for a dead waiter")
	})
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if left := mergeTickets(t, st, "app"); len(left) != 0 {
		t.Errorf("tickets left behind: %v", left)
	}
}

func (w *mergeWaiter) wantTold(t *testing.T, want mergeWait) {
	t.Helper()
	if got := within(t, w.queued, fmt.Sprintf("the report %v", want)); got != want {
		t.Fatalf("told %v, want %v", got, want)
	}
}

func (w *mergeWaiter) wantNothingTold(t *testing.T) {
	t.Helper()
	select {
	case got := <-w.queued:
		t.Fatalf("told %v, want nothing new", got)
	case <-time.After(10 * mergeLockPoll):
	}
}

func TestLockMergeReportsAChangedHolder(t *testing.T) {
	st := openTemp(t)
	shortMergePoll(t)
	unlock, err := st.LockMerge(context.Background(), "app", "run a", nil)
	if err != nil {
		t.Fatal(err)
	}
	next := startMergeWaiter(context.Background(), st, "run b")
	next.wantTold(t, mergeWait{"run a", 0})
	close(next.resume)
	last := startMergeWaiter(context.Background(), st, "run c")
	last.wantTold(t, mergeWait{"run a", 1})

	// last resumes only once the handover is complete, so sees all of it
	// in one poll.
	unlock()
	if err := within(t, next.got, "the next waiter's turn"); err != nil {
		t.Fatal(err)
	}
	close(last.resume)
	last.wantTold(t, mergeWait{"run b", 0})
	last.wantNothingTold(t)

	next.unlock()
	if err := within(t, last.got, "the last waiter's turn"); err != nil {
		t.Fatal(err)
	}
	last.unlock()
	if n := len(last.queued); n != 0 {
		t.Errorf("%d more reports after the last change", n)
	}
}

func TestLockMergeReportsPositionChanges(t *testing.T) {
	st := openTemp(t)
	shortMergePoll(t)
	unlock, err := st.LockMerge(context.Background(), "app", "run a", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	leaver := startMergeWaiter(ctx, st, "run b")
	leaver.wantTold(t, mergeWait{"run a", 0})
	close(leaver.resume)
	w := startMergeWaiter(context.Background(), st, "run c")
	w.wantTold(t, mergeWait{"run a", 1})
	close(w.resume)

	cancel()
	if err := within(t, leaver.got, "the cancelled waiter to return"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled waiter: err = %v", err)
	}
	w.wantTold(t, mergeWait{"run a", 0})
	unlock()
	if err := within(t, w.got, "the waiter's turn"); err != nil {
		t.Fatal(err)
	}
	w.unlock()
}

// Between two holders the label is empty for a moment, which isn't news.
func TestLockMergeDoesNotReportAnEmptyLabelInAHandover(t *testing.T) {
	st := openTemp(t)
	shortMergePoll(t)
	unlock, err := st.LockMerge(context.Background(), "app", "run a", nil)
	if err != nil {
		t.Fatal(err)
	}
	w := startMergeWaiter(context.Background(), st, "run c")
	w.wantTold(t, mergeWait{"run a", 0})
	close(w.resume)

	label := filepath.Join(st.Root(), "locks", "app.merge.lock")
	if err := os.Truncate(label, 0); err != nil {
		t.Fatal(err)
	}
	w.wantNothingTold(t)
	if err := os.WriteFile(label, []byte("run b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.wantTold(t, mergeWait{"run b", 0})
	unlock()
	if err := within(t, w.got, "the waiter's turn"); err != nil {
		t.Fatal(err)
	}
	w.unlock()
}

func TestLockMergeStuckQueueGuardHonoursContext(t *testing.T) {
	st := openTemp(t)
	locks := filepath.Join(st.Root(), "locks")
	if err := os.MkdirAll(locks, 0o755); err != nil {
		t.Fatal(err)
	}
	guard, err := os.Create(filepath.Join(locks, "app.merge.queue.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	if err := lockFile(guard); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := st.LockMerge(ctx, "app", "run a", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the context's deadline", err)
	}
}

// A record from before stages had a start time and a group loads, and is
// printed again without inventing either.
func TestOldRunStageHasNoStart(t *testing.T) {
	st := openTemp(t)
	const id = "20260101-000000-abcdef"
	if err := os.MkdirAll(st.runDir(id), 0o755); err != nil {
		t.Fatal(err)
	}
	old := `{"id":"` + id + `","project":"app","status":"success","started_at":"2026-01-01T00:00:00Z",
		"stages":[{"name":"test","kind":"step","status":"ok","seconds":1.5}]}`
	if err := os.WriteFile(st.runPath(id), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := st.GetRun(id)
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(r.Stages)
	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"name":"test","kind":"step","status":"ok","seconds":1.5}]`; string(out) != want {
		t.Errorf("stages = %s, want %s", out, want)
	}
}
