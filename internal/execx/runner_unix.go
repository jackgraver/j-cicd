//go:build unix

package execx

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// setProcessGroup puts the child in its own process group and kills that
// whole group on cancellation. Every step is a `sh -c` wrapper, so
// signalling only the shell would leave the real work — a test binary, a
// docker build — running after the timeout fired.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	// Don't hang indefinitely on a grandchild still holding the output
	// streams open after the group has been killed.
	cmd.WaitDelay = 5 * time.Second
}

// runGraceful runs cmd in its own session. When ctx is cancelled it sends
// the session SIGTERM (never SIGKILL) and waits up to grace for cmd to
// exit; one still running then is left to finish on its own.
func runGraceful(ctx context.Context, cmd *exec.Cmd, grace time.Duration) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// A process left running keeps writing; once Stream has returned, its
	// caller owns the writers again, so they are cut off then.
	stdout, stderr := &detachable{w: cmd.Stdout}, &detachable{w: cmd.Stderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	var expired <-chan time.Time
	if grace > 0 {
		t := time.NewTimer(grace)
		defer t.Stop()
		expired = t.C
	}
	select {
	case err := <-done:
		return err
	case <-expired:
		stdout.detach()
		stderr.detach()
		return fmt.Errorf("%s is still running %s after SIGTERM; left to finish on its own (pid %d)", cmd.Path, grace, cmd.Process.Pid)
	}
}

// detachable is a writer that can be cut off: writes after detach are
// dropped.
type detachable struct {
	mu  sync.Mutex
	w   io.Writer
	off bool
}

func (d *detachable) Write(p []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.off {
		return len(p), nil
	}
	return d.w.Write(p)
}

func (d *detachable) detach() {
	d.mu.Lock()
	d.off = true
	d.mu.Unlock()
}
