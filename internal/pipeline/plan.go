package pipeline

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"j-cicd/internal/config"
)

// Plan is what a run with these options would do, worked out without
// running anything: no command executes, nothing is built, pushed or
// deployed.
type Plan struct {
	Steps  []PlanStep  `json:"steps"`
	Images []PlanImage `json:"images"`
	// Artifacts are the files the steps must produce.
	Artifacts []PlanArtifact `json:"artifacts,omitempty"`
	// Deploy is nil when the run wouldn't deploy (no deploy: section,
	// a build rather than a deploy); Skipped then says why.
	Deploy  *PlanDeploy `json:"deploy,omitempty"`
	Skipped []string    `json:"skipped,omitempty"`
	// Problems are things that would make the run fail or be refused.
	Problems []string `json:"problems,omitempty"`
}

// PlanStep is one shell step.
type PlanStep struct {
	Name string `json:"name"`
	Run  string `json:"run"`
	Dir  string `json:"dir,omitempty"`
	// Group is the step's group: (consecutive steps with the same one run
	// at the same time).
	Group string `json:"group,omitempty"`
	// Reuse is the step's reuse: window, if it has one.
	Reuse string `json:"reuse,omitempty"`
	// ReusedFrom is the run whose pass would be reused if the run started
	// now, and ReuseNote says so; the window may lapse before it does.
	ReusedFrom string `json:"reused_from,omitempty"`
	ReuseNote  string `json:"-"`
	// reuseChecked is whether earlier passes were looked for at all.
	reuseChecked bool
}

// PlanSteps are cfg's steps as a plan lists them, with what reuse (if
// set) says about each.
func PlanSteps(cfg *config.Config, reuse func(*config.Step) StepReuse) []PlanStep {
	var steps []PlanStep
	for i := range cfg.Steps {
		s := &cfg.Steps[i]
		ps := PlanStep{Name: s.Name, Run: s.Run, Dir: s.Dir, Group: s.Group}
		if s.Reuse != nil {
			ps.Reuse = shortDuration(s.Reuse.Duration)
		}
		if reuse != nil {
			r := reuse(s)
			ps.ReusedFrom, ps.ReuseNote, ps.reuseChecked = r.From, r.Note, true
		}
		steps = append(steps, ps)
	}
	return steps
}

// DescribeSteps is the plan's text lines for steps, one per step
// ("step 2:  vet: go vet ./..."), marking the steps that run at the same
// time.
func DescribeSteps(steps []PlanStep) []string {
	var lines []string
	for i, s := range steps {
		line := fmt.Sprintf("step %d:  %s: %s", i+1, s.Name, s.Run)
		if s.Group != "" {
			n := 0
			for _, o := range steps {
				if o.Group == s.Group {
					n++
				}
			}
			if n > 1 {
				line += fmt.Sprintf("  [parallel group %s: runs alongside the other %d]", s.Group, n-1)
			} else {
				line += fmt.Sprintf("  [group %s: the only step in it, so it runs alone]", s.Group)
			}
		}
		switch {
		case s.ReusedFrom != "":
			line += fmt.Sprintf("  [reused: %s]", s.ReuseNote)
		case s.Reuse != "" && s.reuseChecked:
			line += fmt.Sprintf("  [reuse within %s: no pass to reuse, so it runs]", s.Reuse)
		case s.Reuse != "":
			line += fmt.Sprintf("  [reuse within %s]", s.Reuse)
		}
		lines = append(lines, line)
	}
	return lines
}

// PlanImage is one image build.
type PlanImage struct {
	Name       string   `json:"name"`
	Repository string   `json:"repository"`
	Tags       []string `json:"tags"`
	Dockerfile string   `json:"dockerfile"`
	Push       bool     `json:"push"`
	// After is the step after which the image is built, alongside the
	// steps that follow; omitted, it is built once every step has passed.
	// Either way it is pushed only once every step has passed.
	After string `json:"after,omitempty"`
}

// DescribeImage is the plan's text for when img is built and pushed:
// "build after step stamp, push after all steps".
func DescribeImage(img PlanImage) string {
	when := "build after all steps"
	if img.After != "" {
		when = "build after step " + img.After
	}
	switch {
	case !img.Push:
		return when
	case img.After != "":
		return when + ", push after all steps"
	}
	return when + ", then push"
}

// PlanArtifact is one file the steps must leave behind.
type PlanArtifact struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// PlanDeploy is the deploy stage.
type PlanDeploy struct {
	// Host is the ssh destination, or "local" for a local deploy.
	Host    string   `json:"host"`
	Project string   `json:"project"`
	Command string   `json:"command"`
	Images  []string `json:"images"`
	// Artifacts are the files sent instead of images, as name=path; their
	// hashes are known only once the steps have built them.
	Artifacts []string `json:"artifacts,omitempty"`
	// Compose is the compose file sent along, if any.
	Compose string `json:"compose_file,omitempty"`
	// AgentSpec is the agent spec sent along, if any.
	AgentSpec string `json:"agent_spec,omitempty"`
	// Run, Dir and Rollback are a command deploy's (Host is then
	// "command").
	Run      string `json:"run,omitempty"`
	Dir      string `json:"dir,omitempty"`
	Rollback string `json:"rollback,omitempty"`
	// Verify are the URLs checked after the deploy.
	Verify []string `json:"verify,omitempty"`
}

// Plan describes what Run(cfg) would do with the pipeline's options.
func (p *Pipeline) Plan(cfg *config.Config) Plan {
	var plan Plan
	plan.Steps = PlanSteps(cfg, p.opts.Reuse)
	for _, img := range cfg.Images {
		plan.Images = append(plan.Images, PlanImage{
			Name: img.Label(), Repository: img.Repository, Tags: img.Tags,
			Dockerfile: filepath.ToSlash(img.Dockerfile), Push: p.opts.Push, After: img.After,
		})
	}
	for _, a := range cfg.Artifacts {
		plan.Artifacts = append(plan.Artifacts, PlanArtifact{Name: a.Name, Path: filepath.ToSlash(a.Path)})
	}

	switch {
	case cfg.Deploy == nil:
	case !p.opts.Push || !p.opts.Deploy:
		plan.Skipped = append(plan.Skipped, "deploy (build: use deploy to deploy)")
	default:
		refs, err := p.deployRefs(cfg)
		if err != nil {
			plan.Problems = append(plan.Problems, "cannot deploy this build: "+err.Error())
			break
		}
		var verify []string
		for _, v := range cfg.Deploy.Verify {
			verify = append(verify, expandRevision(v.URL, p.opts.Revision))
		}
		var arts []string
		for _, a := range cfg.DeployArtifacts() {
			arts = append(arts, a.Name+"="+filepath.ToSlash(a.Path))
		}
		if d := cfg.Deploy; d.IsCommand() {
			plan.Deploy = &PlanDeploy{Verify: verify, Host: d.Target(), Run: d.Run, Dir: filepath.ToSlash(d.Dir), Rollback: d.Rollback}
			break
		}
		plan.Deploy = &PlanDeploy{Verify: verify,
			Host: cfg.Deploy.Target(), Project: cfg.Deploy.Project, Command: strings.TrimSpace(cfg.Deploy.Command),
			Images: refs, Artifacts: arts, Compose: cfg.Deploy.ComposeFile, AgentSpec: cfg.Deploy.AgentSpec,
		}
	}
	return plan
}

// shortDuration is d without zero units: "6h", not "6h0m0s".
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
