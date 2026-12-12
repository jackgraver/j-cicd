package agent

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
)

// v2Spec maps the services to new image variables and adds a pre_swap: a
// release whose agent settings differ from the host config's.
const v2Spec = `services:
  - {name: backend, image_var: BE_IMAGE, repository: ghcr.io/o/be}
  - {name: frontend, image_var: FE_IMAGE, repository: ghcr.io/o/fe}
pre_swap:
  service: backend
  command: [/app/migrate, up]
`

func deployWithSpec(t *testing.T, a *Agent, refs []string, spec string) {
	t.Helper()
	if res := a.Do(context.Background(), Request{Operation: OpDeploy, Project: "st", Images: refs, Spec: []byte(spec)}); res.Err != nil {
		t.Fatalf("deploy %v with spec: %v", refs, res.Err)
	}
}

func TestParseSpec(t *testing.T) {
	s, err := ParseSpec([]byte(v2Spec))
	if err != nil || len(s.Services) != 2 || s.PreSwap == nil || s.PreSwap.Service != "backend" {
		t.Fatalf("spec = %+v, err %v", s, err)
	}
	for name, tc := range map[string]struct{ body, want string }{
		"empty":           {"", "empty"},
		"unknown key":     {"services: []\nservice: x\n", "service"},
		"no services":     {"pre_swap: {service: be, command: [x]}\n", "at least one service"},
		"pre_swap target": {"services: [{name: be, image_var: B, repository: r}]\npre_swap: {service: db, command: [x]}\n", "pre_swap"},
		"host-only key":   {"services: [{name: be, image_var: B, repository: r}]\npre_deploy: x\n", "pre_deploy"},
	} {
		if _, err := ParseSpec([]byte(tc.body)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, tc.want)
		}
	}
}

func TestDeployWithSpecUsesItsServicesAndPreSwap(t *testing.T) {
	cfg, docker := testConfig(t), &fakeDocker{}
	cfg.Projects[0].Services = nil
	a := testAgent(cfg, docker)
	deployWithSpec(t, a, []string{beV1, feV1}, v2Spec)

	if got := docker.running["BE_IMAGE"]; got != beV1Digest {
		t.Errorf("BE_IMAGE = %q, want %s (the spec's variable); running %v", got, beV1Digest, docker.running)
	}
	if !slices.Contains(docker.steps(), "pre_swap") {
		t.Errorf("steps = %v, want the spec's pre_swap", docker.steps())
	}
	ref := "sha256:" + composeHash(v2Spec)
	if c := state(t, cfg).Components[SpecComponent]; c == nil || c.Current.Ref != ref {
		t.Errorf("spec state = %+v", c)
	}
	if data, err := os.ReadFile(specFiles.path(cfg.StateDir, "st", hexOf(ref))); err != nil || string(data) != v2Spec {
		t.Errorf("stored spec = %q, %v", data, err)
	}
}

func TestDeployWithoutServicesAnywhereIsRefused(t *testing.T) {
	cfg, docker := testConfig(t), &fakeDocker{}
	cfg.Projects[0].Services = nil
	res := testAgent(cfg, docker).Do(context.Background(), Request{Operation: OpDeploy, Project: "st", Images: []string{beV1}})
	if res.Outcome != OutcomeRefused || !strings.Contains(res.Error, "deploy.agent_spec") || len(docker.calls) != 0 {
		t.Errorf("outcome %s, error %q, calls %v", res.Outcome, res.Error, docker.calls)
	}
}

func TestSpecOnlyChangeAppliesToEveryDeployedService(t *testing.T) {
	cfg, docker := testConfig(t), &fakeDocker{}
	a := testAgent(cfg, docker)
	deploy(t, a, []string{beV1, feV1}, "")
	docker.calls = nil

	deployWithSpec(t, a, []string{beV1}, v2Spec) // same digests, new settings
	ups := docker.composeCalls("up")
	if len(ups) != 1 || !strings.Contains(ups[0], "BE_IMAGE="+beV1Digest) || !strings.Contains(ups[0], "FE_IMAGE="+feV1Digest) {
		t.Errorf("up = %q, want both services brought up with the spec's variables", ups)
	}
}

// The case the spec exists for: rolling back to a release from before the
// switch runs it with the host config's settings, not the new release's.
func TestRollbackToAReleaseWithoutSpecUsesTheHostConfig(t *testing.T) {
	cfg, docker := testConfig(t), &fakeDocker{}
	a := testAgent(cfg, docker)
	deploy(t, a, []string{beV1, feV1}, "")
	deployWithSpec(t, a, []string{beV2, feV1}, v2Spec)
	docker.calls = nil

	if err := a.Rollback(context.Background(), "st"); err != nil {
		t.Fatal(err)
	}
	if got := docker.running["BACKEND_IMAGE"]; got != beV1Digest {
		t.Errorf("BACKEND_IMAGE = %q, want %s; running %v", got, beV1Digest, docker.running)
	}
	if slices.Contains(docker.steps(), "pre_swap") {
		t.Errorf("steps = %v: the old release has no pre_swap", docker.steps())
	}
	if c := state(t, cfg).Components[SpecComponent]; c.Current.Ref != "" || c.Previous.Ref != "sha256:"+composeHash(v2Spec) {
		t.Errorf("spec state = %+v", c)
	}

	// Undoing the rollback brings the spec back with the release.
	docker.calls = nil
	if err := a.Rollback(context.Background(), "st"); err != nil {
		t.Fatal(err)
	}
	if got := docker.running["BE_IMAGE"]; got != beV2Digest || !slices.Contains(docker.steps(), "pre_swap") {
		t.Errorf("BE_IMAGE = %q, steps %v", got, docker.steps())
	}
}

func TestBadSpecIsRefusedBeforeAnythingRuns(t *testing.T) {
	cfg, docker := testConfig(t), &fakeDocker{}
	res := testAgent(cfg, docker).Do(context.Background(), Request{Operation: OpDeploy, Project: "st", Images: []string{beV1},
		Spec: []byte("services: [{name: other, image_var: O_IMAGE, repository: ghcr.io/o/other}]\n")})
	if res.Outcome != OutcomeRefused || !strings.Contains(res.Error, "no service for repository ghcr.io/o/be") || len(docker.calls) != 0 {
		t.Errorf("outcome %s, error %q, calls %v", res.Outcome, res.Error, docker.calls)
	}
}

func TestHelloReportsFeaturesAndTheCommittedSpec(t *testing.T) {
	cfg, docker := testConfig(t), &fakeDocker{}
	cfg.Projects[0].Services = nil
	a := testAgent(cfg, docker)
	h, err := a.Hello("st", "v")
	if err != nil || !slices.Contains(h.Features, FeatureAgentSpec) || len(h.Project.Components) != 0 {
		t.Fatalf("hello before any deploy = %+v, err %v", h, err)
	}
	deployWithSpec(t, a, []string{beV1, feV1}, v2Spec)
	h, _ = a.Hello("st", "v")
	if len(h.Project.Components) != 2 || h.Project.Components[0].Repository != "ghcr.io/o/be" {
		t.Errorf("components = %+v, want the deployed spec's services", h.Project.Components)
	}
}
