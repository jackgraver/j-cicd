package main

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"path/filepath"
	"testing"

	cli "github.com/jackgraver/j-cli"
)

func TestParseBuildArgs(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want parsedBuild
	}{
		{
			name: "no arguments",
			args: nil,
			want: parsedBuild{targetArgs{".", filepath.Join(".", ".cicd.yaml")}, buildOpts{}},
		},
		{
			name: "project dir only",
			args: []string{"/proj"},
			want: parsedBuild{targetArgs{"/proj", filepath.Join("/proj", ".cicd.yaml")}, buildOpts{}},
		},
		{
			name: "flag after project dir",
			args: []string{"/proj", "--push"},
			want: parsedBuild{targetArgs{"/proj", filepath.Join("/proj", ".cicd.yaml")}, buildOpts{Push: true}},
		},
		{
			name: "flag before project dir",
			args: []string{"--push", "/proj"},
			want: parsedBuild{targetArgs{"/proj", filepath.Join("/proj", ".cicd.yaml")}, buildOpts{Push: true}},
		},
		{
			name: "single dash flag after project dir",
			args: []string{"/proj", "-push"},
			want: parsedBuild{targetArgs{"/proj", filepath.Join("/proj", ".cicd.yaml")}, buildOpts{Push: true}},
		},
		{
			name: "config after project dir",
			args: []string{"/proj", "--config", "/elsewhere/pipeline.yaml"},
			want: parsedBuild{targetArgs{"/proj", "/elsewhere/pipeline.yaml"}, buildOpts{}},
		},
		{
			// --config alone means "build that project", not "build the cwd
			// with another project's config".
			name: "config without project dir",
			args: []string{"--config", "/other/.cicd.yaml"},
			want: parsedBuild{targetArgs{"/other", "/other/.cicd.yaml"}, buildOpts{}},
		},
		{
			name: "both flags after project dir",
			args: []string{"/proj", "--config", "/proj/ci.yaml", "--push"},
			want: parsedBuild{targetArgs{"/proj", "/proj/ci.yaml"}, buildOpts{Push: true}},
		},
		{
			name: "flags on both sides",
			args: []string{"--push", "/proj", "--config=/proj/ci.yaml"},
			want: parsedBuild{targetArgs{"/proj", "/proj/ci.yaml"}, buildOpts{Push: true}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseBuildArgs(tc.args...)
			if err != nil {
				t.Fatalf("build %q: %v", tc.args, err)
			}
			if got != tc.want {
				t.Errorf("build %q = %+v, want %+v", tc.args, got, tc.want)
			}
		})
	}
}

func TestParseBuildArgsErrors(t *testing.T) {
	cases := map[string][]string{
		"unknown flag":       {"/proj", "--psuh"},
		"extra positional":   {"/proj", "/other"},
		"missing flag value": {"/proj", "--config"},
		// Gone with run: build never deploys, deploy always pushes.
		"old no-push":   {"/proj", "--no-push"},
		"old no-deploy": {"/proj", "--no-deploy"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			// Silently ignoring these is exactly how --no-push used to
			// fail open, so they have to be errors.
			if _, err := parseBuildArgs(args...); cli.ExitCode(err) != cli.ExitUsage {
				t.Errorf("build %q: err = %v, want a usage error", args, err)
			}
		})
	}
}

func TestParseBuildArgsHelp(t *testing.T) {
	if _, err := parseBuildArgs("-h"); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("err = %v, want flag.ErrHelp", err)
	}
}

func TestParseDeployArgs(t *testing.T) {
	inv, opts, err := parse("deploy", "--commit", "617b4aa", "app", "--plan")
	if err != nil {
		t.Fatal(err)
	}
	if o := opts.(*deployOpts); o.Commit != "617b4aa" || !inv.plan.Plan || inv.firstArg() != "app" {
		t.Errorf("deploy = %+v, plan %v, target %q", o, inv.plan.Plan, inv.firstArg())
	}
	if _, _, err := parse("deploy", "--push"); cli.ExitCode(err) != cli.ExitUsage {
		t.Errorf("deploy --push: err = %v, want a usage error (deploy always pushes)", err)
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
		{"bad flag", []string{"build", "--nope"}, cli.ExitUsage},
		{"subcommand help", []string{"build", "-h"}, cli.ExitOK},
		// A config j-cicd can't even read is distinct from a pipeline
		// that ran and failed, so CI callers can tell them apart.
		{"missing config", []string{"build", filepath.Join(t.TempDir(), "nope")}, cli.ExitConfig},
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

func TestParseOutputFlags(t *testing.T) {
	inv, _, err := parse("build", "app", "-o", "json", "-v", "--plan")
	if err != nil {
		t.Fatal(err)
	}
	if o := inv.output; !inv.json() || !o.Verbose || !inv.plan.Plan || o.Quiet {
		t.Errorf("parsed = %+v, plan %v", o, inv.plan.Plan)
	}
}

// parsedBuild is what `build`'s arguments come to: where the project is
// and build's own options.
type parsedBuild struct {
	target targetArgs
	opts   buildOpts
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

func parseBuildArgs(args ...string) (parsedBuild, error) {
	inv, opts, err := parse(append([]string{"build"}, args...)...)
	if err != nil {
		return parsedBuild{}, err
	}
	return parsedBuild{inv.targetArgs(inv.firstArg()), *opts.(*buildOpts)}, nil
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
