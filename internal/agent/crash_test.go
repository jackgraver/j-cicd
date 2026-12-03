package agent

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// Fault injection (ADR 0001, section 7). The engine calls a hook at every
// crash point: after each journal write and after each Target call (and
// the fake target between the components it changes). Each scenario is
// first run with a counting hook to enumerate the points it reaches, then
// once per point with a hook that "crashes" there: it parks the goroutine
// forever, so no defer runs, as in a real crash. The test then plays the
// rebooted machine: a new Agent (and a fresh fake lock, the old one being
// held by the parked goroutine) on the same state dir and the same fake
// live system, which recovers, deploys or rolls back, after which the
// invariants I1-I8 are checked.

// machine is the state dir and live system that survive a crash.
type machine struct {
	cfg *Config
	ft  *fakeTarget
	// neverHealthy are releases that never pass a health check, so must
	// never be committed (I1).
	neverHealthy map[string]bool
}

func newMachine(t *testing.T) *machine {
	ft := newFakeTarget()
	ft.preSwap = true
	return &machine{cfg: testConfig(t), ft: ft, neverHealthy: map[string]bool{}}
}

// boot starts an agent on the machine, with point as its crash hook.
func (m *machine) boot(point func(string)) *Agent {
	a := New(m.cfg, Options{Runner: &fakeDocker{}, Logger: log.New(io.Discard, "", 0)})
	a.newTarget = func(*Project) Target { return m.ft }
	a.lock = (&fakeLocks{}).lock
	a.point = point
	m.ft.point = point
	return a
}

