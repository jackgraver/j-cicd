package execx

import (
	"context"
	"strings"
	"testing"
)

func TestExecRunnerEnv(t *testing.T) {
	var out strings.Builder
	r := ExecRunner{Stdout: &out, Stderr: &out, Env: []string{"J_CICD_REVISION=abc"}}
	if err := r.Run(context.Background(), "", "sh", "-c", "echo rev=$J_CICD_REVISION"); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "rev=abc" {
		t.Errorf("output = %q", out.String())
	}
}

func TestWithOutputRedirectsOneRunner(t *testing.T) {
	var shared, own strings.Builder
	r := ExecRunner{Stdout: &shared, Stderr: &shared, Env: []string{"X=1"}}
	if err := WithOutput(r, &own).Run(context.Background(), "", "sh", "-c", "echo out$X; echo err$X >&2"); err != nil {
		t.Fatal(err)
	}
	if own.String() != "out1\nerr1\n" || shared.Len() != 0 {
		t.Errorf("own = %q, shared = %q; want both streams (with the env) in own only", own.String(), shared.String())
	}
	// The original is unchanged.
	if err := r.Run(context.Background(), "", "sh", "-c", "echo again"); err != nil {
		t.Fatal(err)
	}
	if shared.String() != "again\n" {
		t.Errorf("shared = %q", shared.String())
	}
}

// plainRunner is a CommandRunner that can't redirect its output.
type plainRunner struct{ CommandRunner }

func TestWithOutputFallsBackToTheSharedRunner(t *testing.T) {
	r := plainRunner{}
	if got := WithOutput(r, &strings.Builder{}); got != CommandRunner(r) {
		t.Errorf("WithOutput = %v, want the runner itself", got)
	}
}
