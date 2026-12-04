// Package execx runs external commands: the CommandRunner seam that the
// pipeline and the VPS agent reach the outside world through, and its
// real implementation, which kills a command's whole process group when
// its context is cancelled.
package execx

import (
	"context"
	"io"
	"os"
	"os/exec"
	"time"
)

// CommandRunner executes one external command. The pipeline and the agent
// reach the outside world only through this interface, which is what keeps step
// ordering, stop-at-first-failure and push handling testable without
// a real shell or a live docker daemon.
type CommandRunner interface {
	// Run executes the command with its output streamed through.
	Run(ctx context.Context, dir, name string, args ...string) error
	// Output executes the command and returns what it wrote to stdout,
	// for commands whose answer the caller needs (docker inspect, ...).
	// Stderr is still streamed through so failures stay visible.
	Output(ctx context.Context, dir, name string, args ...string) ([]byte, error)
}

// InputRunner is a CommandRunner that can also feed a command's stdin,
// which is how a deploy streams artifacts to the agent.
type InputRunner interface {
	// RunInput is Run with stdin connected to r.
	RunInput(ctx context.Context, stdin io.Reader, dir, name string, args ...string) error
}

// OutputRunner is a CommandRunner that can send some commands' output
// somewhere of their own: how a stage that runs alongside others keeps its
// output apart from theirs.
type OutputRunner interface {
	// WithOutput returns a runner like this one whose commands write their
	// stdout and stderr (Output: stderr) to w.
	WithOutput(w io.Writer) CommandRunner
}

// WithOutput returns r with its commands' output going to w, or r itself
// if it can't redirect output (its commands then write where they always
// do).
func WithOutput(r CommandRunner, w io.Writer) CommandRunner {
	if o, ok := r.(OutputRunner); ok {
		return o.WithOutput(w)
	}
	return r
}

// Cmd is one command for a StreamRunner: its own streams, and how it
// stops when its context is cancelled.
type Cmd struct {
	Name string
	Args []string
	Dir  string
	// Stdin feeds the command; nil means none.
	Stdin io.Reader
	// Stdout and Stderr receive its output. Nil means the runner's own.
	Stdout, Stderr io.Writer
	// Graceful runs the command in a session of its own and, when the
	// context is cancelled, sends the session SIGTERM instead of killing
	// it, then waits up to Grace (0: indefinitely) for it to exit. If it
	// is still running then, Stream returns without killing it. It is for
	// a command that must get the chance to clean up after itself: an
	// agent rolling back a deploy.
	Graceful bool
	Grace    time.Duration
}

// StreamRunner runs a Cmd. It is the seam the deploy transport reaches the
// agent through: it needs the agent's stdout and stderr apart, and a
// cancellation that doesn't kill.
type StreamRunner interface {
	Stream(ctx context.Context, c Cmd) error
}

// ExecRunner runs commands as real child processes.
type ExecRunner struct {
	// Stdout and Stderr receive the command's output. Nil means j-cicd's
	// own stdout/stderr. Passing the same writer for both interleaves them
	// in order, which is what a run log wants.
	Stdout, Stderr io.Writer
	// Env is added to j-cicd's own environment for every command.
	Env []string
}

// WithOutput implements OutputRunner: a copy of r with Stdout and Stderr
// set to w (the same writer, so they interleave in order).
func (r ExecRunner) WithOutput(w io.Writer) CommandRunner {
	r.Stdout, r.Stderr = w, w
	return r
}

// Run implements CommandRunner. Cancelling ctx (a step timeout, Ctrl-C)
// kills the command.
func (r ExecRunner) Run(ctx context.Context, dir, name string, args ...string) error {
	cmd := command(ctx, dir, name, args...)
	cmd.Stdout, cmd.Stderr = r.Stdout, r.Stderr
	r.addEnv(cmd)
	if cmd.Stdout == nil {
		cmd.Stdout = os.Stdout
	}
	if cmd.Stderr == nil {
		cmd.Stderr = os.Stderr
	}
	return cmd.Run()
}

// RunInput implements InputRunner.
func (r ExecRunner) RunInput(ctx context.Context, stdin io.Reader, dir, name string, args ...string) error {
	cmd := command(ctx, dir, name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, r.Stdout, r.Stderr
	r.addEnv(cmd)
	if cmd.Stdout == nil {
		cmd.Stdout = os.Stdout
	}
	if cmd.Stderr == nil {
		cmd.Stderr = os.Stderr
	}
	return cmd.Run()
}

// Stream implements StreamRunner.
func (r ExecRunner) Stream(ctx context.Context, c Cmd) error {
	var cmd *exec.Cmd
	if c.Graceful {
		cmd = exec.Command(c.Name, c.Args...)
		cmd.Dir = c.Dir
	} else {
		cmd = command(ctx, c.Dir, c.Name, c.Args...)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, c.Stderr
	if cmd.Stdout == nil {
		cmd.Stdout = r.Stdout
	}
	if cmd.Stderr == nil {
		cmd.Stderr = r.Stderr
	}
	if cmd.Stdout == nil {
		cmd.Stdout = os.Stdout
	}
	if cmd.Stderr == nil {
		cmd.Stderr = os.Stderr
	}
	r.addEnv(cmd)
	if !c.Graceful {
		return cmd.Run()
	}
	return runGraceful(ctx, cmd, c.Grace)
}

// Output implements CommandRunner. Stdout is captured and returned;
// stderr goes to r.Stderr (or j-cicd's own).
func (r ExecRunner) Output(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	cmd := command(ctx, dir, name, args...)
	cmd.Stderr = r.Stderr
	r.addEnv(cmd)
	if cmd.Stderr == nil {
		cmd.Stderr = os.Stderr
	}
	return cmd.Output()
}

func (r ExecRunner) addEnv(cmd *exec.Cmd) {
	if len(r.Env) > 0 {
		cmd.Env = append(os.Environ(), r.Env...)
	}
}

func command(ctx context.Context, dir, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	// No stdin: a command that stops to prompt should fail rather than
	// block the runner forever.
	cmd.Stdin = nil
	setProcessGroup(cmd)
	return cmd
}