func (m *machine) state(t *testing.T) *State {
	t.Helper()
	st, err := LoadState(m.cfg.StateDir, "st")
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func (m *machine) broken(refs ...string) {
	for _, r := range refs {
		m.ft.broken[r] = true
		m.neverHealthy[r] = true
	}
}

// snapshot captures the machine (state file and live system), for
// replaying a crash during recovery from the same starting point.
func (m *machine) snapshot(t *testing.T) func() {
	t.Helper()
	data, err := os.ReadFile(statePath(m.cfg.StateDir, "st"))
	if err != nil {
		t.Fatal(err)
	}
	live := m.ft.liveCopy()
	return func() {
		if err := os.WriteFile(statePath(m.cfg.StateDir, "st"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		m.ft.mu.Lock()
		m.ft.live = Releases{}
		for k, v := range live {
			m.ft.live[k] = v
		}
		m.ft.mu.Unlock()
	}
}

// run runs op on a freshly booted agent, crashing at the n'th crash point
// (n < 1: never). It returns the points reached, and whether it crashed.
func (m *machine) run(op func(*Agent) *Result, n int) (points []string, res *Result, crashed bool) {
	crash := make(chan struct{})
	done := make(chan *Result, 1)
	hook := func(name string) {
		// Only ever called from the operation's goroutine.
		points = append(points, name)
		if len(points) == n {
			close(crash)
			select {} // the crash: nothing after this point runs, not even defers
		}
	}
	a := m.boot(hook)
	go func() { done <- op(a) }()
	select {
	case res = <-done:
		return points, res, false
	case <-crash:
		return points, nil, true
	}
}

type scenario struct {
	name  string
	setup func(m *machine)
	op    func(a *Agent) *Result
}

func setupZA(m *machine) {
	a := m.boot(nil)
	for _, ref := range []string{"z", "a"} {
		if res := fakeDeploy(a, "be="+ref, "fe=f"); !res.OK() {
			panic(js(res))
		}
	}
}

func scenarios() []scenario {
	deployB := func(a *Agent) *Result { return fakeDeploy(a, "be=b", "fe=f") }
	return []scenario{
		{"success", setupZA, deployB},
		{"unhealthy-rolled-back", func(m *machine) { setupZA(m); m.broken("b") }, deployB},
		{"rollback-fails", func(m *machine) { setupZA(m); m.broken("b"); m.ft.broken["a"] = true }, deployB},
		{"first-deploy-fails", func(m *machine) { m.broken("b") }, func(a *Agent) *Result { return fakeDeploy(a, "be=b") }},
		{"manual-rollback", setupZA, fakeRollback},
		{"partial", setupZA, func(a *Agent) *Result { return fakeDeploy(a, "be=b", "fe=g") }},
	}
}

// After each crash, the machine is rebooted and one of these runs.
var afterCrash = map[string]func(*Agent) *Result{
	"recover":  recoverOp,
	"deploy":   func(a *Agent) *Result { return fakeDeploy(a, "be=c", "fe=f") },
	"rollback": fakeRollback,
}

func TestCrashAtEveryPoint(t *testing.T) {
	reached := map[string]bool{}
	for _, sc := range scenarios() {
		m := newMachine(t)
		sc.setup(m)
		points, res, _ := m.run(sc.op, 0)
		for _, p := range points {
			reached[p] = true
		}
		t.Logf("%s: %d crash points, ends %s", sc.name, len(points), res.Outcome)
		for n := 1; n <= len(points); n++ {
			for _, variant := range []string{"recover", "deploy", "rollback"} {
				t.Run(fmt.Sprintf("%s/%02d-%s/%s", sc.name, n, points[n-1], variant), func(t *testing.T) {
					m := newMachine(t)
					sc.setup(m)
					if _, _, crashed := m.run(sc.op, n); !crashed {
						t.Fatal("didn't reach the crash point")
					}
					crashedAt := m.checkCrash(t)
					res := afterCrash[variant](m.boot(nil))
					m.checkInvariants(t, res)
					m.checkRecovery(t, sc.name, variant, crashedAt, res)
				})
			}
		}
	}
	// Every phase is reached by some scenario, so a new phase can't go
	// untested.
	for _, ph := range Phases {
		if !reached["after-write:"+string(ph)] {
			t.Errorf("no scenario reaches phase %s", ph)
		}
	}
}

// Scenario 7: crash at N, then crash during the recovery at every M.
func TestCrashDuringRecovery(t *testing.T) {
	for _, sc := range scenarios()[:3] {
		m := newMachine(t)
		sc.setup(m)
		points, _, _ := m.run(sc.op, 0)
		for n := 1; n <= len(points); n++ {
			m := newMachine(t)
			sc.setup(m)
			m.run(sc.op, n)
			if m.state(t).Journal == nil {
				continue // nothing to recover
			}
			restore := m.snapshot(t)
			recPoints, _, _ := m.run(recoverOp, 0)
			for k := 1; k <= len(recPoints); k++ {
				t.Run(fmt.Sprintf("%s/%02d-%s/%02d-%s", sc.name, n, points[n-1], k, recPoints[k-1]), func(t *testing.T) {
					restore()
					if _, _, crashed := m.run(recoverOp, k); !crashed {
						t.Fatal("recovery didn't reach the crash point")
					}
					m.checkCrash(t)
					res := recoverOp(m.boot(nil))
					m.checkInvariants(t, res)
				})
			}
		}
	}
}

// Storage faults (S1): every write of a deploy fails in turn, before or
// after its rename; whatever the deploy then does, a reboot recovers to a
// state that satisfies the invariants.
func TestWriteFailureAtEveryWrite(t *testing.T) {
	for _, sc := range scenarios()[:3] {
		m := newMachine(t)
		sc.setup(m)
		count := &faultFS{}
		a := m.boot(nil)
		a.fs = count
		sc.op(a)
		for k := 1; k <= count.n; k++ {
			for _, after := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/write%d/after-rename=%v", sc.name, k, after), func(t *testing.T) {
					m := newMachine(t)
					sc.setup(m)
					before := m.ft.liveCopy()
					a := m.boot(nil)
					a.fs = &faultFS{failAt: k, afterRename: after}
					res := sc.op(a)
					if res.Outcome == OutcomeAborted && refsOf(m.ft.liveCopy()) != refsOf(before) {
						t.Errorf("aborted, but the live system changed: %s -> %s", refsOf(before), refsOf(m.ft.liveCopy()))
					}
					m.checkCrash(t) // the state on disk is as good as a crash's
					m.checkInvariants(t, recoverOp(m.boot(nil)))
				})
			}
		}
	}
}

// checkCrash checks I3 at the moment of a crash: unless the journal says
// a change may be under way, what runs is what is committed. It returns
// the journal's phase ("" if none).
func (m *machine) checkCrash(t *testing.T) Phase {
	t.Helper()
	st := m.state(t)
	if j := st.Journal; j != nil {
		switch j.Phase {
		case PhaseApplying, PhaseHealthy, PhaseRollingBack, PhaseRollbackFailed:
			return j.Phase // live may differ from From
		}
	}
	m.checkLiveIsCommitted(t, st)
	if st.Journal == nil {
		return ""
	}
	return st.Journal.Phase
}

