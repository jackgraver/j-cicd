//go:build unix

package main

import (
	"context"
	"errors"
	"io"
	"os/signal"
	"syscall"
	"testing"

	cli "github.com/jackgraver/j-cli"
)

// A dropped ssh connection must not stop a deploy, and stopping one keeps
// exit status 1, not the 143 of cli.SignalContext.
func TestDeploySurvivesHangupAndTermExitsOne(t *testing.T) {
	t.Cleanup(func() { signal.Reset(syscall.SIGHUP, syscall.SIGPIPE) })
	app, err := newApp(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	app.Table, err = cli.NewTable("j-cicd-agent", []string{groupDeploy}, newCommand(
		command{Name: "wait", Group: groupDeploy, Summary: "wait for SIGTERM", Interrupt: true}, noOpts{},
		func(ctx context.Context, _ *invocation, _ *noOpts) error {
			for _, s := range []syscall.Signal{syscall.SIGHUP, syscall.SIGPIPE} {
				if !signal.Ignored(s) {
					return &cli.ExitError{Code: 99, Err: errors.New(s.String() + " isn't ignored")}
				}
			}
			if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		}))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Dispatch([]string{"wait"}); cli.ExitCode(err) != cli.ExitFailure {
		t.Errorf("exit %d (%v), want %d", cli.ExitCode(err), err, cli.ExitFailure)
	}
}
