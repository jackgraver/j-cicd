package pipeline

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	cli "github.com/jackgraver/j-cli"
	"j-cicd/internal/agent"
	"j-cicd/internal/config"
	"j-cicd/internal/execx"
	"j-cicd/internal/protocol"
	"j-cicd/internal/transport"
)

// deployRefs returns what the deploy stage sends the agent: each deployed
// image as repo:<revision>, the per-commit tag this run just pushed (none
// for an artifacts deploy, whose refs are the files' hashes, known only
// once the steps have built them). The
// agent pulls it, resolves it to a digest, and runs and records that
// digest, so the tag only has to be right for the moment between this
// push and that pull.
//
// latest can't stand in: by the time anyone rolls back it has moved. So a
// build with no per-commit tag (no git, or explicit tags: that leave the
// revision out) can't be deployed, and neither can a build of uncommitted
// changes.
func (p *Pipeline) deployRefs(cfg *config.Config) ([]string, error) {
	if p.opts.Revision == "" {
		return nil, errors.New("no git revision to tag it with (is the project a git repository with at least one commit?)")
	}
	if strings.HasSuffix(p.opts.Revision, "-dirty") {
		return nil, fmt.Errorf("the tree has uncommitted changes (revision %s); a deploy ships a committed release", p.opts.Revision)
	}
	if cfg.Deploy.IsCommand() {
		return nil, nil
	}
	if f := cfg.Deploy.ComposeFile; f != "" {
		if _, err := os.Stat(filepath.Join(p.projectDir, f)); err != nil {
			return nil, fmt.Errorf("deploy.compose_file: %w", err)
		}
	}
	if cfg.Deploy.SendsArtifacts() {
		return nil, nil
	}
	if err := p.checkAgentSpec(cfg); err != nil {
		return nil, err
	}
	var refs []string
	for _, img := range cfg.DeployImages() {
		if !slices.Contains(img.Tags, p.opts.Revision) {
			return nil, fmt.Errorf("image %s isn't tagged %q: deploy needs the per-commit tag, so drop tags: from it (or include the revision)", img.Label(), p.opts.Revision)
		}
		refs = append(refs, ref(img, p.opts.Revision))
	}
	return refs, nil
}

// runDeploy asks the agent on the deploy host to roll out refs (each a
// repo:<revision> that was just pushed), or, for an artifacts deploy, the
// artifacts the steps built. The request travels as one bundle on the
// agent's stdin (protocol.WriteBundle): the manifest, then the compose
// file or the artifacts, each declared with its sha256 and size, which
// the agent checks before it uses anything. The agent's log streams back
// into this run's log, and its exit status decides whether the run
// passed: a deploy that failed health checks (and was rolled back) fails
// the pipeline.
func (p *Pipeline) runDeploy(ctx context.Context, cfg *config.Config, refs []string) error {
	req := p.newRequest(cfg, protocol.OpDeploy)
	var local map[string]string // bundle path -> file on disk
	if cfg.Deploy.SendsArtifacts() {
		req.Kind = protocol.KindFiles
		local = map[string]string{}
		for _, a := range p.deployedArtifacts(cfg) {
			f := protocol.File{Name: a.Name, Payload: protocol.Payload{Path: "files/" + a.Name, SHA256: a.SHA256, Size: a.Size}}
			req.Files = append(req.Files, f)
			local[f.Path] = a.path
		}
	} else {
		req.Kind = protocol.KindImages
		for _, ref := range refs {
			req.Images = append(req.Images, protocol.Image{Ref: ref})
		}
		if f := cfg.Deploy.ComposeFile; f != "" {
			path := filepath.Join(p.projectDir, f)
			sum, size, err := hashFile(path)
			if err != nil {
				return fmt.Errorf("reading deploy.compose_file: %w", err)
			}
			if size == 0 || size > protocol.MaxCompose {
				return fmt.Errorf("deploy.compose_file %s is %d bytes; the agent accepts 1 byte to %d KiB", f, size, protocol.MaxCompose>>10)
			}
			req.ComposeFile = &protocol.Payload{Path: composeBundlePath, SHA256: sum, Size: size}
			local = map[string]string{composeBundlePath: path}
		}
		if f := cfg.Deploy.AgentSpec; f != "" {
			path := filepath.Join(p.projectDir, f)
			sum, size, err := hashFile(path)
			if err != nil {
				return fmt.Errorf("reading deploy.agent_spec: %w", err)
			}
			if size == 0 || size > protocol.MaxSpec {
				return fmt.Errorf("deploy.agent_spec %s is %d bytes; the agent accepts 1 byte to %d KiB", f, size, protocol.MaxSpec>>10)
			}
			req.AgentSpec = &protocol.Payload{Path: specBundlePath, SHA256: sum, Size: size}
			if local == nil {
				local = map[string]string{}
			}
			local[specBundlePath] = path
		}
	}
	return p.request(ctx, cfg, req, func(pl protocol.Payload) (io.ReadCloser, error) {
		return os.Open(local[pl.Path])
	})
}