func (m *machine) checkLiveIsCommitted(t *testing.T, st *State) {
	t.Helper()
	live := m.ft.liveCopy()
	for name, r := range st.Committed() {
		if got, ok := live[name]; !ok || !got.same(r) {
			t.Errorf("I2/I3: %s runs %q, but the state says %q with no change in progress", name, got.Ref, r.Ref)
		}
	}
}

func (m *machine) checkInvariants(t *testing.T, res *Result) {
	t.Helper()
	st := m.state(t)
	// I5: once an operation is over, its journal is closed, unless its
	// rollback failed and it needs an operator.
	if j := st.Journal; j != nil && j.Phase != PhaseRollbackFailed {
		t.Errorf("I5: journal left open at %s after %s", j.Phase, js(res))
	}
	// I2: no open journal, so the state names what runs.
	if st.Journal == nil {
		m.checkLiveIsCommitted(t, st)
	}
	// I1: committed means verified; previous is a former current.
	for name, c := range st.Components {
		if c.Current != nil && m.neverHealthy[c.Current.Ref] {
			t.Errorf("I1: %s's current is %s, which never passed", name, c.Current.Ref)
		}
		if c.Previous != nil && m.neverHealthy[c.Previous.Ref] {
			t.Errorf("I1: %s's previous is %s, which never passed", name, c.Previous.Ref)
		}
	}
	// I6: everything committed state or the open journal names is stored.
	var refs []string
	for _, c := range st.Components {
		if c.Current != nil {
			refs = append(refs, c.Current.Ref)
		}
		if c.Previous != nil {
			refs = append(refs, c.Previous.Ref)
		}
	}
	if j := st.Journal; j != nil {
		for _, c := range j.Changes {
			refs = append(refs, c.To.Ref)
			if c.From != nil {
				refs = append(refs, c.From.Ref)
			}
		}
	}
	m.ft.mu.Lock()
	for _, r := range refs {
		if !m.ft.stored[r] {
			t.Errorf("I6: %s is referenced but not stored", r)
		}
	}
	m.ft.mu.Unlock()
	// I8: the Result is what was recorded.
	switch {
	case res.Outcome == OutcomeRefused || res.Outcome == OutcomeUncommitted:
	case res.Operation == OpRecover && res.Recovered == nil:
	case res.Operation == OpRecover || (res.Recovered != nil && st.Last.RequestID == res.Recovered.RequestID):
		if st.Last == nil || st.Last.Outcome != res.Recovered.Outcome {
			t.Errorf("I8: recovered %s, but last = %s", js(res.Recovered), js(st.Last))
		}
	default:
		if st.Last == nil || st.Last.RequestID != res.RequestID || st.Last.Outcome != res.Outcome {
			t.Errorf("I8: result %s, but last = %s", js(res), js(st.Last))
		}
	}
	// I7: recovering again changes nothing.
	before, _ := os.ReadFile(statePath(m.cfg.StateDir, "st"))
	liveBefore := refsOf(m.ft.liveCopy())
	again := recoverOp(m.boot(nil))
	after, _ := os.ReadFile(statePath(m.cfg.StateDir, "st"))
	if string(before) != string(after) || refsOf(m.ft.liveCopy()) != liveBefore {
		t.Errorf("I7: a second recover changed things (%s)", js(again))
	}
}

// checkRecovery checks the specific outcomes the ADR defines.
func (m *machine) checkRecovery(t *testing.T, scenario, variant string, crashedAt Phase, res *Result) {
	t.Helper()
	if variant == "recover" {
		rec := res.Recovered
		switch crashedAt {
		case PhaseApplying, PhaseRollingBack:
			// Never rolled forward: back on From.
			if rec == nil || (rec.Outcome != OutcomeRolledBack && rec.Outcome != OutcomeRollbackFailed && rec.Outcome != OutcomeFailedInPlace) {
				t.Errorf("recovery from %s = %s, want a revert", crashedAt, js(rec))
			}
		case PhaseHealthy:
			if rec == nil || rec.Outcome != OutcomeCommitted {
				t.Errorf("recovery from healthy (to still healthy) = %s, want committed", js(rec))
			}
		case PhaseReceived, PhaseStaged, PhasePreDeployed:
			if rec == nil || rec.Outcome != OutcomeAborted {
				t.Errorf("recovery from %s = %s, want aborted", crashedAt, js(rec))
			}
		}
	}
	// I4: a rollback after an interrupted deploy of B over A (Z before
	// it) lands on A whenever B may have touched the live system or was
	// committed, and on Z only if B never got that far.
	if scenario == "success" && variant == "rollback" {
		want := "z"
		switch {
		case crashedAt == PhaseApplying || crashedAt == PhaseHealthy || crashedAt == PhaseRollingBack:
			want = "a"
		case crashedAt == "" && m.state(t).LastChange.Changes[0].From.Ref == "b":
			want = "a" // B was committed, then rolled back
		}
		if got := m.ft.liveCopy()["be"].Ref; got != want {
			t.Errorf("I4: rollback after a crash at %q runs be=%s, want %s (%s)", crashedAt, got, want, js(res))
		}
	}
}

