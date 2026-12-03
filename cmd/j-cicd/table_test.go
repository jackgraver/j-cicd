package main

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"j-cicd/internal/cli"
)

// The table builds: no command or alias is named twice, every group is
// listed, every command was made with newCommand.
func TestCommandTableBuilds(t *testing.T) {
	if _, err := newApp(io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
}

// Binding every command's flags, its own and the shared ones, catches an
// option field of a type BindFlags can't bind, or a flag name used twice,
// in go test rather than the first time someone runs the command.
func TestEveryCommandBindsItsFlags(t *testing.T) {
	app, err := newApp(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range app.Table.Commands {
		flags, err := app.Flags(c)
		if err != nil {
			t.Errorf("%s: %v", c.Name, err)
			continue
		}
		help, err := app.CommandHelp(c)
		if err != nil {
			t.Errorf("%s: %v", c.Name, err)
		}
		for _, f := range flags {
			if f.Help == "" {
				t.Errorf("%s %s has no help text", c.Name, f.Synopsis())
			}
			if !strings.Contains(help, f.Synopsis()) {
				t.Errorf("%s -h doesn't list %s", c.Name, f.Synopsis())
			}
		}
	}
}

func TestHelpGoesToStdoutAndExitsZero(t *testing.T) {
	for _, args := range [][]string{{"help"}, {"--help"}, {"-h"}} {
		out, errOut, err := dispatch(t, args...)
		if err != nil || errOut != "" {
			t.Errorf("%q: err %v, stderr %q", args, err, errOut)
		}
		for _, group := range []string{"Release:", "Projects:", "Runs:", "Setup:"} {
			if !strings.Contains(out, group) {
				t.Errorf("%q: help lacks the %s section:\n%s", args, group, out)
			}
		}
	}
	for _, c := range commands() {
		out, errOut, err := dispatch(t, c.Name, "-h")
		if err != nil || errOut != "" || !strings.HasPrefix(out, "Usage: j-cicd "+c.Name) {
			t.Errorf("%s -h: err %v, stderr %q, stdout:\n%s", c.Name, err, errOut, out)
		}
	}
	if out, _, _ := dispatch(t, "deploy", "-h"); !strings.HasPrefix(out, "Usage: j-cicd deploy") {
		t.Errorf("deploy -h describes another command:\n%s", out)
	}
}

func TestUsageErrorsExitTwoWithNothingOnStdout(t *testing.T) {
	for _, args := range [][]string{
		{"build", "--nope"}, {"build", "a", "b"}, {"run"}, {"logs"}, {"remove"}, {"list", "extra"},
		{"list", "-o", "json", "--nope"}, {"history", "--last", "-n", "2"}, {"version", "x"},
		{"rnu"}, {},
	} {
		out, _, err := dispatch(t, args...)
		if cli.ExitCode(err) != cli.ExitUsage {
			t.Errorf("%q: err = %v, want a usage error", args, err)
		}
		if out != "" {
			t.Errorf("%q: stdout %q: usage errors are prose, for stderr", args, out)
		}
	}
	// With no command the help is the message, on stderr.
	if _, errOut, _ := dispatch(t); !strings.Contains(errOut, "Usage: j-cicd <command>") {
		t.Errorf("no command: stderr %q", errOut)
	}
}

func TestUnknownCommandSuggests(t *testing.T) {
	for typed, want := range map[string]string{"biuld": "build", "delpoy": "deploy", "hist": "history", "lgos": "logs", "rmeove": "remove"} {
		_, _, err := dispatch(t, typed)
		if err == nil || !strings.Contains(err.Error(), `did you mean "`+want+`"?`) {
			t.Errorf("%s: err = %v, want a suggestion of %s", typed, err, want)
		}
	}
}

// A usage mistake on a command with --json is one JSON object on stdout,
// whether the parse failed (and --json came after the bad flag, so the
// flag package never set it), the positionals were wrong, or the options
// didn't validate.
func TestUsageErrorsAreJSONWithJSON(t *testing.T) {
	for _, args := range [][]string{
		{"build", "--nope", "-o", "json"},
		{"build", "-o", "brief", "--nope"},
		{"check", "a", "b", "-o", "json"},
		{"deploy", "--no-push", "-o", "json"},
		{"deploy", "--push", "-o=brief"},
		{"merge", "app", "twelve", "-o", "json"},
		{"merge", "-o", "json"},
		{"deploy", "-o", "json", "-v", "-q"},
		{"rollback", "-o", "json", "--config"},
	} {
		out, _, err := dispatch(t, args...)
		var obj map[string]any
		if jsonErr := json.Unmarshal([]byte(out), &obj); jsonErr != nil {
			t.Errorf("%q: stdout isn't one JSON object: %v\n%s", args, jsonErr, out)
			continue
		}
		if cli.ExitCode(err) != cli.ExitUsage || obj["error_kind"] != "usage" || obj["exit_code"] != float64(cli.ExitUsage) {
			t.Errorf("%q: err %v, object %v", args, err, obj)
		}
	}
	// list's own -o is its data format, not the shared output flags:
	// a usage mistake there stays prose, as it always has.
	if out, _, _ := dispatch(t, "list", "-o", "json", "--nope"); out != "" {
		t.Errorf("list: stdout %q", out)
	}
}

// Every alias reaches the command it names.
func TestAliases(t *testing.T) {
	for alias, want := range map[string]string{"rm": "remove", "ls": "list"} {
		out, _, err := dispatch(t, alias, "-h")
		if err != nil || !strings.HasPrefix(out, "Usage: j-cicd "+want) {
			t.Errorf("%s -h: %v\n%s", alias, err, out)
		}
	}
}
