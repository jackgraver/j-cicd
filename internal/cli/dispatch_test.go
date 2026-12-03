package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

// dInv is the test binary's invocation: the call plus one shared flag.
type dInv struct {
	*Call
	shared struct {
		JSON bool `flag:"json" help:"print JSON"`
	}
}

type pushOpts struct {
	NoPush bool `flag:"no-push" help:"skip the push"`
	Limit  int  `flag:"n,limit" help:"at most"`
}

type mergeOpts struct {
	Method string `flag:"method" help:"how"`
	pr     string
}

func (o *mergeOpts) Validate(c *dInv) error {
	if o.Method != "merge" && o.Method != "squash" {
		return errors.New("bad --method")
	}
	o.pr = c.Args[len(c.Args)-1]
	return nil
}

type testApp struct {
	app            *App[*dInv]
	stdout, stderr bytes.Buffer
	ran            []string  // "name args" of each command run
	push           *pushOpts // the last push options run
	merge          *mergeOpts
	inv            *dInv
	usageFailed    []bool // parsed, per UsageFailed call
	interrupted    bool
}

func newTestApp(t *testing.T) *testApp {
	t.Helper()
	ta := &testApp{}
	tab, err := NewTable("prog", []string{"Release", "Setup"},
		NewCommand(Command[*dInv]{Name: "run", Group: "Release", Summary: "run it", Args: "[dir]", MaxArgs: 1, Shared: 1, Interrupt: true},
			pushOpts{Limit: 20}, func(ctx context.Context, inv *dInv, o *pushOpts) error {
				ta.ran, ta.push, ta.inv = append(ta.ran, "run "+strings.Join(inv.Args, " ")), o, inv
				ta.interrupted = ctx.Value(ctxKey{}) != nil
				return nil
			}),
		NewCommand(Command[*dInv]{Name: "merge", Group: "Release", Summary: "merge a PR", Args: "<pr>", MinArgs: 1, MaxArgs: 1, Shared: 1},
			mergeOpts{Method: "merge"}, func(_ context.Context, inv *dInv, o *mergeOpts) error {
				ta.ran, ta.merge = append(ta.ran, "merge "+o.pr), o
				return nil
			}),
		NewCommand(Command[*dInv]{Name: "list", Aliases: []string{"ls"}, Group: "Setup", Summary: "list things"},
			struct{}{}, func(_ context.Context, inv *dInv, _ *struct{}) error {
				ta.ran = append(ta.ran, "list")
				return errors.New("list broke")
			}),
	)
	if err != nil {
		t.Fatal(err)
	}
	ta.app = &App[*dInv]{
		Table: tab, Intro: "prog - does things", Outro: "Exit status: 0 ok.",
		Stdout: &ta.stdout, Stderr: &ta.stderr,
		Shared: func(c *Command[*dInv], call *Call) (*dInv, []any) {
			inv := &dInv{Call: call}
			if c.Shared&1 != 0 {
				return inv, []any{&inv.shared}
			}
			return inv, nil
		},
		UsageFailed: func(_ *dInv, _ []string, parsed bool, _ error) {
			ta.usageFailed = append(ta.usageFailed, parsed)
		},
		Context: func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.WithValue(context.Background(), ctxKey{}, true))
		},
	}
	return ta
}

type ctxKey struct{}

func TestDispatchRunsWithParsedOptions(t *testing.T) {
	ta := newTestApp(t)
	if err := ta.app.Dispatch([]string{"run", "--no-push", "/proj", "--json", "--limit", "5"}); err != nil {
		t.Fatal(err)
	}
	if len(ta.ran) != 1 || ta.ran[0] != "run /proj" || !ta.push.NoPush || ta.push.Limit != 5 || !ta.inv.shared.JSON {
		t.Errorf("ran %v with %+v, shared %+v", ta.ran, ta.push, ta.inv.shared)
	}
	if !ta.inv.IsSet("n") || !ta.inv.IsSet("json") || ta.inv.IsSet("limit") {
		t.Error("IsSet should know set flags by their canonical name")
	}
	if !ta.interrupted {
		t.Error("an Interrupt command should get App.Context's context")
	}
	if ta.stdout.Len()+ta.stderr.Len() != 0 {
		t.Errorf("the dispatcher printed %q %q for a good run", ta.stdout.String(), ta.stderr.String())
	}
}

func TestDispatchAliasAndRunError(t *testing.T) {
	ta := newTestApp(t)
	err := ta.app.Dispatch([]string{"ls"})
	if len(ta.ran) != 1 || ta.ran[0] != "list" {
		t.Errorf("ran %v", ta.ran)
	}
	if err == nil || ExitCode(err) != ExitFailure {
		t.Errorf("err = %v, want the command's own error with exit 1", err)
	}
}

