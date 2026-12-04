package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
)

// fakeTarget models the machine a project runs on: live is what runs,
// and Apply and Revert change it one component at a time, with a crash
// point between components, so a part-done apply can be tested too.
type fakeTarget struct {
	mu      sync.Mutex
	live    Releases
	broken  map[string]bool  // refs that fail Healthy
	fail    map[string]error // method name -> error it returns
	preSwap bool             // whether the plan runs pre_swap
	calls   []string
	stops   []string // pre_swap containers Abandon stopped
	kept    map[string][]Release
	stored  map[string]bool // releases in the agent's store (pulled, received)
	point   func(string)
	// persist, if set, is a file live is written to on every change, so
	// a fresh process can pick the machine up where a killed one left it.
	persist string
}

func newFakeTarget() *fakeTarget {
	return &fakeTarget{live: Releases{}, broken: map[string]bool{}, fail: map[string]error{}, stored: map[string]bool{}}
}

func (f *fakeTarget) record(call string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	return f.fail[call]
}

func (f *fakeTarget) called(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == call {
			n++
		}
	}
	return n
}

func (f *fakeTarget) liveCopy() Releases {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := Releases{}
	for k, v := range f.live {
		out[k] = v
	}
	return out
}

func (f *fakeTarget) set(name string, r Release) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.live[name] = r.bare()
	if f.persist != "" {
		data, _ := json.Marshal(f.live)
		if err := writeFileAtomic(f.persist, data, 0o600); err != nil {
			panic(err)
		}
	}
}

// loadFakeTarget is a fakeTarget whose live system persists in path.
func loadFakeTarget(path string) *fakeTarget {
	f := newFakeTarget()
	f.persist = path
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &f.live); err != nil {
			panic(err)
		}
	}
	return f
}

func (f *fakeTarget) Kind() Kind { return KindImages }

// Want reads req.Images as component=ref.
func (f *fakeTarget) Want(req *Request) (Releases, error) {
	want := Releases{}
	for _, s := range req.Images {
		name, ref, ok := strings.Cut(s, "=")
		if !ok {
			return nil, fmt.Errorf("bad fake ref %q", s)
		}
		want[name] = Release{Ref: ref, Tag: "t" + ref}
	}
	return want, nil
}

func (f *fakeTarget) Receive(*Request) error { return f.record("Receive") }

func (f *fakeTarget) Stage(_ context.Context, committed, want Releases) (Plan, error) {
	if err := f.record("Stage"); err != nil {
		return Plan{}, err
	}
	var p Plan
	for _, name := range sortedNames(want) {
		w := want[name]
		f.mu.Lock()
		f.stored[w.Ref] = true
		f.mu.Unlock()
		c := Change{Component: name, To: w}
		if cur, ok := committed[name]; ok {
			if cur.same(w) {
				continue
			}
			c.From = &cur
		}
		p.Changes = append(p.Changes, c)
	}
	return p, nil
}

func (f *fakeTarget) PreSwapName(p Plan) string {
	if f.preSwap {
		return "pre-swap-1"
	}
	return ""
}

func (f *fakeTarget) PreSwap(_ context.Context, p Plan, name string) error {
	if name == "" {
		return nil
	}
	return f.record("PreSwap")
}

func (f *fakeTarget) Apply(_ context.Context, p Plan) error {
	if err := f.record("Apply"); err != nil {
		return err
	}
	for i, c := range p.Changes {
		if i > 0 && f.point != nil {
			f.point("between:Apply")
		}
		f.set(c.Component, c.To)
	}
	return nil
}

func (f *fakeTarget) Healthy(_ context.Context, live Releases, names []string) error {
	if err := f.record("Healthy"); err != nil {
		return err
	}
	running := f.liveCopy()
	for _, n := range names {
		want := live[n]
		if got, ok := running[n]; !ok || !got.same(want) {
			return fmt.Errorf("%s runs %q, not %q", n, got.Ref, want.Ref)
		}
		if f.broken[want.Ref] {
			return fmt.Errorf("%s: %s is unhealthy", n, want.Ref)
		}
	}
	return nil
}

func (f *fakeTarget) Revert(_ context.Context, p Plan) error {
	if err := f.record("Revert"); err != nil {
		return err
	}
	for i, c := range p.Changes {
		if i > 0 && f.point != nil {
			f.point("between:Revert")
		}
		f.set(c.Component, *c.From)
	}
	return nil
}

func (f *fakeTarget) Abandon(_ context.Context, j *Journal) error {
	f.record("Abandon")
	if j.PreSwapContainer != "" {
		f.mu.Lock()
		f.stops = append(f.stops, j.PreSwapContainer)
		f.mu.Unlock()
	}
	return nil
}

func (f *fakeTarget) Prune(keep map[string][]Release) error {
	f.record("Prune")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kept = keep
	refs := map[string]bool{}
	for _, rs := range keep {
		for _, r := range rs {
			refs[r.Ref] = true
		}
	}
	for ref := range f.stored {
		if !refs[ref] {
			delete(f.stored, ref)
		}
	}
	return nil
}

// fakeLocks stands in for flock: a lock held by a parked (crashed)
// goroutine is dropped by giving the next "boot" a new fakeLocks.
type fakeLocks struct {
	mu   sync.Mutex
	held map[string]bool
}

func (l *fakeLocks) lock(ctx context.Context, path string, waiting func()) (func(), error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held == nil {
		l.held = map[string]bool{}
	}
	if l.held[path] {
		return nil, errors.New("fake lock already held")
	}
	l.held[path] = true
	return func() {
		l.mu.Lock()
		delete(l.held, path)
		l.mu.Unlock()
	}, nil
}

// faultFS fails the failAt'th WriteFile (1-based): before the rename
// (nothing written) or, with afterRename, after it (written, but the
// directory sync failed).
type faultFS struct {
	mu          sync.Mutex
	n, failAt   int
	afterRename bool
}

func (f *faultFS) ReadFile(path string) ([]byte, error) { return osFS{}.ReadFile(path) }

func (f *faultFS) WriteFile(path string, data []byte) error {
	f.mu.Lock()
	f.n++
	n := f.n
	f.mu.Unlock()
	if n != f.failAt {
		return osFS{}.WriteFile(path, data)
	}
	if f.afterRename {
		if err := (osFS{}).WriteFile(path, data); err != nil {
			return err
		}
		return errors.New("injected: directory sync failed")
	}
	return errors.New("injected: no space left on device")
}

// fakeAgent is an Agent on project "st" of testConfig driven by ft.
func fakeAgent(t *testing.T, ft *fakeTarget) *Agent {
	t.Helper()
	cfg := testConfig(t)
	a := New(cfg, Options{Runner: &fakeDocker{}, Logger: log.New(io.Discard, "", 0)})
	a.newTarget = func(*Project) Target { return ft }
	a.lock = (&fakeLocks{}).lock
	return a
}

func fakeDeploy(a *Agent, refs ...string) *Result {
	return a.Do(context.Background(), Request{Operation: OpDeploy, Project: "st", Images: refs})
}

func fakeRollback(a *Agent) *Result {
	return a.Do(context.Background(), Request{Operation: OpRollback, Project: "st"})
}

func mustState(t *testing.T, a *Agent) *State {
	t.Helper()
	st, err := LoadState(a.cfg.StateDir, "st")
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func refsOf(rs Releases) string {
	var parts []string
	for _, k := range sortedNames(rs) {
		parts = append(parts, k+"="+rs[k].Ref)
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}