// Real crashes: the in-process model is checked against the real thing
// at a few points. The test binary re-runs itself as a helper that runs
// the deploy with the real flock and fsync, signals when it reaches the
// crash point, and is SIGKILLed; a fresh agent then recovers.
func TestRealCrash(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns processes")
	}
	for _, point := range []string{"after-write:applying", "between:Apply", "after-call:Apply", "after-write:healthy", "after-write:rolling_back"} {
		t.Run(point, func(t *testing.T) {
			dir := t.TempDir()
			live := filepath.Join(dir, "live.json")
			m := newMachine(t)
			m.cfg.StateDir = dir
			m.ft = loadFakeTarget(live)
			setupZA(m)
			broken := ""
			if point == "after-write:rolling_back" {
				broken = "b"
			}

			cmd := exec.Command(os.Args[0], "-test.run=^TestCrashHelperProcess$")
			cmd.Env = append(os.Environ(), "J_CICD_CRASH_HELPER=1", "J_CICD_CRASH_DIR="+dir, "J_CICD_CRASH_POINT="+point, "J_CICD_CRASH_BROKEN="+broken)
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			reached := make(chan bool, 1)
			go func() {
				sc := bufio.NewScanner(out)
				for sc.Scan() {
					if sc.Text() == "reached" {
						reached <- true
						return
					}
				}
				reached <- false
			}()
			select {
			case ok := <-reached:
				if !ok {
					cmd.Wait()
					t.Fatal("helper finished without reaching the point")
				}
			case <-time.After(30 * time.Second):
				cmd.Process.Kill()
				t.Fatal("helper timed out")
			}
			// While it's parked, the kernel lock is held.
			if held, err := lockHeld(filepath.Join(dir, "st.lock")); err != nil || !held {
				t.Errorf("lock held = %v, %v while the helper runs", held, err)
			}
			cmd.Process.Kill()
			cmd.Wait()

			m.ft = loadFakeTarget(live)
			if m.ft.broken["b"] = broken != ""; broken != "" {
				m.neverHealthy["b"] = true
			}
			crashedAt := m.checkCrash(t)
			a := New(m.cfg, Options{Runner: &fakeDocker{}, Logger: log.New(io.Discard, "", 0)})
			a.newTarget = func(*Project) Target { return m.ft }
			res := a.Do(context.Background(), Request{Operation: OpRecover, Project: "st"})
			if res.Recovered == nil {
				t.Fatalf("nothing recovered after a crash at %s: %s", point, js(res))
			}
			m.checkRecovery(t, "success", "recover", crashedAt, res)
			m.checkLiveIsCommitted(t, m.state(t))
		})
	}
}

// TestCrashHelperProcess is TestRealCrash's helper, not a test.
func TestCrashHelperProcess(t *testing.T) {
	if os.Getenv("J_CICD_CRASH_HELPER") == "" {
		t.Skip("helper process for TestRealCrash")
	}
	dir, point := os.Getenv("J_CICD_CRASH_DIR"), os.Getenv("J_CICD_CRASH_POINT")
	cfg := testConfig(t)
	cfg.StateDir = dir
	ft := loadFakeTarget(filepath.Join(dir, "live.json"))
	ft.preSwap = true
	if b := os.Getenv("J_CICD_CRASH_BROKEN"); b != "" {
		ft.broken[b] = true
	}
	a := New(cfg, Options{Runner: &fakeDocker{}, Logger: log.New(io.Discard, "", 0)})
	a.newTarget = func(*Project) Target { return ft }
	hook := func(name string) {
		if name == point {
			fmt.Println("reached")
			os.Stdout.Sync()
			time.Sleep(time.Hour)
		}
	}
	a.point, ft.point = hook, hook
	res := fakeDeploy(a, "be=b", "fe=g")
	fmt.Println("done", res.Outcome)
	os.Exit(0)
}
