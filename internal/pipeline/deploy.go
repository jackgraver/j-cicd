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

	"j-cicd/internal/cli"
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
// changes unless DeployDirty says so.
func (p *Pipeline) deployRefs(cfg *config.Config) ([]string, error) {
	if p.opts.Revision == "" {
		return nil, errors.New("no git revision to tag it with (is the project a git repository with at least one commit?)")
	}
	if strings.HasSuffix(p.opts.Revision, "-dirty") && !p.opts.DeployDirty {
		return nil, fmt.Errorf("the tree has uncommitted changes (revision %s); commit them, or pass --deploy-dirty to deploy them anyway", p.opts.Revision)
	}
	if f := cfg.Deploy.ComposeFile; f != "" {
		if _, err := os.Stat(filepath.Join(p.projectDir, f)); err != nil {
			return nil, fmt.Errorf("deploy.compose_file: %w", err)
		}
	}
	if cfg.Deploy.SendsArtifacts() {
		return nil, nil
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
	}
	_, err := p.sendRequest(ctx, cfg, req, func(pl protocol.Payload) (io.ReadCloser, error) {
		return os.Open(local[pl.Path])
	})
	return err
}

// composeBundlePath is where a deploy's compose file goes in the bundle.
const composeBundlePath = "compose.yaml"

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
		return nil, fmt.Errorf("building the request: %w", err)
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
	if len(req.Files) > 0 {
		parts = append(parts, fmt.Sprintf("+ %d artifact(s) in the bundle", len(req.Files)))
	}
	return strings.Join(parts, " ")
}

// agentGrace is how long a cancelled call waits for the agent to finish
// (roll back) before giving up on it: the agent's default deploy budget
// plus a fresh rollback budget, plus a minute.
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
	cctx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		cctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	out, err := t.Call(cctx, transport.Call{
		Args: args, Stdin: stdin, Project: cfg.Deploy.Project, RequestID: requestID, Grace: agentGrace,
		Logf: func(format string, a ...any) { p.opts.Logger.Printf("["+tag+"] "+format, a...) },
	})
	if err != nil && errors.Is(cctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		err = &timeoutError{after: timeout}
	}
	// Until the agent answers with a Result, everything it printed is log.
	if len(out) > 0 {
		p.opts.Logger.Writer().Write(out)
	}
	return out, err
}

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
	p.say("rolling back on %s", target)
	req := p.newRequest(cfg, protocol.OpRollback)
	req.Revision = ""
	switch {
	case cfg.Deploy.SendsArtifacts():
		req.Kind = protocol.KindFiles
	case len(cfg.Images) > 0:
		req.Kind = protocol.KindImages
	}
	if _, err := p.sendRequest(ctx, cfg, req, nil); err != nil {
		return stageErr(KindRollback, target, err, "rollback on %s failed: %v", target, err)
	}
	return nil
}
