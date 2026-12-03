package main

import (
	"os"
	"path/filepath"
	"testing"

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
		{"deploy bad compose", []string{"deploy", "--config", cfgPath, "st", ref, "--compose-b64", "not base64!"}, cli.ExitUsage},
		{"deploy empty compose", []string{"deploy", "--config", cfgPath, "st", ref, "--compose-b64", "="}, cli.ExitUsage},
		{"rollback without project", []string{"rollback", "--config", cfgPath}, cli.ExitUsage},
		{"rollback two projects", []string{"rollback", "--config", cfgPath, "st", "st"}, cli.ExitUsage},
		// Never deployed: refused before docker is ever invoked.
		{"rollback never deployed", []string{"rollback", "--config", cfgPath, "st"}, cli.ExitFailure},
		{"status", []string{"status", "--config", cfgPath}, cli.ExitOK},
		{"status flag after project", []string{"status", "st", "--config", cfgPath}, cli.ExitOK},
		{"status unknown project", []string{"status", "nope", "--config", cfgPath}, cli.ExitUsage},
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
	_, path, err := parseArgs("status", "", nil)
	if err != nil || path != "/from/env.yaml" {
		t.Errorf("path = %q, err = %v, want the env override", path, err)
	}
	_, path, _ = parseArgs("status", "", []string{"--config", "/flag.yaml"})
	if path != "/flag.yaml" {
		t.Errorf("path = %q, want --config to win over the env", path)
	}
}
