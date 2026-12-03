package agent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The fixtures in testdata/v1 reproduce the v1 state files of the live
// projects (simple-track: images and a compose file; mini-bot: a files
// project whose first deploy adopted a hand-installed binary).

const (
	stB1 = "ghcr.io/jackgraver/st-backend@sha256:9a1f0c3e5b7d2a4c6e8f0a1b3c5d7e9f1a2b4c6d8e0f1a3b5c7d9e1f2a4b6c8d"
	stB2 = "ghcr.io/jackgraver/st-backend@sha256:c40f7e2a9b1d3c5e7f9a0b2c4d6e8f0a1b3c5d7e9f0a2b4c6d8e0f1a3b5c7d9e"
	stF1 = "ghcr.io/jackgraver/st-frontend@sha256:5e2b8d1f4a7c0e3b6d9f2a5c8e1b4d7f0a3c6e9b2d5f8a1c4e7b0d3f6a9c2e5b"
	stF0 = "ghcr.io/jackgraver/st-frontend@sha256:77aa11bb22cc33dd44ee55ff66007788990011aabbccddeeff00112233445566"
	stC2 = "sha256:3f2a9c1b0d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8"
	stC1 = "sha256:0d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c"
	mbV2 = "sha256:b1946ac92492d2347c6235b4d2611184c3f1f1a2b4c6d8e0f1a3b5c7d9e1f2a4"
	mbV1 = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

func mustTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// fixtureDir copies a v1 fixture into a fresh state dir as <project>.json.
func fixtureDir(t *testing.T, fixture, project string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "v1", fixture))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(statePath(dir, project), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func ptr(r Release) *Release { return &r }

func TestMigrateSimpleTrack(t *testing.T) {
	dir := fixtureDir(t, "simple-track.json", "simple-track")
	st, err := LoadState(dir, "simple-track")
	if err != nil {
		t.Fatal(err)
	}
	since := mustTime("2026-11-15T22:57:19Z")
	want := map[string]*Component{
		"backend": {
			Current:  &Release{Ref: stB2, Tag: "7fc0b4b12345", Since: since, Origin: OriginDeployed},
			Previous: &Release{Ref: stB1, Tag: "51d2a0e9c3f7", Origin: OriginDeployed},
		},
		"frontend": {
			Current:  &Release{Ref: stF1, Tag: "51d2a0e9c3f7", Since: mustTime("2026-11-12T18:03:44Z"), Origin: OriginDeployed},
			Previous: &Release{Ref: stF0, Tag: "2b9e61c0d4aa", Origin: OriginDeployed},
		},
		ComposeComponent: {
			Current:  &Release{Ref: stC2, Since: since, Origin: OriginDeployed},
			Previous: &Release{Ref: stC1},
		},
	}
	if !reflect.DeepEqual(st.Components, want) {
		t.Errorf("components:\n got %s\nwant %s", js(st.Components), js(want))
	}
	// What v1's rollback would have reverted: the backend (the latest
	// current_since) and the compose file deployed with it; the frontend
	// stays.
	wantChanges := []Change{
		{Component: "backend", From: &Release{Ref: stB1, Tag: "51d2a0e9c3f7"}, To: Release{Ref: stB2, Tag: "7fc0b4b12345"}},
		{Component: ComposeComponent, From: &Release{Ref: stC1}, To: Release{Ref: stC2}},
	}
	if st.LastChange == nil || !reflect.DeepEqual(st.LastChange.Changes, wantChanges) {
		t.Errorf("last_change = %s, want changes %s", js(st.LastChange), js(wantChanges))
	}
	if l := st.Last; l == nil || l.Outcome != OutcomeCommitted || !l.Migrated || !l.Finished.Equal(since) {
		t.Errorf("last = %s", js(st.Last))
	}
	if st.Journal != nil {
		t.Errorf("journal = %s, want none (v1 can't express one)", js(st.Journal))
	}
}

func TestMigrateWithoutCurrentSince(t *testing.T) {
	// v1 state from before current_since: since() falls back to the last
	// deploy, so the backend (deployed last) is what rollback reverts.
	dir := fixtureDir(t, "simple-track-no-since.json", "simple-track")
	st, err := LoadState(dir, "simple-track")
	if err != nil {
		t.Fatal(err)
	}
	if lc := st.LastChange; lc == nil || len(lc.Changes) != 1 || lc.Changes[0].Component != "backend" || lc.Changes[0].From.Ref != stB1 {
		t.Errorf("last_change = %s", js(lc))
	}
	if st.Components[ComposeComponent] != nil {
		t.Error("no compose: in v1 must mean no compose-file component")
	}
}

func TestMigrateMiniBot(t *testing.T) {
	dir := fixtureDir(t, "mini-bot.json", "mini-bot")
	st, err := LoadState(dir, "mini-bot")
	if err != nil {
		t.Fatal(err)
	}
	c := st.Components["mini-bot"]
	if c == nil || *c.Current != (Release{Ref: mbV2, Tag: "51d2a0e9c3f7", Since: mustTime("2026-11-19T20:11:02Z"), Origin: OriginDeployed}) {
		t.Fatalf("current = %s", js(c))
	}
	// The hand-installed binary adopted by the first deploy stays the
	// rollback target, now marked as adopted rather than tagged.
	if *c.Previous != (Release{Ref: mbV1, Origin: OriginAdopted}) {
		t.Errorf("previous = %s", js(c.Previous))
	}
	want := []Change{{Component: "mini-bot", From: &Release{Ref: mbV1}, To: Release{Ref: mbV2, Tag: "51d2a0e9c3f7"}}}
	if st.LastChange == nil || !reflect.DeepEqual(st.LastChange.Changes, want) {
		t.Errorf("last_change = %s", js(st.LastChange))
	}
}

func TestMigrateLastResult(t *testing.T) {
	// A failed deploy after the last good one: current/last_change keep
	// the good one, last reports the failure.
	dir := fixtureDir(t, "mini-bot-rolled-back.json", "mini-bot")
	st, err := LoadState(dir, "mini-bot")
	if err != nil {
		t.Fatal(err)
	}
	if l := st.Last; l == nil || l.Outcome != OutcomeRolledBack || !l.Finished.Equal(mustTime("2026-11-21T09:30:00Z")) || !l.Migrated {
		t.Errorf("last = %s", js(st.Last))
	}
	if st.LastChange.Changes[0].To.Ref != mbV2 {
		t.Errorf("last_change = %s", js(st.LastChange))
	}
	for result, want := range map[string]Outcome{
		"healthy": OutcomeCommitted, "failed, rollback failed": OutcomeRollbackFailed,
		"failed, no previous release to roll back to": OutcomeFailedInPlace,
		"pre_swap failed, nothing changed":            OutcomeAborted,
	} {
		v1 := &v1State{Services: map[string]*v1Service{"x": {Current: mbV2, LastDeploy: time.Now(), LastResult: result}}}
		if got := migrateV1(v1).Last.Outcome; got != want {
			t.Errorf("%q -> %s, want %s", result, got, want)
		}
	}
}

func TestMigratedStateIsWrittenAsV2KeepingV1(t *testing.T) {
	dir := fixtureDir(t, "simple-track.json", "simple-track")
	orig, _ := os.ReadFile(statePath(dir, "simple-track"))
	store := stateStore{dir: dir, fs: osFS{}}
	st, err := store.load("simple-track")
	if err != nil {
		t.Fatal(err)
	}
	// Reading writes nothing.
	if now, _ := os.ReadFile(statePath(dir, "simple-track")); string(now) != string(orig) {
		t.Fatal("loading rewrote the v1 file")
	}
	if err := store.save("simple-track", st); err != nil {
		t.Fatal(err)
	}
	if kept, err := os.ReadFile(statePath(dir, "simple-track") + ".v1"); err != nil || string(kept) != string(orig) {
		t.Errorf("v1 copy = %q, %v", kept, err)
	}
	data, _ := os.ReadFile(statePath(dir, "simple-track"))
	if !strings.Contains(string(data), `"version": 2`) {
		t.Errorf("written state isn't v2:\n%s", data)
	}
	again, err := store.load("simple-track")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again.Components, st.Components) || !reflect.DeepEqual(again.LastChange, st.LastChange) {
		t.Errorf("round trip changed the state:\n%s\n%s", js(st), js(again))
	}
	// A later write doesn't replace the v1 copy.
	if err := store.save("simple-track", again); err != nil {
		t.Fatal(err)
	}
	if kept, _ := os.ReadFile(statePath(dir, "simple-track") + ".v1"); string(kept) != string(orig) {
		t.Error("v1 copy was overwritten")
	}
}