// runCommandDeploy runs a command deploy's run: in the release checkout,
// with the steps' environment. No agent is involved: what the command
// does is all there is, so a failure is not rolled back.
func (p *Pipeline) runCommandDeploy(ctx context.Context, cfg *config.Config) error {
	d := cfg.Deploy
	p.opts.Logger.Printf("[deploy] %s", d.Run)
	return p.exec(ctx, cfg.DeployTimeout(DefaultTimeout), filepath.Join(p.projectDir, d.Dir), "sh", "-c", d.Run)
}

// notSent is a request that never reached the agent.
type notSent struct{ error }

// AgentError is a deploy or rollback the agent didn't complete. Result is
// the agent's answer, nil if none arrived: then nobody knows how the
// operation ended (a dropped connection, an agent that crashed).
type AgentError struct {
	// Operation is what was asked: a deploy or a rollback.
	Operation protocol.Operation
	Result    *protocol.Result
	// Err is how the call itself failed, if it did.
	Err error
}

func (e *AgentError) Error() string {
	if e.Result == nil {
		return fmt.Sprintf("the agent's outcome is unknown: %v", e.Err)
	}
	r := e.Result
	msg := r.Error
	if msg == "" {
		msg = string(r.Outcome)
	}
	return fmt.Sprintf("%s [agent: %s]", msg, outcomeText(r.Outcome))
}

func (e *AgentError) Unwrap() error { return e.Err }

// outcomeText says what an outcome means for the live system.
func outcomeText(o protocol.Outcome) string {
	switch o {
	case protocol.OutcomeAborted:
		return "aborted, nothing was changed"
	case protocol.OutcomeRolledBack:
		return "rolled back to the previous release"
	case protocol.OutcomeFailedInPlace:
		return "failed with nothing to roll back to; the new release was left running"
	case protocol.OutcomeRollbackFailed:
		return "ROLLBACK FAILED, production needs attention"
	case protocol.OutcomeUncommitted:
		return "the new release is running but the agent couldn't record it"
	case protocol.OutcomeRefused:
		return "refused the request, nothing was changed"
	}
	return string(o)
}

// request sends req and reads the agent's Result, which it records in the
// run's result. Anything but a successful outcome is an *AgentError.
func (p *Pipeline) request(ctx context.Context, cfg *config.Config, req *protocol.Request, open protocol.Opener) error {
	out, callErr := p.sendRequest(ctx, cfg, req, open)
	var ns notSent
	if errors.As(callErr, &ns) {
		return ns.error
	}
	res, err := protocol.ParseResult(out)
	if err != nil {
		if callErr == nil {
			callErr = err
		}
		return &AgentError{Operation: req.Operation, Err: callErr}
	}
	if res.RequestID != req.RequestID {
		return &AgentError{Operation: req.Operation, Err: fmt.Errorf("the agent answered request %q, not %q", res.RequestID, req.RequestID)}
	}
	p.res.Agent = res
	p.opts.Logger.Printf("[%s] agent: %s (phase %s, %.1fs)", req.Operation, res.Outcome, orDash(string(res.PhaseReached)), res.DurationSeconds)
	for _, c := range res.Components {
		if c.Changed {
			p.opts.Logger.Printf("[%s]   %s: %s -> %s, running %s", req.Operation, c.Name, label(c.From), label(c.To), label(c.Running))
		}
	}
	if res.Outcome.Succeeded() {
		return nil
	}
	return &AgentError{Operation: req.Operation, Result: res, Err: callErr}
}

