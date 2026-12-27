package manager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"j-cicd/internal/config"
	"j-cicd/internal/pipeline"
	"j-cicd/internal/store"
)

// MergePlan is what `merge` would do for a pull request, worked out without
// running a step, merging anything or recording a run.
type MergePlan struct {
	Project string `json:"project"`
	PR      int    `json:"pr"`
	Title   string `json:"title,omitempty"`
	URL     string `json:"url,omitempty"`
	// HeadBranch is the PR's branch, Head the commit that would be tested
	// (and that GitHub must still have when it merges).
	HeadBranch string `json:"head_branch,omitempty"`
	Head       string `json:"head,omitempty"`
	Remote     string `json:"remote,omitempty"`
	// Base is the branch it merges into, BaseCommit that branch's commit
	// as fetched just now.
	Base       string `json:"base,omitempty"`
	BaseCommit string `json:"base_commit,omitempty"`
	Method     string `json:"method"`
	// MergesCleanly is whether the head merges into BaseCommit without
	// conflicts.
	MergesCleanly bool `json:"merges_cleanly"`
	// With are the other projects of the repository tested too (--with).
	With []string `json:"with,omitempty"`
	// Steps are the steps of the config in the merged tree: what would run.
	// Those of a With project follow, named <project>/<step>.
	Steps []pipeline.PlanStep `json:"steps"`
	// Deploy is whether the merge commit would be deployed after (--deploy).
	Deploy bool `json:"deploy,omitempty"`
	// Warnings name the projects the PR changes that wouldn't be tested.
	Warnings []string `json:"warnings,omitempty"`
	Problems []string `json:"problems,omitempty"`
}

// PlanMerge works out what Merge would do. A PR that would be refused
// comes back as a plan with Problems, not an error; errors are for what
// stops it from being planned at all (a config that doesn't load, gh
// failing).
func PlanMerge(ctx context.Context, st *store.Store, t Target, number int, method string, deploy bool, opts Options) (*MergePlan, error) {
	p := &MergePlan{Project: t.Name, PR: number, Method: method, Deploy: deploy, Steps: []pipeline.PlanStep{}}
	m, err := setupMerge(ctx, st, t, number, opts)
	if m != nil && m.cleanup != nil {
		defer m.cleanup()
	}
	if m != nil {
		p.Remote = m.remote
		if m.pr.Number != 0 {
			p.Title, p.URL, p.HeadBranch, p.Head, p.Base = m.pr.Title, m.pr.URL, m.pr.HeadRefName, m.pr.HeadRefOid, m.pr.BaseRefName
		}
	}
	if errors.Is(err, ErrRefused) {
		p.Problems = append(p.Problems, strings.TrimPrefix(err.Error(), ErrRefused.Error()+": "))
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	p.Head, p.BaseCommit = m.head, m.base
	p.With, p.Warnings = m.withNames(), m.warnings

	tree, conflicts, err := mergeTree(ctx, m.dir, m.base, m.head)
	switch {
	case err != nil:
		return nil, err
	case conflicts:
		p.Problems = append(p.Problems, fmt.Sprintf("PR #%d doesn't merge cleanly into %s/%s at %s: rebase or merge %s into it first", number, m.remote, m.pr.BaseRefName, short(m.base), m.pr.BaseRefName))
		return p, nil
	}
	p.MergesCleanly = true

	cfg, err := mergedConfig(ctx, m, m.dir, m.configPath, m.prefix, tree)
	if err != nil {
		p.Problems = append(p.Problems, err.Error())
		return p, nil
	}
	p.Steps = append(p.Steps, pipeline.PlanSteps(cfg, nil)...)
	if len(p.Steps) == 0 {
		p.Problems = append(p.Problems, "the merged config has no steps:, so nothing would be tested before merging")
	}
	for _, s := range m.with {
		cfg, err := mergedConfig(ctx, m, s.Dir, s.ConfigPath, s.prefix, tree)
		if err == nil {
			cfg, err = siblingSteps(s.Name, cfg)
		}
		if err != nil {
			p.Problems = append(p.Problems, err.Error())
			continue
		}
		p.Steps = append(p.Steps, pipeline.PlanSteps(cfg, nil)...)
	}
	return p, nil
}

// Describe returns the plan as text for a person (or an agent) to read.
func (p *MergePlan) Describe() string {
	var b strings.Builder
	fmt.Fprintf(&b, "plan for merging PR #%d of %q (nothing was run)\n", p.PR, p.Project)
	if p.Title != "" {
		fmt.Fprintf(&b, "  pr:      %s (%s)\n", p.Title, p.URL)
	}
	if p.Head != "" {
		fmt.Fprintf(&b, "  head:    %s at %s\n", p.HeadBranch, short(p.Head))
	}
	if p.BaseCommit != "" {
		fmt.Fprintf(&b, "  base:    %s/%s at %s (fetched just now)\n", p.Remote, p.Base, short(p.BaseCommit))
	}
	if p.MergesCleanly {
		fmt.Fprintf(&b, "  merge:   merges cleanly; the steps run on the merge result in a clean checkout\n")
	}
	for _, line := range pipeline.DescribeSteps(p.Steps) {
		fmt.Fprintf(&b, "  %s\n", line)
	}
	if len(p.Problems) == 0 {
		fmt.Fprintf(&b, "  then:    if they pass and %s hasn't moved (else tested once more on it), GitHub merges it (%s, pinned to head %s)\n", p.Base, p.Method, short(p.Head))
		if p.Deploy {
			fmt.Fprintf(&b, "  deploy:  then j-cicd deploy %s, pinned to the merge commit\n", p.Project)
		}
	}
	for _, warning := range p.Warnings {
		fmt.Fprintf(&b, "  WARNING: %s\n", warning)
	}
	for _, problem := range p.Problems {
		fmt.Fprintf(&b, "  PROBLEM: %s\n", problem)
	}
	return b.String()
}

// mergeTree merges head into base without a working tree and returns the
// resulting tree. Exit status 1 is conflicts; anything else is an error.
func mergeTree(ctx context.Context, dir, base, head string) (tree string, conflicts bool, err error) {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "merge-tree", "--write-tree", "--no-messages", base, head)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil {
		tree, _, _ = strings.Cut(strings.TrimSpace(string(out)), "\n")
		return tree, false, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", true, nil
	}
	return "", false, fmt.Errorf("git merge-tree: %s", strings.TrimSpace(stderr.String()+" "+err.Error()))
}

// mergedConfig loads the config of the project in dir (at prefix in its
// repository) as it would be in the merged tree, unless
// it lives outside the project (--config elsewhere), which is loaded as is.
func mergedConfig(ctx context.Context, m *mergeSetup, dir, configPath, prefix, tree string) (*config.Config, error) {
	inside, err := filepath.Rel(dir, configPath)
	if err != nil || inside == ".." || strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
		return config.Load(configPath, m.headRev)
	}
	treePath := path.Join(prefix, filepath.ToSlash(inside))
	data, err := git(ctx, m.dir, "show", tree+":"+treePath)
	if err != nil {
		return nil, fmt.Errorf("the merged tree has no %s", treePath)
	}
	f, err := os.CreateTemp("", "j-cicd-merge-*.yaml")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(data + "\n"); err != nil {
		f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	cfg, err := config.Load(f.Name(), m.headRev)
	if err != nil {
		// Name the file in the tree, not the temporary copy.
		return nil, fmt.Errorf("the merged %s doesn't load: %s", treePath, strings.ReplaceAll(err.Error(), f.Name(), treePath))
	}
	return cfg, nil
}
