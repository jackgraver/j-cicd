package main

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"path/filepath"
	"testing"

	"j-cicd/internal/cli"
)

func TestParseRunArgs(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want parsedRun
	}{
		{
			name: "no arguments",
			args: nil,
			want: parsedRun{targetArgs{".", filepath.Join(".", ".cicd.yaml")}, runOpts{}},
		},
		{
			name: "project dir only",
			args: []string{"/proj"},
			want: parsedRun{targetArgs{"/proj", filepath.Join("/proj", ".cicd.yaml")}, runOpts{}},
		},
		{
			// The documented order, and the one that used to push anyway.
			name: "flag after project dir",
			args: []string{"/proj", "--no-push"},
			want: parsedRun{targetArgs{"/proj", filepath.Join("/proj", ".cicd.yaml")}, runOpts{NoPush: true}},
		},
		{
			name: "flag before project dir",
			args: []string{"--no-push", "/proj"},
			want: parsedRun{targetArgs{"/proj", filepath.Join("/proj", ".cicd.yaml")}, runOpts{NoPush: true}},
		},
		{
			name: "single dash flag after project dir",
			args: []string{"/proj", "-no-push"},
			want: parsedRun{targetArgs{"/proj", filepath.Join("/proj", ".cicd.yaml")}, runOpts{NoPush: true}},
		},
		{
			name: "config after project dir",
			args: []string{"/proj", "--config", "/elsewhere/pipeline.yaml"},
			want: parsedRun{targetArgs{"/proj", "/elsewhere/pipeline.yaml"}, runOpts{}},
		},
		{
			// --config alone means "run that project", not "run the cwd
			// with another project's config".
			name: "config without project dir",
			args: []string{"--config", "/other/.cicd.yaml"},
			want: parsedRun{targetArgs{"/other", "/other/.cicd.yaml"}, runOpts{}},
		},
		{
			name: "both flags after project dir",
			args: []string{"/proj", "--config", "/proj/ci.yaml", "--no-push"},
			want: parsedRun{targetArgs{"/proj", "/proj/ci.yaml"}, runOpts{NoPush: true}},
		},
		{
			name: "flags on both sides",
			args: []string{"--no-push", "/proj", "--config=/proj/ci.yaml"},
			want: parsedRun{targetArgs{"/proj", "/proj/ci.yaml"}, runOpts{NoPush: true}},
		},
		{
			name: "deploy-dirty",
			args: []string{"--deploy-dirty", "/proj"},
			want: parsedRun{targetArgs{"/proj", filepath.Join("/proj", ".cicd.yaml")}, runOpts{DeployDirty: true}},
		},
		{
			name: "commit",
			args: []string{"--commit", "617b4aa", "/proj"},
			want: parsedRun{targetArgs{"/proj", filepath.Join("/proj", ".cicd.yaml")}, runOpts{Commit: "617b4aa"}},
		},
		{
			name: "no-deploy after project dir",
			args: []string{"/proj", "--no-deploy"},
			want: parsedRun{targetArgs{"/proj", filepath.Join("/proj", ".cicd.yaml")}, runOpts{NoDeploy: true}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseRunArgs(tc.args...)
			if err != nil {
				t.Fatalf("run %q: %v", tc.args, err)
			}
			if got != tc.want {
				t.Errorf("run %q = %+v, want %+v", tc.args, got, tc.want)
			}
		})
	}
}

func TestParseRunArgsErrors(t *testing.T) {
	cases := map[string][]string{
		"unknown flag":       {"/proj", "--nopush"},
		"extra positional":   {"/proj", "/other"},
		"missing flag value": {"/proj", "--config"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			// Silently ignoring these is exactly how --no-push used to
			// fail open, so they have to be errors.
			if _, err := parseRunArgs(args...); cli.ExitCode(err) != cli.ExitUsage {
				t.Errorf("run %q: err = %v, want a usage error", args, err)
			}
		})
	}
}

func TestParseRunArgsHelp(t *testing.T) {
	if _, err := parseRunArgs("-h"); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("err = %v, want flag.ErrHelp", err)
	}
}

func TestParseInitArgs(t *testing.T) {
	cases := []struct {
		name string
		args []string
		dir  string
		want initOpts
	}{
		{"no arguments", nil, "", initOpts{}},
		{"project dir only", []string{"/proj"}, "/proj", initOpts{}},
		{"force after project dir", []string{"/proj", "--force"}, "/proj", initOpts{Force: true}},
		{"force before project dir", []string{"--force", "/proj"}, "/proj", initOpts{Force: true}},
		{"name after project dir", []string{"/proj", "--name", "demo"}, "/proj", initOpts{Name: "demo"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inv, opts, err := parse(append([]string{"init"}, tc.args...)...)
			if err != nil {
				t.Fatalf("init %q: %v", tc.args, err)
			}
			if got := *opts.(*initOpts); got != tc.want || inv.firstArg() != tc.dir {
				t.Errorf("init %q = %+v in %q, want %+v in %q", tc.args, got, inv.firstArg(), tc.want, tc.dir)
			}
		})
	}
}

func TestAppStartExitCodes(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want int
	}{
		{"no command", nil, cli.ExitUsage},
		{"unknown command", []string{"frobnicate"}, cli.ExitUsage},
		{"version", []string{"version"}, cli.ExitOK},
		{"help", []string{"help"}, cli.ExitOK},
		{"bad flag", []string{"run", "--nope"}, cli.ExitUsage},
		{"subcommand help", []string{"run", "-h"}, cli.ExitOK},
		// A config j-cicd can't even read is distinct from a pipeline
		// that ran and failed, so CI callers can tell them apart.
		{"missing config", []string{"run", filepath.Join(t.TempDir(), "nope")}, cli.ExitConfig},
		{"rollback bad flag", []string{"rollback", "--nope"}, cli.ExitUsage},
		{"rollback two targets", []string{"rollback", "a", "b"}, cli.ExitUsage},
		{"rollback unknown project", []string{"rollback", "no-such-project"}, cli.ExitConfig},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := appStart(tc.args); got != tc.want {
				t.Errorf("appStart(%q) = %d, want %d", tc.args, got, tc.want)
			}
		})
	}
}

func TestParseRunArgsOutputFlags(t *testing.T) {
	inv, _, err := parse("run", "app", "--json", "-v", "--plan")
	if err != nil {
		t.Fatal(err)
	}
	if o := inv.output; !o.JSON || !o.Verbose || !inv.plan.Plan || o.Quiet {
		t.Errorf("parsed = %+v, plan %v", o, inv.plan.Plan)
	}
}

// parsedRun is what `run`'s arguments come to: where the project is and
// run's own options.
type parsedRun struct {
	target targetArgs
	opts   runOpts
}

// parse parses a j-cicd command line the way appStart does, without
// running it.
func parse(args ...string) (*invocation, any, error) {
	app, err := newApp(io.Discard, io.Discard)
	if err != nil {
		return nil, nil, err
	}
	_, inv, opts, err := app.Parse(args)
	return inv, opts, err
}

func parseRunArgs(args ...string) (parsedRun, error) {
	inv, opts, err := parse(append([]string{"run"}, args...)...)
	if err != nil {
		return parsedRun{}, err
	}
	return parsedRun{inv.targetArgs(inv.firstArg()), *opts.(*runOpts)}, nil
}

// dispatch runs a j-cicd command line with its streams captured, returning
// them and the error appStart would log and exit with.
func dispatch(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	app, err := newApp(&out, &errOut)
	if err != nil {
		t.Fatal(err)
	}
	err = app.Dispatch(args)
	return out.String(), errOut.String(), err
}
