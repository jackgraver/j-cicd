package pipeline

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"j-cicd/internal/agent"
	"j-cicd/internal/config"
	"j-cicd/internal/protocol"
	"j-cicd/internal/transport"
)

// helloTimeout bounds the handshake: an agent that can't answer `hello`
// in this long won't manage a deploy either.
const helloTimeout = 10 * time.Second

// handshake asks the agent where cfg deploys for its Hello, in the
// preflight stage, so that a deploy that can't work fails in a second
// rather than after the build and push: an agent that speaks another
// protocol (one from before the handshake has no `hello` at all and
// counts as protocol 1), a project the agent doesn't know, or images or
// artifacts it has no component for. It also learns the agent's time
// budgets, so a cancelled or timed-out run waits long enough for the
// agent to roll back (ADR 0001, row B6).
func (p *Pipeline) handshake(ctx context.Context, cfg *config.Config) error {
	t, err := p.transport(cfg.Deploy)
	if err != nil {
		return err
	}
	where := cfg.Deploy.Target()
	hctx, cancel := context.WithTimeout(ctx, helloTimeout)
	defer cancel()
	out, callErr := t.Call(hctx, transport.Call{Args: []string{"hello", cfg.Deploy.Project}})
	h, perr := protocol.ParseHello(out)
	if perr != nil {
		code := exitCode(callErr)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(hctx.Err(), context.DeadlineExceeded):
			return fmt.Errorf("the agent on %s didn't answer within %s", where, helloTimeout)
		case code == 2:
			// An unknown command: an agent from before protocol 2.
			return &protocol.MismatchError{Agent: 1, Where: where}
		case code == 255 && !cfg.Deploy.Local:
			return fmt.Errorf("can't reach %s over ssh (%v); check `ssh %s` works without a prompt", where, callErr, where)
		case code == 127:
			return fmt.Errorf("j-cicd-agent isn't installed on %s (deploy.command: %q not found)", where, cfg.Deploy.Command)
		case callErr != nil:
			return fmt.Errorf("asking the agent on %s for its protocol: %v", where, callErr)
		}
		return fmt.Errorf("asking the agent on %s for its protocol: %v", where, perr)
	}
	if h.Protocol != protocol.Version {
		return &protocol.MismatchError{Agent: h.Protocol, Where: where}
	}
	if h.Project == nil {
		return fmt.Errorf("j-cicd-agent on %s has no project %q in its config (deploy.project names it)", where, cfg.Deploy.Project)
	}
	if err := checkFeatures(cfg, h, where); err != nil {
		return err
	}
	// With a spec, the release brings its own services; the agent's
	// current ones (from its config or the last release) don't apply.
	if cfg.Deploy.AgentSpec == "" {
		if err := checkComponents(cfg, h.Project, where); err != nil {
			return err
		}
	}
	p.opts.Logger.Printf("[preflight] agent on %s: j-cicd-agent %s, protocol %d", where, h.AgentVersion, h.Protocol)

	worst := time.Duration(h.Project.WorstCaseSeconds * float64(time.Second))
	if worst > 0 {
		p.agentGrace = worst + time.Minute
		if timeout := cfg.DeployTimeout(DefaultTimeout); timeout > 0 && timeout < worst {
			p.agentWait = worst + time.Minute
			// Not a warning: raising the wait is always right, and a warning on
			// every deploy only teaches people to skip warnings.
			p.opts.Logger.Printf("[preflight] waiting up to %s for the agent, its worst case on %s (%s: a deploy, its rollback and the pre_swap grace) plus a minute, rather than deploy.timeout (%s)", p.agentWait, where, worst, timeout)
		}
	}
	if j := h.OpenJournal; j != nil {
		if j.InProgress {
			p.warnf("the agent on %s is busy with request %s of %s; this deploy waits for it", where, j.RequestID, cfg.Deploy.Project)
		} else {
			p.warnf("the last deploy of %s on %s (request %s) was interrupted at %s; this deploy will first roll it back", cfg.Deploy.Project, where, j.RequestID, j.Phase)
		}
	}
	return nil
}

// CheckAgent is the handshake on its own, for a plan: it asks the agent
// where cfg deploys whether it can take this deploy, changing nothing,
// and returns why not, with any warnings (an agent busy with another
// request, an interrupted deploy it will roll back first).
func (p *Pipeline) CheckAgent(ctx context.Context, cfg *config.Config) (warnings []string, err error) {
	p.warnings = nil
	err = p.handshake(ctx, cfg)
	return p.warnings, err
}

// checkFeatures checks that the agent supports what this deploy uses
// beyond the protocol.
func checkFeatures(cfg *config.Config, h *protocol.Hello, where string) error {
	var need []string
	if cfg.Deploy.AgentSpec != "" {
		need = append(need, agent.FeatureAgentSpec)
	}
	for _, f := range need {
		if !slices.Contains(h.Features, f) {
			return &AgentTooOldError{Where: where, Version: h.AgentVersion, Feature: f}
		}
	}
	return nil
}

// AgentTooOldError is an agent that speaks the protocol but lacks a
// feature the deploy uses.
type AgentTooOldError struct {
	Where, Version, Feature string
}

func (e *AgentTooOldError) Error() string {
	return fmt.Sprintf("j-cicd-agent %s on %s doesn't support %q, which this deploy uses (deploy.agent_spec); upgrade it with j-cicd deploy j-cicd-vps-agent (or the project that installs the agent there), then deploy again", orDash(e.Version), e.Where, e.Feature)
}

// checkComponents checks that the agent's project deploys what cfg sends:
// the same kind, and a component for every image repository or artifact.
// (The agent always reports both; an empty kind or component list is
// left unchecked.)
func checkComponents(cfg *config.Config, hp *protocol.HelloProject, where string) error {
	kind := protocol.KindImages
	if cfg.Deploy.SendsArtifacts() {
		kind = protocol.KindFiles
	}
	if hp.Kind != "" && hp.Kind != kind {
		return fmt.Errorf("project %q on %s deploys %s, but .cicd.yaml sends %s", hp.Name, where, hp.Kind, kind)
	}
	if len(hp.Components) == 0 {
		return nil
	}
	var have, missing []string
	for _, c := range hp.Components {
		if kind == protocol.KindImages {
			have = append(have, c.Repository)
		} else {
			have = append(have, c.Name)
		}
	}
	if kind == protocol.KindImages {
		for _, img := range cfg.DeployImages() {
			if !slices.Contains(have, img.Repository) {
				missing = append(missing, img.Repository)
			}
		}
	} else {
		for _, a := range cfg.DeployArtifacts() {
			if !slices.Contains(have, a.Name) {
				missing = append(missing, a.Name)
			}
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("project %q on %s has nothing that deploys %s (it has %s; check the agent config against .cicd.yaml)", hp.Name, where, strings.Join(missing, ", "), strings.Join(have, ", "))
	}
	return nil
}

// exitCode is the exit status err reports, -1 if none.
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	if err != nil {
		if s, ok := strings.CutPrefix(err.Error(), "exit status "); ok {
			if n, err := strconv.Atoi(s); err == nil {
				return n
			}
		}
	}
	return -1
}

// warnf logs a warning, and shows it on the progress stream, where it
// would otherwise be lost among hidden output.
func (p *Pipeline) warnf(format string, args ...any) {
	p.opts.Logger.Printf("warning: "+format, args...)
	p.warnings = append(p.warnings, fmt.Sprintf(format, args...))
	if p.opts.Progress != nil {
		fmt.Fprintf(p.opts.Progress, "warning: "+format+"\n", args...)
	}
}
