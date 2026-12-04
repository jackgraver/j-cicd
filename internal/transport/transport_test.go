package transport

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"j-cicd/internal/config"
	"j-cicd/internal/execx"
)

// fakeRunner records each command's argv and answers like an agent.
type fakeRunner struct {
	mu    sync.Mutex
	calls []execx.Cmd
	// stdout is written to the command's stdout; stderr to its stderr.
	stdout, stderr string
	// block makes the main call (not a cancel) wait for its ctx.
	block bool
	stdin []byte
}

func (f *fakeRunner) Stream(ctx context.Context, c execx.Cmd) error {
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
	if c.Stdin != nil {
		data, _ := io.ReadAll(c.Stdin)
		f.mu.Lock()
		f.stdin = data
		f.mu.Unlock()
	}
	isCancel := strings.Contains(strings.Join(c.Args, " "), "'cancel'")
	if f.block && !isCancel {
		<-ctx.Done()
	}
	if c.Stdout != nil {
		io.WriteString(c.Stdout, f.stdout)
	}
	if c.Stderr != nil {
		io.WriteString(c.Stderr, f.stderr)
	}
	return nil
}

func (f *fakeRunner) argv(i int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(append([]string{f.calls[i].Name}, f.calls[i].Args...), " ")
}

func TestSSHCall(t *testing.T) {
	r := &fakeRunner{stdout: `{"protocol":2}`, stderr: "agent log\n"}
	tr := New(&config.Deploy{Host: "deploy@vps", Command: "sudo j-cicd-agent"}, r)
	if tr.String() != "ssh deploy@vps" {
		t.Errorf("String = %q", tr.String())
	}
	var log strings.Builder
	out, err := tr.Call(context.Background(), Call{Args: []string{"request"}, Stdin: strings.NewReader("bundle"), Log: &log})
	if err != nil {
		t.Fatal(err)
	}
	want := "ssh -o BatchMode=yes -o ServerAliveInterval=15 -o ServerAliveCountMax=4 -- deploy@vps sudo j-cicd-agent 'request'"
	if got := r.argv(0); got != want {
		t.Errorf("argv:\n got %q\nwant %q", got, want)
	}
	if string(out) != `{"protocol":2}` || log.String() != "agent log\n" || string(r.stdin) != "bundle" {
		t.Errorf("stdout %q, log %q, stdin %q", out, log.String(), r.stdin)
	}
	if r.calls[0].Graceful {
		t.Error("the ssh client was run gracefully; only the agent itself needs that")
	}
}

func TestDefaultCommandAndQuoting(t *testing.T) {
	r := &fakeRunner{}
	tr := New(&config.Deploy{Host: "vps"}, r)
	if _, err := tr.Call(context.Background(), Call{Args: []string{"hello", "it's"}}); err != nil {
		t.Fatal(err)
	}
	if got := r.argv(0); !strings.HasSuffix(got, ` -- vps j-cicd-agent 'hello' 'it'\''s'`) {
		t.Errorf("argv = %q", got)
	}
}

// Cancelling an ssh call sends `cancel` over a second connection and keeps
// waiting on the first, rather than killing the agent's connection.
func TestSSHCancelUsesASecondConnection(t *testing.T) {
	r := &fakeRunner{block: true, stdout: "result"}
	tr := New(&config.Deploy{Host: "vps"}, r)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	out, err := tr.Call(ctx, Call{Args: []string{"request"}, Project: "st", RequestID: "r1", Grace: time.Second, Log: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "result" {
		t.Errorf("out = %q", out)
	}
	if len(r.calls) != 2 {
		t.Fatalf("calls = %d, want the call and a cancel", len(r.calls))
	}
	if got := r.argv(1); !strings.HasSuffix(got, "-- vps j-cicd-agent 'cancel' 'st' 'r1'") {
		t.Errorf("cancel argv = %q", got)
	}
}

func TestLocalCall(t *testing.T) {
	r := &fakeRunner{stdout: "out"}
	tr := New(&config.Deploy{Local: true, Command: "J_CICD_AGENT_CONFIG=/x j-cicd-agent"}, r)
	if tr.String() != "local" {
		t.Errorf("String = %q", tr.String())
	}
	if _, err := tr.Call(context.Background(), Call{Args: []string{"request"}, Grace: time.Minute}); err != nil {
		t.Fatal(err)
	}
	if got := r.argv(0); got != "sh -c J_CICD_AGENT_CONFIG=/x j-cicd-agent 'request'" {
		t.Errorf("argv = %q", got)
	}
	if c := r.calls[0]; !c.Graceful || c.Grace != time.Minute {
		t.Errorf("local agent not run gracefully: %+v", c)
	}
}

// A real local agent: cancelling sends it SIGTERM and waits for it to
// finish what it does on SIGTERM (roll back), never SIGKILL.
func TestLocalCancelSendsSIGTERMAndWaits(t *testing.T) {
	dir := t.TempDir()
	agent := filepath.Join(dir, "agent")
	ready := filepath.Join(dir, "ready")
	stub := `#!/bin/sh
trap 'sleep 0.2; echo "{\"rolled\":\"back\"}"; echo "rolling back" >&2; exit 1' TERM
touch "` + ready + `"
while :; do sleep 0.05; done
`
	if err := os.WriteFile(agent, []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	tr := New(&config.Deploy{Local: true, Command: agent}, execx.ExecRunner{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			if _, err := os.Stat(ready); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	var log strings.Builder
	start := time.Now()
	out, err := tr.Call(ctx, Call{Args: []string{"request"}, Project: "p", RequestID: "r1", Grace: 10 * time.Second, Log: &log})
	if err == nil {
		t.Error("err = nil, want the agent's exit status 1")
	}
	if !strings.Contains(string(out), `"rolled":"back"`) || !strings.Contains(log.String(), "rolling back") {
		t.Errorf("the agent didn't finish its SIGTERM handling: stdout %q, log %q", out, log.String())
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("took %s", time.Since(start))
	}
}

// One that ignores SIGTERM is left running after the grace, not killed.
func TestLocalGraceExpires(t *testing.T) {
	dir := t.TempDir()
	agent := filepath.Join(dir, "agent")
	marker := filepath.Join(dir, "survived")
	stub := "#!/bin/sh\ntrap '' TERM\nsleep 0.6\ntouch '" + marker + "'\n"
	if err := os.WriteFile(agent, []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	tr := New(&config.Deploy{Local: true, Command: agent}, execx.ExecRunner{})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := tr.Call(ctx, Call{Args: []string{"request"}, Grace: 100 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "left to finish on its own") {
		t.Errorf("err = %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Error("the agent was killed instead of left to finish")
}

func TestShellQuote(t *testing.T) {
	if got, want := ShellQuote(`it's`), `'it'\''s'`; got != want {
		t.Errorf("ShellQuote = %s, want %s", got, want)
	}
}
