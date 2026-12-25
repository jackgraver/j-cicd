package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	cli "github.com/jackgraver/j-cli"
	"github.com/jackgraver/j-cli/flags"
	"j-cicd/internal/report"
	"j-cicd/internal/store"
)

// Flags several commands share. A command's Shared bits say which it
// takes; they parse into its invocation rather than its own options, so
// the code that acts on them (output mode, JSON errors, the target a
// --config names) is written once.
const (
	// sharedConfig is --config: the pipeline config, when it isn't
	// <project-dir>/.cicd.yaml.
	sharedConfig uint = 1 << iota
	// sharedOutput is -o (what goes on stdout) and -v/-q (how much
	// prose goes on stderr). Usage errors of a command that has it are a
	// JSON object on stdout with -o json or -o brief.
	sharedOutput
	// sharedPlan is --plan: say what would happen, do nothing.
	sharedPlan
)

type configFlag struct {
	Config string `flag:"config" value:"path" help:"path to pipeline config (default: <project-dir>/.cicd.yaml)"`
}

// The values of -o.
const (
	outputText  = "text"
	outputJSON  = "json"
	outputBrief = "brief"
)

type outputFlags struct {
	Output  string `flag:"o" value:"text|json|brief" help:"what stdout carries: text (nothing for a run, the plan for --plan), json (one result object, even on failure), or brief (one line when it passes, only the failure object when it doesn't; a plan prints text)"`
	Verbose bool   `flag:"v" help:"stderr streams every command's output (the default at a terminal with -o text; elsewhere only stage lines and a failure's last lines)"`
	Quiet   bool   `flag:"q" help:"stderr carries nothing but the final status (the output is still recorded; see j-cicd logs)"`
}

// check refuses an -o j-cicd doesn't have, and -v with -q.
func (o outputFlags) check() error {
	switch o.Output {
	case outputText, outputJSON, outputBrief:
	default:
		return fmt.Errorf("-o %q: use text, json or brief", o.Output)
	}
	if o.Verbose && o.Quiet {
		return errors.New("-v and -q can't be combined")
	}
	return nil
}

type planFlag struct {
	Plan bool `flag:"plan" help:"show what would happen without doing it (the commit, steps, images and deploy host; for rollback, what the deploy host would revert to), and exit 1 if it would fail"`
}

// invocation is what every j-cicd command gets besides its own options:
// its positionals and streams (cli.Call), the shared flags it takes, and
// the state store, opened on first use.
type invocation struct {
	*cli.Call
	// shared is the command's Shared bits: which of these it takes.
	shared uint
	config configFlag
	output outputFlags
	plan   planFlag

	st *store.Store
}

// newInvocation is the dispatcher's App.Shared: the invocation for cmd,
// and the shared flag structs to bind for it.
func newInvocation(cmd *cli.Command[*invocation], call *cli.Call) (*invocation, []any) {
	inv := &invocation{Call: call, shared: cmd.Shared, output: outputFlags{Output: outputText}}
	var shared []any
	if cmd.Shared&sharedConfig != 0 {
		shared = append(shared, &inv.config)
	}
	if cmd.Shared&sharedOutput != 0 {
		shared = append(shared, &inv.output)
	}
	if cmd.Shared&sharedPlan != 0 {
		shared = append(shared, &inv.plan)
	}
	return inv, shared
}

// validate is the dispatcher's App.Validate: the shared flags' checks.
func (inv *invocation) validate() error {
	if inv.shared&sharedOutput != 0 {
		return inv.output.check()
	}
	return nil
}

// usageFailed is the dispatcher's App.UsageFailed: a command that takes
// the output flags prints a usage mistake as a JSON error object too,
// with -o json or -o brief.
// If the flags didn't parse, the shared ones may be only partly set
// (parsing stops at the bad one), so the raw arguments decide.
func (inv *invocation) usageFailed(args []string, parsed bool, err error) {
	if inv.shared&sharedOutput == 0 {
		return
	}
	if !parsed {
		inv.output.Output = flags.Scan(nil, args, 0)["o"]
	}
	_ = inv.fail(err, "")
}

// store opens the state store, once.
func (inv *invocation) store() (*store.Store, error) {
	if inv.st != nil {
		return inv.st, nil
	}
	st, err := openStore()
	if err != nil {
		return nil, err
	}
	inv.st = st
	return st, nil
}

// json and brief report what -o asked stdout to carry; machine whether
// that is for a program (either of them).
func (inv *invocation) json() bool    { return inv.output.Output == outputJSON }
func (inv *invocation) brief() bool   { return inv.output.Output == outputBrief }
func (inv *invocation) machine() bool { return inv.json() || inv.brief() }

// printJSON writes v to stdout as one line of JSON. Stdout carries only
// data and stderr only prose, so a script can parse the first without
// filtering the second.
func (inv *invocation) printJSON(v any) error { return json.NewEncoder(inv.Stdout).Encode(v) }

// fail prints err as a JSON error object (with -o json or brief) and
// returns it, for failures before a run is recorded.
func (inv *invocation) fail(err error, project string) error {
	return inv.failIf(inv.machine(), err, project)
}

// failIf is fail for a caller that decides itself whether stdout wants
// the JSON error (a plan prints JSON only for -o json, not brief).
func (inv *invocation) failIf(asJSON bool, err error, project string) error {
	if err != nil && asJSON {
		_ = inv.printJSON(report.ErrorOf(err, cli.ExitCode(err), project))
	}
	return err
}

// outputMode picks what a foreground run shows on stderr. At a terminal
// that's everything, as it happens. Anywhere else (a pipe, an agent, a
// log file) it's the stage lines plus the end of whatever failed, since
// thousands of docker layer lines bury the one that matters; -v brings
// the full stream back and -q drops all of it. Either way the whole
// output is recorded (j-cicd logs). -o json or brief is a script asking,
// so it gets the concise form even at a terminal.
func (inv *invocation) outputMode() (echo, progress io.Writer) {
	switch o := inv.output; {
	case o.Quiet:
		return nil, nil
	case o.Verbose || (!inv.machine() && isTerminal(os.Stderr)):
		return inv.Stderr, nil
	default:
		return nil, inv.Stderr
	}
}

// targetArgs is where a command's project comes from: the positional
// (a registered name or a directory, "" for the current one) and
// --config, with their defaults filled in.
func (inv *invocation) targetArgs(dir string) targetArgs {
	parsed := targetArgs{projectDir: dir, configPath: inv.config.Config}
	parsed.defaultPaths()
	return parsed
}
