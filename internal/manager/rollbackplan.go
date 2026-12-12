package manager

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"j-cicd/internal/config"
	"j-cicd/internal/pipeline"
)

// RollbackPlan is what Rollback would do, found out without changing
// anything: where it would run and what the agent there reports as
// deployed and as the release a rollback goes back to.
type RollbackPlan struct {
	Project string `json:"project"`
	// Host is the deploy target (an ssh destination, or "local").
	Host string `json:"host,omitempty"`
	// Command is a command deploy's rollback: command, run in Dir.
	Command string `json:"command,omitempty"`
	Dir     string `json:"dir,omitempty"`
	// Status is `j-cicd-agent status <project>` as the agent printed it.
	Status   string   `json:"agent_status,omitempty"`
	Problems []string `json:"problems,omitempty"`
}

// PlanRollback asks t's deploy host what a rollback would revert to. A
// config that doesn't load is a *ConfigError; a host that can't be asked
// is a problem in the plan, with whatever the agent said.
func PlanRollback(ctx context.Context, t Target, opts Options) (*RollbackPlan, error) {
	_, configPath, err := absPaths(t)
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(configPath, "")
	if err != nil {
		return nil, &ConfigError{Err: err}
	}
	plan := &RollbackPlan{Project: t.Name}
	if cfg.Deploy == nil {
		plan.Problems = append(plan.Problems, fmt.Sprintf("%q has no deploy: section, so there is nothing to roll back", cfg.Name))
		return plan, nil
	}
	plan.Host = cfg.Deploy.Target()
	if d := cfg.Deploy; d.IsCommand() {
		if d.Rollback == "" {
			plan.Problems = append(plan.Problems, fmt.Sprintf("%q's deploy has no rollback: command; set deploy.rollback, or redeploy an earlier commit with j-cicd deploy %s --commit <rev>", cfg.Name, cfg.Name))
		}
		plan.Command, plan.Dir = d.Rollback, filepath.ToSlash(d.Dir)
		return plan, nil
	}
	var stderr bytes.Buffer
	p := pipeline.New(t.Dir, pipeline.Options{Runner: runnerFor(opts, &stderr)})
	plan.Status, err = p.AgentStatus(ctx, cfg)
	if err != nil {
		msg := err.Error()
		if s := strings.TrimSpace(stderr.String()); s != "" {
			msg += ": " + s
		}
		plan.Problems = append(plan.Problems, msg)
	}
	return plan, nil
}

// Describe returns the plan as text for a person (or an agent) to read.
func (p *RollbackPlan) Describe() string {
	var b strings.Builder
	fmt.Fprintf(&b, "rollback plan for %q (nothing was changed)\n", p.Project)
	if p.Host != "" {
		fmt.Fprintf(&b, "  host:    %s\n", p.Host)
	}
	if p.Command != "" {
		fmt.Fprintf(&b, "  command: %s (in %s of the project dir as it is on disk; running it again undoes it only if the command does)\n", p.Command, orDot(p.Dir))
	}
	if s := strings.TrimRight(p.Status, "\n"); s != "" {
		b.WriteString("  agent status (a rollback puts each service the last deploy changed back on PREVIOUS):\n")
		for _, line := range strings.Split(s, "\n") {
			fmt.Fprintf(&b, "    %s\n", line)
		}
	}
	for _, pr := range p.Problems {
		fmt.Fprintf(&b, "  PROBLEM: %s\n", pr)
	}
	return b.String()
}
