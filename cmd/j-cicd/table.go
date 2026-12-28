package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"

	cli "github.com/jackgraver/j-cli"
	cliguide "github.com/jackgraver/j-cli/guide"
	"j-cicd/internal/github"
	"j-cicd/internal/guide"
	"j-cicd/internal/store"
)

// The help's sections, in order.
const (
	groupRelease  = "Release"
	groupProjects = "Projects"
	groupRuns     = "Runs"
	groupSetup    = "Setup"
)

type command = cli.Command[*invocation]

// newCommand is cli.NewCommand for j-cicd's invocation type, so the table
// below needn't spell out the type parameters.
func newCommand[O any](c command, defaults O, run func(context.Context, *invocation, *O) error) *command {
	return cli.NewCommand(c, defaults, run)
}

// noOpts is the options of a command with no flags of its own.
type noOpts struct{}

// commands is every j-cicd subcommand, in the order help lists them. It
// is the only place a command is added: dispatch, -h and the help text
// all come from it.
func commands() []*command {
	pipeline := sharedConfig | sharedOutput
	return []*command{
		newCommand(command{Name: "check", Group: groupRelease, Args: "[name|dir]", MaxArgs: 1, Shared: pipeline | sharedPlan, Interrupt: true,
			Summary: "run only the steps, on the directory as on disk or a commit (--ref)"}, checkOpts{}, cmdCheck),
		newCommand(command{Name: "build", Group: groupRelease, Args: "[name|dir]", MaxArgs: 1, Shared: pipeline | sharedPlan, Interrupt: true,
			Summary: "run the steps and build the images and artifacts; --push publishes the images"}, buildOpts{}, cmdBuild),
		newCommand(command{Name: "deploy", Group: groupRelease, Args: "[name|dir]", MaxArgs: 1, Shared: pipeline | sharedPlan, Interrupt: true,
			Summary: "build the release branch's latest commit, push, deploy and verify it"}, deployOpts{}, cmdDeploy),
		newCommand(command{Name: "merge", Group: groupRelease, Args: "[name|dir] <pr-number>", MinArgs: 1, MaxArgs: 2, Shared: pipeline | sharedPlan, Interrupt: true,
			Summary: "test a PR merged into its base with the steps; merge it on GitHub if they pass"}, mergeOpts{Method: github.MethodMerge}, cmdMerge),
		newCommand(command{Name: "rollback", Group: groupRelease, Args: "[name|dir]", MaxArgs: 1, Shared: pipeline | sharedPlan, Interrupt: true,
			Summary: "revert the last deploy on the VPS (images or files, not the database)"}, noOpts{}, cmdRollback),

		newCommand(command{Name: "ui", Group: groupProjects,
			Summary: "open the dashboard (also what j-cicd with no command does at a terminal)"}, noOpts{}, cmdUI),
		newCommand(command{Name: "add", Group: groupProjects, Args: "[project-dir]", MaxArgs: 1, Shared: sharedConfig,
			Summary: "register a project so it can be run by name"}, addOpts{}, cmdAdd),
		newCommand(command{Name: "remove", Aliases: []string{"rm"}, Group: groupProjects, Args: "<name>", MinArgs: 1, MaxArgs: 1,
			Summary: "unregister a project (its history is kept)"}, noOpts{}, cmdRemove),
		newCommand(command{Name: "list", Aliases: []string{"ls"}, Group: groupProjects,
			Summary: "list projects and their latest result"}, listOpts{Output: outputText}, cmdList),

		newCommand(command{Name: "history", Group: groupRuns, Args: "[name|dir]", MaxArgs: 1,
			Summary: "list recorded runs, newest first"}, historyOpts{Limit: 20, Output: outputText}, cmdHistory),
		newCommand(command{Name: "logs", Group: groupRuns, Args: "<run-id|name|dir>", MinArgs: 1, MaxArgs: 1,
			Summary: "print a run's output (a project means its latest run)"}, logsOpts{}, cmdLogs),
		newCommand(command{Name: "cancel", Group: groupRuns, Args: "<run-id|name|dir>", MinArgs: 1, MaxArgs: 1,
			Summary: "stop a run in progress"}, noOpts{}, cmdCancel),

		newCommand(command{Name: "init", Group: groupSetup, Args: "[project-dir]", MaxArgs: 1,
			Summary: "scaffold a starter .cicd.yaml in project-dir"}, initOpts{}, cmdInit),
		cliguide.Command(command{Group: groupSetup}, guideDoc()),
		newCommand(command{Name: "version", Group: groupSetup,
			Summary: "print the j-cicd version"}, noOpts{}, cmdVersion),
	}
}

func guideDoc() cliguide.Doc {
	return cliguide.Doc{Text: guide.Text(), Version: version}
}

const helpIntro = `j-cicd - build, test and ship your projects from one place

With no command, at a terminal, j-cicd opens the dashboard (ui).`

const helpOutro = `Output: -o says what stdout carries and -v/-q how much goes on stderr.
At a terminal, check, build, deploy, merge and rollback stream everything on
stderr. Anywhere else (a pipe, a script, an agent) they print one line per
stage and, if something fails, the last lines of the failing command; -v
streams everything, -q prints only the final status. The full output is
always recorded: j-cicd logs <run-id>. -o json prints one result object on
stdout (list and history: a JSON array); -o brief prints one line on success
and only the failure object otherwise; prose and progress always go to
stderr. --plan (every Release command) shows what would happen without doing
it; rollback --plan asks the deploy host what it would revert to.

Exit status: 0 success; 1 the pipeline (or rollback) failed or was cancelled;
2 usage error; 3 config could not be loaded. Check it directly: in a pipeline
like "j-cicd deploy x | tail", $? is tail's, not j-cicd's (use set -o pipefail, or -o json).

Every run is recorded under the state dir ($` + store.HomeEnv + `, else
$XDG_STATE_HOME/j-cicd, else ~/.local/state/j-cicd).`

// newApp is j-cicd's dispatcher over its command table, writing to the
// given streams.
func newApp(stdout, stderr io.Writer) (*cli.App[*invocation], error) {
	table, err := cli.NewTable("j-cicd", []string{groupRelease, groupProjects, groupRuns, groupSetup}, commands()...)
	if err != nil {
		return nil, err
	}
	return &cli.App[*invocation]{
		Table: table, Intro: helpIntro, Outro: helpOutro,
		Stdout: stdout, Stderr: stderr,
		Shared: newInvocation,
		UsageFailed: func(inv *invocation, args []string, parsed bool, err error) {
			inv.usageFailed(args, parsed, err)
		},
		Validate: (*invocation).validate,
		// Ctrl-C / SIGTERM cancels a run: in-flight steps are killed
		// rather than left running after j-cicd is gone, and the run is
		// recorded as cancelled. SIGTERM is also how the dashboard
		// cancels a run.
		Context: func() (context.Context, context.CancelFunc) {
			return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		},
	}, nil
}
