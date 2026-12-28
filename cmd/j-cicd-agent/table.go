package main

import (
	"context"
	"io"
	"os"

	cli "github.com/jackgraver/j-cli"
	"j-cicd/internal/agent"
)

// The help's sections, in order.
const (
	groupDeploy  = "Deploy"
	groupInspect = "Inspect"
)

// sharedConfig is the agent's one shared flag, --config.
const sharedConfig uint = 1

type command = cli.Command[*invocation]

func newCommand[O any](c command, defaults O, run func(context.Context, *invocation, *O) error) *command {
	return cli.NewCommand(c, defaults, run)
}

// noOpts is the options of a command with no flags of its own.
type noOpts struct{}

// commands is every j-cicd-agent subcommand, in the order help lists
// them: dispatch, -h and the help text all come from it.
func commands() []*command {
	return []*command{
		newCommand(command{Name: "deploy", Group: groupDeploy, Args: "<project> <repo:tag|repo@sha256:...|name@sha256:...>...",
			MinArgs: 2, MaxArgs: cli.Unlimited, Shared: sharedConfig, Interrupt: true,
			Summary: "deploy images (or install stored files), health-check, roll back on failure"}, noOpts{}, cmdDeploy),
		newCommand(command{Name: "request", Group: groupDeploy, Shared: sharedConfig, Interrupt: true,
			Summary: "carry out the request bundle on stdin (what j-cicd sends)"}, noOpts{}, cmdRequest),
		newCommand(command{Name: "cancel", Group: groupDeploy, Args: "<project> <request-id>", MinArgs: 2, MaxArgs: 2, Shared: sharedConfig,
			Summary: "stop a request in progress, which rolls it back"}, noOpts{}, cmdCancel),
		newCommand(command{Name: "rollback", Group: groupDeploy, Args: "<project>", MinArgs: 1, MaxArgs: 1, Shared: sharedConfig, Interrupt: true,
			Summary: "revert the last deploy (images or files, not the database)"}, noOpts{}, cmdRollback),
		newCommand(command{Name: "recover", Group: groupDeploy, Args: "[project]", MaxArgs: 1, Shared: sharedConfig, Interrupt: true,
			Summary: "resolve deploys interrupted by a crash or reboot (--all: every project)"}, recoverOpts{}, cmdRecover),
		newCommand(command{Name: "status", Group: groupInspect, Args: "[project]", MaxArgs: 1, Shared: sharedConfig,
			Summary: "show what is deployed and what it rolls back to"}, noOpts{}, cmdStatus),
		newCommand(command{Name: "hello", Group: groupInspect, Args: "<project>", MinArgs: 1, MaxArgs: 1, Shared: sharedConfig,
			Summary: "print the protocol and the project as this agent sees it (JSON, for j-cicd)"}, noOpts{}, cmdHello),
		newCommand(command{Name: "version", Group: groupInspect,
			Summary: "print the version"}, noOpts{}, cmdVersion),
	}
}

type configFlag struct {
	Config string `flag:"config" value:"path" help:"agent config (default: $J_CICD_AGENT_CONFIG, else /etc/j-cicd-agent.yaml)"`
}

// invocation is what every agent command gets besides its own options.
type invocation struct {
	*cli.Call
	config configFlag
}

// configPath is the agent config to load: --config, else $J_CICD_AGENT_CONFIG,
// else the default. The environment lets the ssh command on the build
// host point at a non-default config without needing flags in a
// particular place.
func (inv *invocation) configPath() string {
	if inv.config.Config != "" {
		return inv.config.Config
	}
	if path := os.Getenv(configEnv); path != "" {
		return path
	}
	return agent.DefaultConfigFile
}

// newApp is the agent's dispatcher over its command table.
func newApp(stdout, stderr io.Writer) (*cli.App[*invocation], error) {
	table, err := cli.NewTable("j-cicd-agent", []string{groupDeploy, groupInspect}, commands()...)
	if err != nil {
		return nil, err
	}
	return &cli.App[*invocation]{
		Table:  table,
		Intro:  "j-cicd-agent - roll out images and files pushed by j-cicd on this host",
		Outro:  "Config: --config, else $" + configEnv + ", else " + agent.DefaultConfigFile + ".",
		Stdout: stdout, Stderr: stderr,
		NoGuide: "j-cicd runs it on the deploy host; AI agents use j-cicd and its guide",
		Shared: func(c *command, call *cli.Call) (*invocation, []any) {
			inv := &invocation{Call: call}
			if c.Shared&sharedConfig != 0 {
				return inv, []any{&inv.config}
			}
			return inv, nil
		},
		Context: deployContext,
	}, nil
}
