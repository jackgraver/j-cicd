package pipeline

import (
	"context"
	"fmt"
	"time"

	"j-cicd/internal/config"
)

// statusTimeout bounds asking the agent for its status: it only reads the
// agent's state file, so anything longer is a host that isn't answering.
const statusTimeout = 2 * time.Minute

// AgentStatus asks the deploy host's agent what it has deployed for the
// project and what a rollback would put back (`j-cicd-agent status`),
// over the same path as a deploy. It changes nothing, so `rollback --plan`
// can show what a rollback would do. It returns the agent's report as the
// agent printed it.
func (p *Pipeline) AgentStatus(ctx context.Context, cfg *config.Config) (string, error) {
	if cfg.Deploy == nil {
		return "", fmt.Errorf("%q has no deploy: section, so there is nothing to roll back", cfg.Name)
	}
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	name, args := agentCommand(cfg.Deploy, "status")
	out, err := p.opts.Runner.Output(ctx, "", name, args...)
	if err != nil {
		return string(out), fmt.Errorf("asking the agent on %s for its status: %w", cfg.Deploy.Target(), err)
	}
	return string(out), nil
}
