//go:build unix

package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestStatusShowsAnUnfinishedDeploy(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeConfig(t, dir)
	a := "ghcr.io/o/be@sha256:" + strings.Repeat("a", 64)
	b := "ghcr.io/o/be@sha256:" + strings.Repeat("b", 64)
	state := `{"version": 2,
	  "components": {"backend": {"current": {"ref": "` + a + `", "tag": "ca", "since": "2026-12-01T10:00:00Z", "origin": "deployed"}}},
	  "journal": {"request_id": "rq-1", "operation": "deploy", "kind": "images", "pid": 4242, "started": "2026-12-03T10:00:00Z", "phase": "applying",
	    "changes": [{"component": "backend", "from": {"ref": "` + a + `", "tag": "ca"}, "to": {"ref": "` + b + `", "tag": "cb"}}]}}`
	if err := os.WriteFile(filepath.Join(dir, "state", "st.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	status := func() string {
		var out bytes.Buffer
		app, err := newApp(&out, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if err := app.Dispatch([]string{"status", "--config", cfgPath}); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	out := status()
	for _, want := range []string{
		"st: deploy rq-1 INTERRUPTED at applying (pid 4242",
		"will be rolled back",
		"backend: ca (sha256:aaaaaaaaaaaa) -> cb (sha256:bbbbbbbbbbbb)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status doesn't say %q:\n%s", want, out)
		}
	}

	// With the deploy lock held, it's in progress, not interrupted.
	f, err := os.OpenFile(filepath.Join(dir, "state", "st.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if out := status(); !strings.Contains(out, "st: deploy rq-1 IN PROGRESS at applying (pid 4242") {
		t.Errorf("status with the lock held:\n%s", out)
	}
	// status never writes: still the same file, not recovered.
	if data, _ := os.ReadFile(filepath.Join(dir, "state", "st.json")); string(data) != state {
		t.Error("status changed the state file")
	}
}
