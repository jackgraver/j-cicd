package pipeline

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"j-cicd/internal/config"
	"j-cicd/internal/execx"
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
// artifacts the steps built, through the deploy's transport (ssh, or the
// agent on this machine). The agent's output streams back into this
// run's log, and its exit status decides whether the run passed: a
// deploy that failed health checks (and was rolled back) fails the
// pipeline.
func (p *Pipeline) runDeploy(ctx context.Context, cfg *config.Config, refs []string) error {
	if cfg.Deploy.SendsArtifacts() {
		return p.deployArtifacts(ctx, cfg)
	}
	args := append([]string{"deploy", cfg.Deploy.Project}, refs...)
	shown := strings.Join(args, " ")
	if f := cfg.Deploy.ComposeFile; f != "" {
		data, err := os.ReadFile(filepath.Join(p.projectDir, f))
		if err != nil {
			return fmt.Errorf("reading deploy.compose_file: %w", err)
		}
		if len(data) > maxComposeFile {
			return fmt.Errorf("deploy.compose_file %s is %d KiB; the most that fits in the ssh command is %d KiB", f, len(data)>>10, maxComposeFile>>10)
		}
		// It travels inside the ssh command line, so base64 keeps it one
		// shell-safe word. The log gets a description, not the blob.
		args = append(args, "--compose-b64", base64.StdEncoding.EncodeToString(data))
		shown += fmt.Sprintf(" --compose-b64 <%s, %d bytes>", f, len(data))
	}
	_, err := p.callAgent(ctx, cfg, "deploy", shown, args, nil)
	return err
}

// deployArtifacts streams the deployed artifacts to the agent as a tar on
// stdin, naming each by its sha256, along with the revision they were
// built from. The agent verifies every file against its hash before it
// installs anything.
func (p *Pipeline) deployArtifacts(ctx context.Context, cfg *config.Config) error {
	arts := p.deployedArtifacts(cfg)
	args := []string{"deploy", cfg.Deploy.Project}
	for _, a := range arts {
		args = append(args, a.Ref())
	}
	args = append(args, "--artifacts-stdin")
	if p.opts.Revision != "" {
		args = append(args, "--revision", p.opts.Revision)
	}
	stream := artifactStream(arts)
	defer stream.Close()
	shown := fmt.Sprintf("%s  (+ %d artifact(s) on stdin)", strings.Join(args, " "), len(arts))
	_, err := p.callAgent(ctx, cfg, "deploy", shown, args, stream)
	return err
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
func (p *Pipeline) callAgent(ctx context.Context, cfg *config.Config, tag, shown string, args []string, stdin io.Reader) ([]byte, error) {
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
		Args: args, Stdin: stdin, Project: cfg.Deploy.Project, Grace: agentGrace,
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

// maxComposeFile matches the agent's limit on a compose file sent with a
// deploy (the kernel caps one argument at 128 KiB, and base64 adds a
// third).
const maxComposeFile = 64 << 10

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
	args := []string{"rollback", cfg.Deploy.Project}
	if _, err := p.callAgent(ctx, cfg, "rollback", strings.Join(args, " "), args, nil); err != nil {
		return stageErr(KindRollback, target, err, "rollback on %s failed: %v", target, err)
	}
	return nil
}
