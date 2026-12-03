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
