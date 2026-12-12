// Package protocoltest is a fake j-cicd-agent for build-host tests: it
// answers the commands a transport sends (request, hello, cancel) the way
// the real agent would, from a fake runner's Stream, and records what it
// was sent.
package protocoltest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"

	"j-cicd/internal/execx"
	"j-cicd/internal/protocol"
)

// Agent is a fake agent. The zero value commits every request and says
// hello in the current protocol.
type Agent struct {
	mu sync.Mutex
	// Requests are the requests received, in order, and Payloads the
	// bundle entries each carried (path -> contents).
	Requests []*protocol.Request
	Payloads []map[string]string
	// Cancels are the "<project> <request-id>" of each cancel received.
	Cancels []string
	// Hellos counts hello calls.
	Hellos int

	// Outcome is what requests end with (default committed).
	Outcome protocol.Outcome
	// Error is the Result's error for an outcome that isn't a success.
	Error string
	// NoResult makes requests print nothing and fail, like an agent whose
	// connection dropped.
	NoResult bool
	// Components, if set, are the Result's components.
	Components []protocol.Component
	// Hello is what hello answers; nil means a current one that knows the
	// project asked about.
	Hello *protocol.Hello
	// OldAgent makes the agent one from before protocol 2: it has no
	// hello or request command.
	OldAgent bool
	// Block makes requests wait until they are cancelled (a cancel
	// command, which makes them end rolled_back) or their context ends.
	Block bool

	cancelled chan struct{}
}

func (a *Agent) cancelledCh() chan struct{} {
	if a.cancelled == nil {
		a.cancelled = make(chan struct{})
	}
	return a.cancelled
}

// ErrExit stands for the agent's non-zero exit status.
var ErrExit = errors.New("exit status 1")

// Subcommand is the agent subcommand an ssh or sh -c invocation runs, or
// "" if c isn't an agent invocation. The transport quotes every argument,
// so the subcommand is the first quoted word.
func Subcommand(c execx.Cmd) string {
	if len(c.Args) == 0 || (c.Name != "ssh" && c.Name != "sh") {
		return ""
	}
	script := c.Args[len(c.Args)-1]
	for _, sub := range []string{"request", "hello", "cancel"} {
		if strings.Contains(script, "'"+sub+"'") {
			return sub
		}
	}
	return ""
}

// Stream answers c if it is an agent invocation, and reports whether it
// was.
func (a *Agent) Stream(ctx context.Context, c execx.Cmd) (handled bool, err error) {
	sub := Subcommand(c)
	if sub == "" {
		return false, nil
	}
	stdout, stderr := c.Stdout, c.Stderr
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if a.OldAgent && sub != "cancel" {
		io.WriteString(stderr, "unknown command \""+sub+"\" for \"j-cicd-agent\"\n")
		if c.Stdin != nil {
			io.Copy(io.Discard, c.Stdin)
		}
		return true, errors.New("exit status 2")
	}
	switch sub {
	case "cancel":
		a.mu.Lock()
		script := c.Args[len(c.Args)-1]
		a.Cancels = append(a.Cancels, script[strings.Index(script, "'cancel'")+len("'cancel' "):])
		ch := a.cancelledCh()
		select {
		case <-ch:
		default:
			close(ch)
		}
		a.mu.Unlock()
		return true, nil
	case "hello":
		a.mu.Lock()
		a.Hellos++
		h := a.Hello
		a.mu.Unlock()
		if h == nil {
			// The project asked about, with every feature and no kind or components, which
			// the build host leaves unchecked.
			script := c.Args[len(c.Args)-1]
			project := strings.Trim(strings.TrimSpace(script[strings.Index(script, "'hello'")+len("'hello'"):]), "'")
			h = &protocol.Hello{Protocol: protocol.Version, AgentVersion: "test", Features: []string{"agent_spec"}, Project: &protocol.HelloProject{Name: project}}
		}
		return true, json.NewEncoder(stdout).Encode(h)
	}
	return true, a.request(ctx, c.Stdin, stdout, stderr)
}

func (a *Agent) request(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) error {
	if stdin == nil {
		return errors.New("no request on stdin")
	}
	b, err := protocol.ReadBundle(stdin)
	if err != nil {
		io.WriteString(stderr, err.Error()+"\n")
		return errors.New("exit status 2")
	}
	payload := map[string]string{}
	for {
		p, r, err := b.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		data, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		payload[p.Path] = string(data)
	}
	req := b.Request()
	a.mu.Lock()
	a.Requests = append(a.Requests, req)
	a.Payloads = append(a.Payloads, payload)
	outcome, block, cancelled := a.Outcome, a.Block, a.cancelledCh()
	a.mu.Unlock()
	io.WriteString(stderr, "fake agent: "+string(req.Operation)+" "+req.Project+"\n")
	if block {
		select {
		case <-ctx.Done():
			return errors.New("signal: killed")
		case <-cancelled:
			outcome = protocol.OutcomeRolledBack
		}
	}
	if a.NoResult {
		return errors.New("exit status 255")
	}
	if outcome == "" {
		outcome = protocol.OutcomeCommitted
	}
	res := &protocol.Result{
		Protocol: protocol.Version, RequestID: req.RequestID, Operation: req.Operation, Project: req.Project,
		Outcome: outcome, Components: a.Components,
	}
	if !outcome.Succeeded() {
		res.Error = a.Error
	}
	if err := json.NewEncoder(stdout).Encode(res); err != nil {
		return err
	}
	if outcome.ExitCode() != 0 {
		return ErrExit
	}
	return nil
}

// Last is the last request received, nil if none was, and its payload.
func (a *Agent) Last() (*protocol.Request, map[string]string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.Requests) == 0 {
		return nil, nil
	}
	return a.Requests[len(a.Requests)-1], a.Payloads[len(a.Payloads)-1]
}
