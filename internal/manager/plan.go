package manager

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"

	"j-cicd/internal/config"
	"j-cicd/internal/pipeline"
	"j-cicd/internal/store"
)

// Plan is what Run would do for a target, worked out without running a
// single step, building or pushing anything, or recording a run.
type Plan struct {
	Project string `json:"project"`
	Dir     string `json:"dir"`
	// Branch is the release branch being built ("" when the project
	// directory is built as it is on disk).
	Branch   string `json:"branch,omitempty"`
	Revision string `json:"revision,omitempty"`
	Dirty    bool   `json:"dirty,omitempty"`
	// Busy is the ID of a run already in progress, which this one would
	// have to wait out or be refused for.
	Busy string `json:"busy_run,omitempty"`
	// Upstream is what the built branch tracks ("" if nothing), and
	// Ahead/Behind how many commits it differs by, as of the last fetch.
	// Without a remote j-cicd builds the local branch whatever these say.
	// With one it builds the remote's copy: Upstream is that copy, Ahead is
	// local commits left out of the build, and Behind is always omitted.
	Upstream string `json:"upstream,omitempty"`
	Ahead    int    `json:"ahead,omitempty"`
	Behind   int    `json:"behind,omitempty"`
	// Remote is the git remote the branch was fetched from: remote:, or
	// the one the local branch tracks ("" for the local branch). Revision is the commit `deploy --commit` pins to.
	Remote string `json:"remote,omitempty"`
	// Ref is the commit-ish a check of a commit checks (check --ref).
	Ref      string   `json:"ref,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	pipeline.Plan

	// stepsOnly marks a check's plan, which has no release to sync or pin.
	stepsOnly bool
}

// Describe returns the plan as text for a person (or an agent) to read.
func (p *Plan) Describe() string {
	var b strings.Builder
	fmt.Fprintf(&b, "plan for %q (nothing was run)\n", p.Project)
	switch {
	case p.Ref != "":
		fmt.Fprintf(&b, "  source:  %s at %s, from a clean checkout with the config committed there\n", p.Ref, p.Revision)
	case p.Branch != "" && p.Remote != "" && p.Revision != "":
		fmt.Fprintf(&b, "  source:  %s/%s at %s (fetched just now), from a clean checkout\n", p.Remote, p.Branch, p.Revision)
	case p.Branch != "" && p.Revision != "":
		fmt.Fprintf(&b, "  source:  local branch %s at %s, from a clean checkout (not origin's copy)\n", p.Branch, p.Revision)
	case p.Revision != "":
		fmt.Fprintf(&b, "  source:  %s as it is on disk, revision %s\n", p.Dir, p.Revision)
	default:
		fmt.Fprintf(&b, "  source:  %s as it is on disk (no git revision)\n", p.Dir)
	}
	switch {
	case p.stepsOnly:
		// A check publishes nothing, so how it relates to a remote
		// doesn't matter.
	case p.Remote != "":
		// Built from the remote itself: only unpushed commits matter, and
		// those come through as a warning.
	case p.Upstream == "" && p.Revision != "":
		fmt.Fprintf(&b, "  sync:    no upstream configured, so there is nothing to compare the local commit with\n")
	case p.Upstream != "" && p.Ahead == 0 && p.Behind == 0:
		fmt.Fprintf(&b, "  sync:    in sync with %s (as of the last fetch)\n", p.Upstream)
	}
	if p.Branch != "" && p.Revision != "" {
		fmt.Fprintf(&b, "  pin:     j-cicd deploy %s --commit %s ships exactly this commit, even if the branch moves\n", p.Project, p.Revision)
	}
	for _, line := range pipeline.DescribeSteps(p.Steps) {
		fmt.Fprintf(&b, "  %s\n", line)
	}
	for _, img := range p.Images {
		fmt.Fprintf(&b, "  image:   %s -> %s [%s] (%s)\n", img.Name, img.Repository, strings.Join(img.Tags, ", "), pipeline.DescribeImage(img))
	}
	for _, a := range p.Artifacts {
		fmt.Fprintf(&b, "  artifact: %s <- %s (must exist after the steps)\n", a.Name, a.Path)
	}
	if d := p.Deploy; d != nil && d.Run != "" {
		fmt.Fprintf(&b, "  deploy:  command %q in %s (no agent; not rolled back automatically)\n", d.Run, orDot(d.Dir))
		if d.Rollback != "" {
			fmt.Fprintf(&b, "  rollback: %q (j-cicd rollback %s)\n", d.Rollback, p.Project)
		}
	} else if d != nil {
		via := "ssh " + d.Host
		if d.Host == config.LocalTarget {
			via = "locally:"
		}
		what := strings.Join(d.Images, " ")
		if len(d.Artifacts) > 0 {
			what = strings.Join(d.Artifacts, " ") + " (sent by sha256 on stdin)"
		}
		fmt.Fprintf(&b, "  deploy:  %s %s deploy %s %s\n", via, d.Command, d.Project, what)
		if d.Compose != "" {
			fmt.Fprintf(&b, "  compose: %s (sent with the release)\n", d.Compose)
		}
		if d.AgentSpec != "" {
			fmt.Fprintf(&b, "  agent spec: %s (sent with the release: its services and pre_swap)\n", d.AgentSpec)
		}
	}
	if d := p.Deploy; d != nil {
		for _, u := range d.Verify {
			fmt.Fprintf(&b, "  verify:  GET %s until it serves this release\n", u)
		}
	}
	for _, s := range p.Skipped {
		fmt.Fprintf(&b, "  skipped: %s\n", s)
	}
	if p.Busy != "" {
		fmt.Fprintf(&b, "  busy:    run %s is in progress for this project\n", p.Busy)
	}
	for _, w := range p.Warnings {
		fmt.Fprintf(&b, "  warning: %s\n", w)
	}
	for _, pr := range p.Problems {
		fmt.Fprintf(&b, "  PROBLEM: %s\n", pr)
	}
	return b.String()
}

// Summary is the plan's key lines for `deploy`, which goes on to run it:
// the commit and where it comes from, the images or files, and the host.
func (p *Plan) Summary() string {
	var b strings.Builder
	rev := p.Revision
	if rev == "" {
		rev = "(no git revision)"
	}
	fmt.Fprintf(&b, "deploying %s at %s", p.Project, rev)
	switch {
	case p.Branch != "" && p.Remote != "":
		fmt.Fprintf(&b, " (%s/%s)", p.Remote, p.Branch)
	case p.Branch != "":
		fmt.Fprintf(&b, " (local branch %s)", p.Branch)
	}
	if d := p.Deploy; d != nil && d.Run != "" {
		fmt.Fprintf(&b, ": command %q in %s", d.Run, orDot(d.Dir))
	} else if d != nil {
		what := strings.Join(d.Images, ", ")
		if len(d.Artifacts) > 0 {
			what = strings.Join(d.Artifacts, ", ")
		}
		host := d.Host
		if host == config.LocalTarget {
			host = "this machine"
		}
		fmt.Fprintf(&b, ": %s to %s", what, host)
	}
	for _, w := range p.Warnings {
		fmt.Fprintf(&b, "\n  warning: %s", w)
	}
	return b.String()
}

// MakePlan works out what Run(t, opts) would do. It takes no lock and
// records nothing; a release branch is checked out into a throwaway
// worktree to read the config and compose file as committed there, so the
// plan is of exactly what a run would build. Problems that would make a
// run fail are in Plan.Problems rather than an error; the error is for a
// config that doesn't load at all (a *ConfigError).
func MakePlan(ctx context.Context, st *store.Store, t Target, opts Options) (*Plan, error) {
	src, err := resolveBuild(ctx, t, opts)
	if err != nil {
		return nil, err
	}
	if src.cfgErr != nil {
		return nil, &ConfigError{Err: src.cfgErr}
	}
	dir, rel := src.dir, src.rel
	plan := &Plan{Project: t.Name, Dir: dir, Revision: src.revision}
	if active, busy, _ := Busy(st, t.Name); busy {
		plan.Busy = active.ID
	}
	if src.relErr != nil {
		plan.Problems = append(plan.Problems, src.relErr.Error())
		return plan, nil
	}
	if rel != nil {
		plan.Branch, plan.Remote = rel.branch, rel.remote
	}
	plan.Dirty = rel == nil && strings.HasSuffix(plan.Revision, "-dirty")
	if s, ok := releaseSync(ctx, dir, rel); ok {
		plan.Upstream, plan.Ahead, plan.Behind = s.Upstream, s.Ahead, s.Behind
		if rel != nil && rel.remote != "" {
			// The build is the remote's copy, so the local branch being
			// behind it says nothing about staleness; only ahead matters.
			plan.Behind = 0
		}
		if note := syncNote(rel, s); note != "" {
			plan.Warnings = append(plan.Warnings, note)
		}
	}

	env := &runEnv{out: io.Discard, log: log.New(io.Discard, "", 0), run: &store.Run{}}
	snapDir := filepath.Join(st.Root(), "plans", fmt.Sprintf("%s-%d", t.Name, os.Getpid()))
	prep, err := prepare(ctx, src, snapDir, env)
	if err != nil {
		return nil, err
	}
	defer prep.cleanup()
	plan.Warnings = append(plan.Warnings, env.warnings...)

	reuse := newReuser(st, t.Name, checkoutTree(ctx, prep), "", prep.cfg, opts.NoReuse)
	var agentOut bytes.Buffer
	p := pipeline.New(prep.dir, pipeline.Options{
		Push: opts.Push, Deploy: opts.Deploy, Revision: plan.Revision, Reuse: reuse.reuse,
		Runner: runnerFor(opts, &agentOut), Logger: log.New(io.Discard, "", 0),
	})
	plan.Plan = p.Plan(prep.cfg)
	if d := plan.Plan.Deploy; d != nil && d.Run == "" {
		// The agent's own answer, read-only, so a deploy it can't take
		// (too old, unknown project, unreachable) shows before any build.
		warnings, err := p.CheckAgent(ctx, prep.cfg)
		plan.Warnings = append(plan.Warnings, warnings...)
		if err != nil {
			plan.Problems = append(plan.Problems, "cannot deploy this build: "+err.Error())
		}
	}
	return plan, nil
}

func orDot(dir string) string {
	if dir == "" {
		return "."
	}
	return dir
}
