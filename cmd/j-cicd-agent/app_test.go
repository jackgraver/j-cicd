package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"j-cicd/internal/agent"
	"j-cicd/internal/cli"
)

func TestAppStartExitCodes(t *testing.T) {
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
	ref := "ghcr.io/o/be@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	cases := []struct {
		name string
		args []string
		want int
	}{
		{"no command", nil, cli.ExitUsage},
		{"unknown command", []string{"frobnicate"}, cli.ExitUsage},
		{"version", []string{"version"}, cli.ExitOK},
		{"deploy help", []string{"deploy", "-h"}, cli.ExitOK},
		{"deploy without refs", []string{"deploy", "st"}, cli.ExitUsage},
		{"deploy bad flag", []string{"deploy", "st", ref, "--nope"}, cli.ExitUsage},
		{"deploy missing config", []string{"deploy", "--config", filepath.Join(dir, "nope"), "st", ref}, cli.ExitConfig},
		// Rejected before docker is ever invoked.
		{"deploy tag", []string{"deploy", "--config", cfgPath, "st", "ghcr.io/o/be:latest"}, cli.ExitFailure},
		// The compose file and artifacts travel in a request bundle now.
		{"deploy --compose-b64 is gone", []string{"deploy", "--config", cfgPath, "st", ref, "--compose-b64", "eA=="}, cli.ExitUsage},
		{"deploy --artifacts-stdin is gone", []string{"deploy", "--config", cfgPath, "st", ref, "--artifacts-stdin"}, cli.ExitUsage},
		{"rollback without project", []string{"rollback", "--config", cfgPath}, cli.ExitUsage},
		{"rollback two projects", []string{"rollback", "--config", cfgPath, "st", "st"}, cli.ExitUsage},
		// Never deployed: refused before docker is ever invoked.
		{"rollback never deployed", []string{"rollback", "--config", cfgPath, "st"}, cli.ExitFailure},
		{"status", []string{"status", "--config", cfgPath}, cli.ExitOK},
		{"status flag after project", []string{"status", "st", "--config", cfgPath}, cli.ExitOK},
		{"status unknown project", []string{"status", "nope", "--config", cfgPath}, cli.ExitUsage},
		{"status two projects", []string{"status", "st", "st", "--config", cfgPath}, cli.ExitUsage},
		{"help", []string{"help"}, cli.ExitOK},
		{"version extra", []string{"version", "x"}, cli.ExitUsage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := appStart(tc.args); got != tc.want {
				t.Errorf("appStart(%q) = %d, want %d", tc.args, got, tc.want)
			}
		})
	}
}

func TestConfigFromEnvironment(t *testing.T) {
	t.Setenv(configEnv, "/from/env.yaml")
	if inv := parse(t, "status"); inv.configPath() != "/from/env.yaml" {
		t.Errorf("path = %q, want the env override", inv.configPath())
	}
	if inv := parse(t, "status", "--config", "/flag.yaml"); inv.configPath() != "/flag.yaml" {
		t.Errorf("path = %q, want --config to win over the env", inv.configPath())
	}
	t.Setenv(configEnv, "")
	if inv := parse(t, "status"); inv.configPath() != agent.DefaultConfigFile {
		t.Errorf("path = %q, want the default", inv.configPath())
	}
}

// parse parses an agent command line the way appStart does, without
// running it.
func parse(t *testing.T, args ...string) *invocation {
	t.Helper()
	app, err := newApp(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	_, inv, _, err := app.Parse(args)
	if err != nil {
		t.Fatal(err)
	}
	return inv
}

// Every command's flags bind (an unsupported option type fails here, not
// on the VPS), and every flag is in its -h, which goes to stdout.
func TestEveryCommandBindsItsFlags(t *testing.T) {
	var out bytes.Buffer
	app, err := newApp(&out, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range app.Table.Commands {
		flags, err := app.Flags(c)
		if err != nil {
			t.Errorf("%s: %v", c.Name, err)
			continue
		}
		out.Reset()
		if err := app.Dispatch([]string{c.Name, "-h"}); err != nil {
			t.Errorf("%s -h: %v", c.Name, err)
		}
		for _, f := range flags {
			if !strings.Contains(out.String(), f.Synopsis()) {
				t.Errorf("%s -h doesn't list %s:\n%s", c.Name, f.Synopsis(), out.String())
			}
		}
	}
	out.Reset()
	if err := app.Dispatch([]string{"help"}); err != nil || !strings.Contains(out.String(), "Deploy:\n  deploy <project>") {
		t.Errorf("help: %v\n%s", err, out.String())
	}
}

func TestUnknownCommandSuggests(t *testing.T) {
	app, err := newApp(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Dispatch([]string{"stauts"}); cli.ExitCode(err) != cli.ExitUsage || !strings.Contains(err.Error(), `did you mean "status"?`) {
		t.Errorf("err = %v", err)
	}
}
