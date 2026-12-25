package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	cli "github.com/jackgraver/j-cli"
	"j-cicd/internal/protocol"
)

// withStdin runs fn with os.Stdin reading data.
func withStdin(t *testing.T, data []byte, fn func()) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = old }()
	fn()
}

func rollbackBundle(t *testing.T, project string) []byte {
	t.Helper()
	var buf bytes.Buffer
	req := &protocol.Request{Protocol: protocol.Version, RequestID: "run-1", Operation: protocol.OpRollback, Project: project}
	if err := protocol.WriteBundle(&buf, req, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// `request` prints exactly one Result on stdout, whatever happens, and
// exits with the status its outcome implies.
func TestRequestWritesOneResult(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "agent.yaml")
	body := "state_dir: " + filepath.Join(dir, "state") + `
projects:
  - name: st
    compose_file: /opt/st/compose.yml
    services:
      - {name: backend, image_var: BACKEND_IMAGE, repository: ghcr.io/o/be}
`
	if err := os.WriteFile(cfgPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		stdin   []byte
		config  string
		outcome protocol.Outcome
		id      string
		code    int
	}{
		// Nothing to roll back: the engine refuses it before touching anything.
		{"never deployed", rollbackBundle(t, "st"), cfgPath, protocol.OutcomeRefused, "run-1", cli.ExitUsage},
		{"unknown project", rollbackBundle(t, "nope"), cfgPath, protocol.OutcomeRefused, "run-1", cli.ExitUsage},
		{"not a bundle", []byte("garbage"), cfgPath, protocol.OutcomeRefused, "", cli.ExitUsage},
		{"no config", rollbackBundle(t, "st"), filepath.Join(dir, "nope.yaml"), protocol.OutcomeRefused, "run-1", cli.ExitConfig},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			var code int
			withStdin(t, tc.stdin, func() {
				app, err := newApp(&stdout, &stderr)
				if err != nil {
					t.Fatal(err)
				}
				code = cli.ExitCode(app.Dispatch([]string{"request", "--config", tc.config}))
			})
			if code != tc.code {
				t.Errorf("exit = %d, want %d (stderr %s)", code, tc.code, stderr.String())
			}
			if n := strings.Count(strings.TrimSpace(stdout.String()), "\n"); n != 0 {
				t.Errorf("stdout has %d lines, want one object:\n%s", n+1, stdout.String())
			}
			res, err := protocol.ParseResult(stdout.Bytes())
			if err != nil {
				t.Fatalf("stdout %q: %v", stdout.String(), err)
			}
			if res.Outcome != tc.outcome || res.RequestID != tc.id || res.Error == "" {
				t.Errorf("result = %+v", res)
			}
		})
	}
}