func label(r *protocol.Release) string {
	if r == nil {
		return "-"
	}
	return r.Label()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// composeBundlePath and specBundlePath are where a deploy's compose file
// and agent spec go in the bundle.
const (
	composeBundlePath = "compose.yaml"
	specBundlePath    = "agent-spec.yaml"
)

// checkAgentSpec reads deploy.agent_spec, if set, as the agent will: it
// must parse and map every deployed image's repository to a service, so a
// mistake fails the preflight rather than the deploy after the build.
func (p *Pipeline) checkAgentSpec(cfg *config.Config) error {
	f := cfg.Deploy.AgentSpec
	if f == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(p.projectDir, f))
	if err != nil {
		return fmt.Errorf("deploy.agent_spec: %w", err)
	}
	spec, err := agent.ParseSpec(data)
	if err != nil {
		return fmt.Errorf("deploy.agent_spec %s: %w", f, err)
	}
	var missing []string
	for _, img := range cfg.DeployImages() {
		if !slices.ContainsFunc(spec.Services, func(s agent.Service) bool { return s.Repository == img.Repository }) {
			missing = append(missing, img.Repository)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("deploy.agent_spec %s has no service for %s", f, strings.Join(missing, ", "))
	}
	return nil
}

// newRequest is a request of op for cfg's deploy, without its payload.
func (p *Pipeline) newRequest(cfg *config.Config, op protocol.Operation) *protocol.Request {
	return &protocol.Request{
		Protocol:      protocol.Version,
		RequestID:     p.requestID(),
		Operation:     op,
		Project:       cfg.Deploy.Project,
		Revision:      p.opts.Revision,
		ClientVersion: cli.Version(""),
	}
}

// requestID is Options.RequestID, else (a run that isn't recorded) one
// made up the way a run id is.
func (p *Pipeline) requestID() string {
	if p.opts.RequestID == "" {
		var b [3]byte
		_, _ = rand.Read(b[:])
		p.opts.RequestID = time.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b[:])
	}
	return p.opts.RequestID
}

// sendRequest sends req, with the payload open supplies, to the agent's
// `request` command as a bundle on its stdin, and returns the agent's
// stdout.
func (p *Pipeline) sendRequest(ctx context.Context, cfg *config.Config, req *protocol.Request, open protocol.Opener) ([]byte, error) {
	if err := req.Validate(); err != nil {
		return nil, notSent{fmt.Errorf("building the request: %w", err)}
	}
	if _, err := p.transport(cfg.Deploy); err != nil {
		return nil, notSent{err}
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(protocol.WriteBundle(pw, req, open)) }()
	// An agent that refuses the request stops reading; closing the read
	// side then unblocks the writer.
	defer pr.Close()
	return p.callAgent(ctx, cfg, string(req.Operation), describeRequest(req), []string{"request"}, pr, req.RequestID)
}

// describeRequest is a request as the log shows it.
func describeRequest(req *protocol.Request) string {
	parts := []string{"request", req.RequestID + ":", string(req.Operation), req.Project}
	for _, img := range req.Images {
		parts = append(parts, img.Ref)
	}
	for _, f := range req.Files {
		parts = append(parts, f.Ref().String())
	}
	if c := req.ComposeFile; c != nil {
		parts = append(parts, fmt.Sprintf("+ compose file (%d bytes)", c.Size))
	}
	if c := req.AgentSpec; c != nil {
		parts = append(parts, fmt.Sprintf("+ agent spec (%d bytes)", c.Size))
	}
	if len(req.Files) > 0 {
		parts = append(parts, fmt.Sprintf("+ %d artifact(s) in the bundle", len(req.Files)))
	}
	return strings.Join(parts, " ")
}

// agentGrace is how long a cancelled call waits for the agent to finish
// (roll back) before giving up on it, until the handshake says: the
// agent's default deploy budget plus a fresh rollback budget, plus a
// minute.
const agentGrace = 31 * time.Minute

