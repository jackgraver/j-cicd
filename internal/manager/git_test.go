package manager

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const lockRefError = "error: cannot lock ref 'refs/remotes/origin/main': is at 641e6eeb but expected 2b4b3e32"

// fakeFetches puts a git on PATH whose first failures fetches fail with
// message. The returned function counts the fetches made.
func fakeFetches(t *testing.T, failures int, message string) func() int {
	t.Helper()
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	script := fmt.Sprintf(`#!/bin/sh
case " $* " in *" fetch "*) ;; *) exit 0 ;; esac
echo x >> '%s'
[ "$(wc -l < '%s')" -gt %d ] && exit 0
cat >&2 <<'EOF'
%s
EOF
exit 1
`, calls, calls, failures, message)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() int {
		out, err := os.ReadFile(calls)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Count(string(out), "\n")
	}
}

func TestFetchRetriesOnlyLockedRefs(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int
		message  string
		fetches  int
		wantErr  string
	}{
		{"lost one race", 1, lockRefError, 2, ""},
		{"ref stays locked", 100, lockRefError, fetchAttempts, "cannot lock ref"},
		{"another error", 100, "fatal: couldn't find remote ref refs/heads/main", 1, "couldn't find remote ref"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fetches := fakeFetches(t, tc.failures, tc.message)
			err := fetch(context.Background(), t.TempDir(), "origin", "+refs/heads/main:refs/remotes/origin/main")
			if tc.wantErr == "" && err != nil {
				t.Errorf("fetch: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("fetch error = %v, want %q", err, tc.wantErr)
			}
			if got := fetches(); got != tc.fetches {
				t.Errorf("git fetch ran %d times, want %d", got, tc.fetches)
			}
		})
	}
}

func TestFetchStopsRetryingWhenCancelled(t *testing.T) {
	fetches := fakeFetches(t, 100, lockRefError)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(fetchRetryPause/2, cancel)
	if err := fetch(ctx, t.TempDir(), "origin", "main"); err == nil {
		t.Error("cancelled fetch succeeded")
	}
	if got := fetches(); got >= fetchAttempts {
		t.Errorf("git fetch ran %d times after being cancelled", got)
	}
}
