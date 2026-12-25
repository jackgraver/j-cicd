package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	cli "github.com/jackgraver/j-cli"
)

func testInvocation(out outputFlags) (*invocation, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	if out.Output == "" {
		out.Output = outputText
	}
	return &invocation{Call: &cli.Call{Stdout: &stdout, Stderr: &stderr}, output: out}, &stdout, &stderr
}

func TestInvocationFailPrintsJSONOnlyForMachines(t *testing.T) {
	err := cli.UsageError(errors.New("bad"))
	for _, out := range []outputFlags{{Output: outputJSON}, {Output: outputBrief}} {
		inv, stdout, stderr := testInvocation(out)
		if got := inv.fail(err, "p"); got != err {
			t.Errorf("fail returned %v, want the error itself", got)
		}
		var obj map[string]any
		if jsonErr := json.Unmarshal(stdout.Bytes(), &obj); jsonErr != nil || obj["error_kind"] != "usage" || obj["exit_code"] != float64(cli.ExitUsage) {
			t.Errorf("%+v: stdout %q", out, stdout)
		}
		if stderr.Len() != 0 {
			t.Errorf("%+v: stderr %q: prose is the caller's to log", out, stderr)
		}
	}
	inv, stdout, _ := testInvocation(outputFlags{})
	_ = inv.fail(err, "p")
	if stdout.Len() != 0 {
		t.Errorf("with -o text stdout got %q", stdout)
	}
}

func TestInvocationOutputMode(t *testing.T) {
	inv, _, _ := testInvocation(outputFlags{Quiet: true})
	if echo, progress := inv.outputMode(); echo != nil || progress != nil {
		t.Error("-q should silence both")
	}
	inv, _, stderr := testInvocation(outputFlags{Verbose: true})
	if echo, progress := inv.outputMode(); echo != stderr || progress != nil {
		t.Error("-v should stream everything to stderr")
	}
	// Tests don't run at a terminal, so this is the concise form.
	inv, _, stderr = testInvocation(outputFlags{Output: outputJSON})
	if echo, progress := inv.outputMode(); echo != nil || progress != stderr {
		t.Error("-o json should get stage lines on stderr")
	}
}

func TestInvocationOpensTheStoreOnce(t *testing.T) {
	inv, _, _ := testInvocation(outputFlags{})
	a, err := inv.store()
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := inv.store(); a != b {
		t.Error("store opened twice")
	}
}

func TestUsageFailedPrintsJSONForOutputCommands(t *testing.T) {
	err := cli.UsageError(errors.New("flag provided but not defined: -nope"))
	cases := []struct {
		shared uint
		args   []string
		parsed bool
		json   bool
	}{
		// Parsing stops at --nope, so -o after it is
		// unparsed; the raw arguments still ask for JSON.
		{sharedOutput, []string{"--nope", "-o", "json"}, false, true},
		{sharedOutput, []string{"--nope", "-o=brief"}, false, true},
		{sharedOutput, []string{"--nope", "-o", "text"}, false, false},
		{sharedOutput, []string{"--nope"}, false, false},
		{sharedOutput, []string{"-o", "json", "--nope", "-o", "text"}, false, false},
		// After --, -o is an argument.
		{sharedOutput, []string{"--nope", "--", "-o", "json"}, false, false},
		// A command with its own -o (list, history) keeps plain errors.
		{0, []string{"--nope", "-o", "json"}, false, false},
	}
	for _, tc := range cases {
		inv, stdout, _ := testInvocation(outputFlags{})
		inv.shared = tc.shared
		inv.usageFailed(tc.args, tc.parsed, err)
		if got := stdout.Len() > 0; got != tc.json {
			t.Errorf("%+v: printed JSON %v, want %v (%q)", tc, got, tc.json, stdout)
		}
	}
	// Parsed flags are trusted as parsed: "--commit -o" sets --commit.
	inv, stdout, _ := testInvocation(outputFlags{})
	inv.shared = sharedOutput
	inv.usageFailed([]string{"--commit", "-o", "json"}, true, err)
	if stdout.Len() != 0 {
		t.Errorf("printed %q though -o was --commit's value", stdout)
	}
}

func TestOutputFlagsAreChecked(t *testing.T) {
	for _, args := range [][]string{
		{"build", "-o", "yaml"}, {"build", "-v", "-q"}, {"list", "-o", "brief"}, {"history", "-o", "x"},
		// Gone: -o and -v/-q replace them.
		{"build", "--json"}, {"deploy", "--brief"}, {"check", "--quiet"}, {"check", "--verbose"},
		{"list", "--json"}, {"build", "--output", "json"},
	} {
		if _, _, err := parse(args...); cli.ExitCode(err) != cli.ExitUsage {
			t.Errorf("%q: err = %v, want a usage error", args, err)
		}
	}
	inv, _, err := parse("build", "-o=brief", "-q")
	if err != nil || !inv.brief() || !inv.output.Quiet {
		t.Errorf("build -o=brief -q: %+v, %v", inv.output, err)
	}
}