// transport is how this run reaches the agent: ssh, or the local agent.
func (p *Pipeline) transport(d *config.Deploy) (transport.Transport, error) {
	sr, ok := p.opts.Runner.(execx.StreamRunner)
	if !ok {
		return nil, errors.New("this runner can't reach the agent (it can't stream a command's output)")
	}
	return transport.New(d, sr), nil
}

// callAgent runs one agent subcommand (args) under deploy.timeout and
// returns its stdout. tag prefixes the log line, shown is args as the
// log shows them. The agent's stderr goes to the run log.
func (p *Pipeline) callAgent(ctx context.Context, cfg *config.Config, tag, shown string, args []string, stdin io.Reader, requestID string) ([]byte, error) {
	t, err := p.transport(cfg.Deploy)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.opts.Logger.Printf("[%s] %s: j-cicd-agent %s", tag, t, shown)
	timeout := cfg.DeployTimeout(DefaultTimeout)
	if timeout > 0 && p.agentWait > timeout {
		timeout = p.agentWait
	}
	grace := agentGrace
	if p.agentGrace > 0 {
		grace = p.agentGrace
	}
	cctx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		cctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	out, err := t.Call(cctx, transport.Call{
		Args: args, Stdin: stdin, Project: cfg.Deploy.Project, RequestID: requestID, Grace: grace,
		Logf: func(format string, a ...any) { p.opts.Logger.Printf("["+tag+"] "+format, a...) },
	})
	if err != nil && errors.Is(cctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		err = &timeoutError{after: timeout}
	}
	return out, err
}

// AgentResult is the agent's answer to the last deploy or rollback, nil if
// none arrived.
func (p *Pipeline) AgentResult() *protocol.Result { return p.res.Agent }

// Rollback asks the agent on the deploy host to revert the project's last
// deploy, over the same ssh path as a deploy. The agent decides what that
// means (it alone knows what was deployed) and health-checks the result;
// its exit status is the rollback's.
func (p *Pipeline) Rollback(ctx context.Context, cfg *config.Config) error {
	err := p.rollback(ctx, cfg)
	p.closeStage(err)
	return err
}

func (p *Pipeline) rollback(ctx context.Context, cfg *config.Config) error {
	if cfg.Deploy == nil {
		return fmt.Errorf("%q has no deploy: section, so there is nothing to roll back", cfg.Name)
	}
	target := cfg.Deploy.Target()
	p.stage(KindRollback, target)
	if cfg.Deploy.IsCommand() {
		return p.commandRollback(ctx, cfg)
	}
	p.say("rolling back on %s", target)
	if err := p.handshake(ctx, cfg); err != nil {
		return stageErr(KindRollback, target, err, "rollback on %s failed: %v", target, err)
	}
	req := p.newRequest(cfg, protocol.OpRollback)
	req.Revision = ""
	switch {
	case cfg.Deploy.SendsArtifacts():
		req.Kind = protocol.KindFiles
	case len(cfg.Images) > 0:
		req.Kind = protocol.KindImages
	}
	if err := p.request(ctx, cfg, req, nil); err != nil {
		return stageErr(KindRollback, target, err, "rollback on %s failed: %v", target, err)
	}
	return nil
}

// commandRollback runs a command deploy's rollback: command, in the
// pipeline's directory (the manager's checkout of the release branch). Unlike the agent's rollback, running it
// again undoes it only if the command itself works that way.
func (p *Pipeline) commandRollback(ctx context.Context, cfg *config.Config) error {
	d := cfg.Deploy
	if d.Rollback == "" {
		err := fmt.Errorf("%q's deploy has no rollback: command; set deploy.rollback, or redeploy an earlier commit with j-cicd deploy %s --commit <rev>", cfg.Name, cfg.Name)
		return stageErr(KindRollback, config.CommandTarget, err, "%v", err)
	}
	p.say("rolling back with %s", d.Rollback)
	p.opts.Logger.Printf("[rollback] %s (running it again is an undo only if this command is one)", d.Rollback)
	if err := p.exec(ctx, cfg.DeployTimeout(DefaultTimeout), filepath.Join(p.projectDir, d.Dir), "sh", "-c", d.Rollback); err != nil {
		return stageErr(KindRollback, config.CommandTarget, err, "rollback command failed: %v", err)
	}
	return nil
}
