package manager

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"j-cicd/internal/github"
	"j-cicd/internal/store"
)

// mergeWithLocalMain merges a PR with the project's checkout on main and
// origin's main ahead of it. prepare changes the checkout before the merge.
func mergeWithLocalMain(t *testing.T, prepare func(dir string)) (dir, origin, log string) {
	t.Helper()
	st, target, origin, _ := remoteRepo(t)
	gitT(t, target.Dir, "checkout", "-q", "-f", "main")
	write(t, target.ConfigPath, remoteConfig)
	pr := openPR(t, origin, 7, nil)
	pushToMain(t, origin, "landed.txt")
	prepare(target.Dir)

	run, err := Merge(context.Background(), st, target, 7, github.MethodMerge, Options{Runner: &prRunner{}, GitHub: &fakeGitHub{pr: pr}})
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != store.StatusSuccess || !run.PR.Merged {
		t.Errorf("run = %s, merged %v, want a successful merge", run.Status, run.PR.Merged)
	}
	data, err := os.ReadFile(st.LogPath(run.ID))
	if err != nil {
		t.Fatal(err)
	}
	return target.Dir, origin, string(data)
}

func TestMergeUpdatesLocalMain(t *testing.T) {
	dir, origin, _ := mergeWithLocalMain(t, func(dir string) {
		write(t, filepath.Join(dir, "released.txt"), "edited\n")
	})
	if got, want := gitT(t, dir, "rev-parse", "main"), gitT(t, origin, "rev-parse", "main"); got != want {
		t.Errorf("local main = %s, want origin's %s", got, want)
	}
	if _, err := os.Stat(filepath.Join(dir, "landed.txt")); err != nil {
		t.Errorf("checkout wasn't updated: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "released.txt")); string(got) != "edited\n" {
		t.Errorf("uncommitted edit is now %q", got)
	}
}

func TestMergeKeepsLocalMainItCannotFastForward(t *testing.T) {
	for name, prepare := range map[string]func(t *testing.T, dir string){
		"local commit": func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "mine.txt"), "mine\n")
			gitT(t, dir, "add", "mine.txt")
			gitT(t, dir, "commit", "-q", "-m", "not pushed")
		},
		"file in the way": func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "landed.txt"), "mine\n")
		},
		"conflicting edit with merge.autoStash on": func(t *testing.T, dir string) {
			gitT(t, dir, "config", "merge.autoStash", "true")
			write(t, filepath.Join(dir, "landed.txt"), "mine\n")
			gitT(t, dir, "add", "landed.txt")
		},
	} {
		t.Run(name, func(t *testing.T) {
			var before, status string
			dir, _, log := mergeWithLocalMain(t, func(dir string) {
				prepare(t, dir)
				before = gitT(t, dir, "rev-parse", "main")
				status = gitT(t, dir, "status", "--porcelain")
			})
			if got := gitT(t, dir, "rev-parse", "main"); got != before {
				t.Errorf("local main moved from %s to %s", before, got)
			}
			if got := gitT(t, dir, "status", "--porcelain"); got != status {
				t.Errorf("status = %q, want %q", got, status)
			}
			if !strings.Contains(log, "warning: PR #7 is merged, but local main wasn't updated") {
				t.Errorf("no warning in the log:\n%s", log)
			}
			if strings.Contains(log, "hint:") {
				t.Errorf("git's advice is in the log:\n%s", log)
			}
		})
	}
}
