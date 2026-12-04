// Package transport runs j-cicd-agent subcommands where a project deploys:
// over ssh, or on this machine for deploy.local. It replaces the ssh/local
// branching the pipeline used to do by hand (ADR 0001, section 6).
package transport

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"j-cicd/internal/config"
	"j-cicd/internal/execx"
)

// Call is one agent invocation.
type Call struct {
	// Args are the agent subcommand and its arguments. Each is quoted for
	// the shell that runs deploy.command.
	Args []string
	// Stdin feeds the agent (a request bundle); nil means none.
	Stdin io.Reader
	// Log receives the agent's stderr as it is written. Nil means the
	// runner's own stderr (a run's log).
	Log io.Writer
	// Logf, if set, receives the transport's own notes (a cancel sent, a
	// wait begun). Nil means they go to Log, if that is set.
	Logf func(format string, args ...any)
	// Project and RequestID name the operation for Cancel. With no
	// RequestID, a cancelled call just stops.
	Project, RequestID string
	// Grace is how long a cancelled call keeps waiting for the agent to
	// finish (roll back) before giving up on it.
	Grace time.Duration
}

func (c *Call) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	} else if c.Log != nil {
		fmt.Fprintf(c.Log, format+"\n", args...)
	}
}

// A Transport runs j-cicd-agent subcommands where a project deploys.
type Transport interface {
	// Call runs `<deploy.command> <args>`, streaming the agent's stderr to
	// c.Log and returning its stdout (the Result or Hello). If ctx is
	// cancelled, Call asks the agent to stop and keeps waiting up to
	// c.Grace for it to finish its rollback, rather than killing it. The
	// stdout returned is whatever the agent wrote, even with an error.
	Call(ctx context.Context, c Call) (stdout []byte, err error)
	// Cancel asks the agent to stop the request with this id, which makes
	// it roll back.
	Cancel(ctx context.Context, project, requestID string) error
	// String names the target for logs: "ssh deploy@vps", "local".
	String() string
}

// New returns the transport for d: local if d.Local, else ssh to d.Host.
func New(d *config.Deploy, r execx.StreamRunner) Transport {
	command := d.Command
	if command == "" {
		command = config.DefaultAgentCommand
	}
	if d.Local {
		return &local{command: command, runner: r}
	}
	return &ssh{host: d.Host, command: command, runner: r}
}

// cancelTimeout bounds the second connection that delivers a cancel.
const cancelTimeout = 30 * time.Second

// script is the agent invocation as a shell sees it. deploy.command is
// interpreted by the shell, unquoted, so it can be a snippet like "sudo
// j-cicd-agent" or carry env assignments; each argument is quoted.
func script(command string, args []string) string {
	words := []string{command}
	for _, a := range args {
		words = append(words, ShellQuote(a))
	}
	return strings.Join(words, " ")
}

// ShellQuote quotes s for a POSIX shell.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ssh runs the agent over `ssh`, so whatever keys and ~/.ssh/config the
// build host already has are the credentials, and the deploy host needs no
// open port of its own.
type ssh struct {
	host, command string
	runner        execx.StreamRunner
}

func (t *ssh) String() string { return "ssh " + t.host }

// argv is the ssh command line for one agent invocation.
func (t *ssh) argv(args []string) []string {
	return []string{
		// Never stop to prompt for a password or host key: there is no
		// one at the keyboard, and a prompt would hang until the timeout.
		"-o", "BatchMode=yes",
		// Notice a link that died without a FIN in about a minute rather
		// than at the deploy's timeout.
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=4",
		"--", t.host,
		script(t.command, args),
	}
}

// Call implements Transport. Killing the ssh client doesn't reach the
// agent (there's no pty, and the agent ignores SIGHUP), so cancelling is
// an explicit `cancel` over a second connection; the first keeps waiting
// for the agent's answer.
func (t *ssh) Call(ctx context.Context, c Call) ([]byte, error) {
	procCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	finished := make(chan struct{})
	defer close(finished)
	go func() {
		select {
		case <-finished:
			return
		case <-ctx.Done():
		}
		if c.RequestID == "" {
			stop()
			return
		}
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cancelTimeout)
		if err := t.Cancel(cctx, c.Project, c.RequestID); err != nil {
			c.logf("cancelling the deploy on %s: %v", t.host, err)
		}
		cancel()
		c.logf("waiting up to %s for the agent on %s to finish", c.Grace, t.host)
		timer := time.NewTimer(c.Grace)
		defer timer.Stop()
		select {
		case <-finished:
		case <-timer.C:
			stop()
		}
	}()
	var out bytes.Buffer
	err := t.runner.Stream(procCtx, execx.Cmd{Name: "ssh", Args: t.argv(c.Args), Stdin: c.Stdin, Stdout: &out, Stderr: c.Log})
	return out.Bytes(), err
}

// Cancel implements Transport, over a connection of its own.
func (t *ssh) Cancel(ctx context.Context, project, requestID string) error {
	return t.runner.Stream(ctx, execx.Cmd{Name: "ssh", Args: t.argv([]string{"cancel", project, requestID}), Stdout: io.Discard, Stderr: io.Discard})
}

// local runs the agent on this machine, through sh, in a session of its
// own: Ctrl-C at the terminal or a cancelled run must not kill it
// half-way through a deploy, so cancelling sends it SIGTERM (which it
// answers by rolling back) and waits.
type local struct {
	command string
	runner  execx.StreamRunner
}

func (t *local) String() string { return config.LocalTarget }

// Call implements Transport.
func (t *local) Call(ctx context.Context, c Call) ([]byte, error) {
	var out bytes.Buffer
	err := t.runner.Stream(ctx, execx.Cmd{
		Name: "sh", Args: []string{"-c", script(t.command, c.Args)},
		Stdin: c.Stdin, Stdout: &out, Stderr: c.Log,
		Graceful: true, Grace: c.Grace,
	})
	return out.Bytes(), err
}

// Cancel implements Transport by asking the agent's own cancel command,
// which signals the process handling the request.
func (t *local) Cancel(ctx context.Context, project, requestID string) error {
	return t.runner.Stream(ctx, execx.Cmd{Name: "sh", Args: []string{"-c", script(t.command, []string{"cancel", project, requestID})}, Stdout: io.Discard, Stderr: io.Discard})
}
