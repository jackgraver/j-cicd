package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"j-cicd/internal/store"
)

func TestRunLookupByProject(t *testing.T) {
	t.Setenv(store.HomeEnv, t.TempDir())
	st, err := openStore()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	mkdir := func(name string) string {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	register := func(p store.Project) {
		t.Helper()
		if _, err := st.AddProject(p); err != nil {
			t.Fatal(err)
		}
	}
	record := func(project, dir string) string {
		t.Helper()
		h, err := st.StartRun(store.Run{Project: project, Dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Finish(store.StatusSuccess, ""); err != nil {
			t.Fatal(err)
		}
		return h.Run.ID
	}

	app := mkdir("checkout")
	register(store.Project{Name: "app", Dir: app})
	register(store.Project{Name: "app-agent", Dir: app, Config: filepath.Join(app, "agent.yaml")})
	register(store.Project{Name: "idle", Dir: mkdir("idle-dir")})
	register(store.Project{Name: "other", Dir: mkdir("idle")})
	mkdir("elsewhere/app")
	mkdir("removed")
	worktree := mkdir("worktree")

	appRun := record("app", app)
	agentRun := record("app-agent", app)
	record("other", filepath.Join(root, "idle"))
	removedRun := record("removed", "/gone/removed")
	worktreeRun := record("worktree", worktree)
	if err := os.Remove(worktree); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, cwd, ref, want string
	}{
		{"current directory", app, ".", appRun},
		{"absolute path", root, app, appRun},
		{"relative path", root, "./checkout", appRun},
		{"bare directory name", root, "checkout", appRun},
		{"name", root, "app", appRun},
		{"second project of a shared directory", app, "app-agent", agentRun},
		{"removed project, despite a directory of that name", root, "removed", removedRun},
		{"deleted unregistered directory", root, worktree, worktreeRun},
		{"unrelated directory with a project's base name", root, "elsewhere/app", ""},
		{"registered name without runs, despite a directory of that name", root, "idle", ""},
		{"unknown name", root, "nope", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(tc.cwd)

			got, err := findRun(st, tc.ref)
			if (err != nil) != (tc.want == "") || got.ID != tc.want {
				t.Errorf("findRun(%q) = %q, %v; want %q", tc.ref, got.ID, err, tc.want)
			}

			out, _, err := dispatch(t, "history", tc.ref, "-o", "json")
			if err != nil {
				t.Fatal(err)
			}
			var runs []struct{ ID string }
			if err := json.Unmarshal([]byte(out), &runs); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			var ids []string
			for _, r := range runs {
				ids = append(ids, r.ID)
			}
			if tc.want == "" && len(ids) != 0 || tc.want != "" && (len(ids) != 1 || ids[0] != tc.want) {
				t.Errorf("history %q = %v; want %q", tc.ref, ids, tc.want)
			}
		})
	}

	if got, err := findRun(st, agentRun); err != nil || got.ID != agentRun {
		t.Errorf("by run id: %q, %v", got.ID, err)
	}
}