func TestNewerStateIsRefused(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(statePath(dir, "p"), []byte(`{"version": 3, "components": {}}`), 0o600)
	if _, err := LoadState(dir, "p"); !errors.Is(err, errNewerState) {
		t.Errorf("err = %v, want errNewerState", err)
	}
	os.WriteFile(statePath(dir, "p"), []byte(`{"version": 2, "components"`), 0o600)
	if _, err := LoadState(dir, "p"); err == nil || !strings.Contains(err.Error(), "corrupt state file") {
		t.Errorf("err = %v, want corrupt", err)
	}
	if st, err := LoadState(dir, "never"); err != nil || len(st.Components) != 0 || st.Journal != nil {
		t.Errorf("never deployed: %v %v", st, err)
	}
}

func TestJournalRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store := stateStore{dir: dir, fs: osFS{}}
	st := newState()
	st.Journal = &Journal{RequestID: "r1", Operation: OpDeploy, Kind: KindImages, PID: 42, Phase: PhaseApplying,
		Changes:          []Change{{Component: "backend", From: ptr(Release{Ref: stB1}), To: Release{Ref: stB2, Tag: "c2"}}},
		PreSwapContainer: "st-pre-swap-1"}
	if err := store.save("p", st); err != nil {
		t.Fatal(err)
	}
	got, err := store.load("p")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Journal, st.Journal) {
		t.Errorf("journal = %s, want %s", js(got.Journal), js(st.Journal))
	}
	if info, err := os.Stat(statePath(dir, "p")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("state file mode: %v %v", info, err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("left temp files behind: %v", entries)
	}
}

func js(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