func TestDispatchHelpGoesToStdout(t *testing.T) {
	for _, args := range [][]string{{"run", "-h"}, {"run", "/proj", "--help"}, {"help", "run"}} {
		ta := newTestApp(t)
		if err := ta.app.Dispatch(args); err != nil {
			t.Errorf("%q: err = %v, want nil (exit 0)", args, err)
		}
		out := ta.stdout.String()
		for _, want := range []string{"Usage: prog run [dir] [flags]", "run it", "--no-push", "-n, --limit int", "(default 20)", "--json"} {
			if !strings.Contains(out, want) {
				t.Errorf("%q: help lacks %q:\n%s", args, want, out)
			}
		}
		if len(ta.ran) != 0 || ta.stderr.Len() != 0 {
			t.Errorf("%q: ran %v, stderr %q", args, ta.ran, ta.stderr.String())
		}
	}
	for _, args := range [][]string{{"help"}, {"-h"}, {"--help"}, {"help", "nope"}} {
		ta := newTestApp(t)
		if err := ta.app.Dispatch(args); err != nil || !strings.Contains(ta.stdout.String(), "Release:\n  run [dir]") {
			t.Errorf("%q: err %v, stdout:\n%s", args, err, ta.stdout.String())
		}
	}
}

func TestDispatchUsageErrors(t *testing.T) {
	cases := []struct {
		args   []string
		parsed bool   // as UsageFailed should be told
		msg    string // in the error
	}{
		{[]string{"run", "--nope"}, false, `flag provided but not defined: -nope (run "prog run -h" for usage)`},
		{[]string{"run", "--limit", "x"}, false, "invalid value"},
		{[]string{"run", "a", "b"}, true, "usage: prog run [dir] [flags]"},
		{[]string{"merge"}, true, "usage: prog merge <pr> [flags]"},
		{[]string{"merge", "12", "--method", "fast"}, true, "bad --method"},
	}
	for _, tc := range cases {
		ta := newTestApp(t)
		err := ta.app.Dispatch(tc.args)
		if ExitCode(err) != ExitUsage || !strings.Contains(err.Error(), tc.msg) {
			t.Errorf("%q: err = %v, want a usage error containing %q", tc.args, err, tc.msg)
		}
		if len(ta.usageFailed) != 1 || ta.usageFailed[0] != tc.parsed {
			t.Errorf("%q: UsageFailed calls %v, want one with parsed=%v", tc.args, ta.usageFailed, tc.parsed)
		}
		if len(ta.ran) != 0 || ta.stdout.Len() != 0 {
			t.Errorf("%q: ran %v, stdout %q", tc.args, ta.ran, ta.stdout.String())
		}
	}
	ta := newTestApp(t)
	if err := ta.app.Dispatch([]string{"merge", "#7", "--method=squash"}); err != nil || ta.merge.pr != "#7" {
		t.Errorf("a valid merge: %v, %+v", err, ta.merge)
	}
}

func TestDispatchNoCommandPrintsHelpToStderr(t *testing.T) {
	ta := newTestApp(t)
	err := ta.app.Dispatch(nil)
	if ExitCode(err) != ExitUsage || !errors.Is(err, ErrShown) {
		t.Errorf("err = %v, want a shown usage error", err)
	}
	if !strings.Contains(ta.stderr.String(), "Usage: prog <command>") || ta.stdout.Len() != 0 {
		t.Errorf("stdout %q stderr %q", ta.stdout.String(), ta.stderr.String())
	}
}

func TestDispatchUnknownCommandSuggests(t *testing.T) {
	for typed, want := range map[string]string{
		"rnu":   `unknown command "rnu"; did you mean "run"?`,
		"lst":   `did you mean "list"?`,
		"lss":   `did you mean "list"?`, // via the alias
		"merg":  `did you mean "merge"?`,
		"mer":   `did you mean "merge"?`, // a prefix of only one
		"xyzzy": `unknown command "xyzzy" (run "prog help" for the list)`,
	} {
		ta := newTestApp(t)
		err := ta.app.Dispatch([]string{typed})
		if ExitCode(err) != ExitUsage || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", typed, err, want)
		}
		if typed == "xyzzy" && strings.Contains(err.Error(), "did you mean") {
			t.Errorf("%s: suggested something: %v", typed, err)
		}
	}
}

func TestHelpIsGroupedInTableOrder(t *testing.T) {
	ta := newTestApp(t)
	h := ta.app.Help()
	order := []string{"prog - does things", "Usage: prog <command>", "Release:", "  run [dir]", "  merge <pr>", "Setup:", "  list, ls", "Exit status", `"prog <command> -h"`}
	last := -1
	for _, s := range order {
		i := strings.Index(h, s)
		if i <= last {
			t.Fatalf("%q missing or out of order in:\n%s", s, h)
		}
		last = i
	}
}

func TestEditDistance(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{{"run", "run", 0}, {"rnu", "run", 1}, {"rn", "run", 1}, {"logs", "log", 1}, {"abc", "xyz", 3}, {"", "ab", 2}} {
		if got := editDistance(tc.a, tc.b); got != tc.want {
			t.Errorf("editDistance(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestHelpWrapsAnOverlongCommand(t *testing.T) {
	ta := newTestApp(t)
	ta.app.Table.Commands[1].Args = "<pr> <a-very-long-positional-synopsis>..."
	h := ta.app.Help()
	if !strings.Contains(h, "  run [dir]  run it\n") {
		t.Errorf("the short commands should keep a narrow column:\n%s", h)
	}
	if !strings.Contains(h, "  merge <pr> <a-very-long-positional-synopsis>...\n             merge a PR\n") {
		t.Errorf("the long one should wrap its summary:\n%s", h)
	}
}
