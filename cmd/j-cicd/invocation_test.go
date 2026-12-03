package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"j-cicd/internal/cli"
)

func testInvocation(out outputFlags) (*invocation, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	return &invocation{Call: &cli.Call{Stdout: &stdout, Stderr: &stderr}, output: out}, &stdout, &stderr
}

func TestInvocationFailPrintsJSONOnlyForMachines(t *testing.T) {
	err := cli.UsageError(errors.New("bad"))
	for _, out := range []outputFlags{{JSON: true}, {Brief: true}} {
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
		t.Errorf("without --json stdout got %q", stdout)
	}
}

func TestInvocationOutputMode(t *testing.T) {
	inv, _, _ := testInvocation(outputFlags{Quiet: true, Verbose: true})
	if echo, progress := inv.outputMode(); echo != nil || progress != nil {
		t.Error("--quiet should silence both")
	}
	inv, _, stderr := testInvocation(outputFlags{Verbose: true})
	if echo, progress := inv.outputMode(); echo != stderr || progress != nil {
		t.Error("-v should stream everything to stderr")
	}
	// Tests don't run at a terminal, so this is the concise form.
	inv, _, stderr = testInvocation(outputFlags{JSON: true})
	if echo, progress := inv.outputMode(); echo != nil || progress != stderr {
		t.Error("--json should get stage lines on stderr")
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
		// The flag package stops at --nope, so --json after it is
		// unparsed; the raw arguments still ask for JSON.
		{sharedOutput, []string{"--nope", "--json"}, false, true},
		{sharedOutput, []string{"--nope", "--brief"}, false, true},
		{sharedOutput, []string{"--nope", "--json=false"}, false, false},
		{sharedOutput, []string{"--nope"}, false, false},
		// A command with its own --json (list, history) keeps plain errors.
		{0, []string{"--nope", "--json"}, false, false},
	}
	for _, tc := range cases {
		inv, stdout, _ := testInvocation(outputFlags{})
		inv.shared = tc.shared
		inv.usageFailed(tc.args, tc.parsed, err)
		if got := stdout.Len() > 0; got != tc.json {
			t.Errorf("%+v: printed JSON %v, want %v (%q)", tc, got, tc.json, stdout)
		}
	}
	// Parsed flags are trusted as parsed: "--commit --json" sets --commit.
	inv, stdout, _ := testInvocation(outputFlags{})
	inv.shared = sharedOutput
	inv.usageFailed([]string{"--commit", "--json"}, true, err)
	if stdout.Len() != 0 {
		t.Errorf("printed %q though --json was --commit's value", stdout)
	}
}
