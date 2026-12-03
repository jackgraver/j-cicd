//go:build !unix

package execx

import (
	"context"
	"os/exec"
	"time"
)

// setProcessGroup is a no-op where process groups aren't available:
// exec.CommandContext still kills the command itself on cancellation.
func setProcessGroup(cmd *exec.Cmd) {}

// runGraceful runs cmd where sessions and signals aren't available: it is
// killed on cancellation, like any other command.
func runGraceful(ctx context.Context, cmd *exec.Cmd, _ time.Duration) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		return <-done
	}
}
