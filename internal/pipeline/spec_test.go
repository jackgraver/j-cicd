package pipeline

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"j-cicd/internal/config"
	"j-cicd/internal/protocol"
)

const testSpec = `services:
  - {name: backend, image_var: BACKEND_IMAGE, repository: ghcr.io/o/be}
  - {name: frontend, image_var: FRONTEND_IMAGE, repository: ghcr.io/o/fe}
`

func specDir(t *testing.T, spec string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func specPipeline(dir string, runner *fakeRunner) *Pipeline {
	return New(dir, Options{Push: true, Deploy: true, Revision: rev, Runner: runner, Logger: log.New(io.Discard, "", 0)})
}

func TestDeploySendsTheAgentSpec(t *testing.T) {
	runner := &fakeRunner{}
	cfg := deployConfig(t, &config.Deploy{Host: "vps", AgentSpec: "agent.yaml"})
	if _, err := specPipeline(specDir(t, testSpec), runner).Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	req, payload := runner.agent.Last()
	if req == nil || req.AgentSpec == nil || payload[req.AgentSpec.Path] != testSpec {
		t.Fatalf("request = %+v, payload %v", req, payload)
	}
}

// A spec the agent would refuse fails the preflight, before the handshake
// and any build.
func TestBadAgentSpecFailsThePreflight(t *testing.T) {
	for name, spec := range map[string]string{
		"unmapped image": "services: [{name: backend, image_var: B_IMAGE, repository: ghcr.io/o/be}]\n",
		"typo":           testSpec + "pre_swp: {}\n",
	} {
		runner := &fakeRunner{}
		cfg := deployConfig(t, &config.Deploy{Host: "vps", AgentSpec: "agent.yaml"})
		_, err := specPipeline(specDir(t, spec), runner).Run(context.Background(), cfg)
		var se *StageError
		if !errors.As(err, &se) || se.Kind != KindPreflight || !strings.Contains(err.Error(), "deploy.agent_spec agent.yaml") || len(runner.calls) != 0 {
			t.Errorf("%s: err = %v, calls %v", name, err, runner.calls)
		}
	}
}

func TestAgentWithoutSpecSupportIsTooOld(t *testing.T) {
	runner := &fakeRunner{}
	runner.agent.Hello = helloFor(protocol.KindImages, 60, bothImages...)
	cfg := deployConfig(t, &config.Deploy{Host: "vps", AgentSpec: "agent.yaml"})
	_, err := specPipeline(specDir(t, testSpec), runner).Run(context.Background(), cfg)
	var old *AgentTooOldError
	if !errors.As(err, &old) || !strings.Contains(err.Error(), "j-cicd deploy j-cicd-vps-agent") || len(runner.calls) != 1 {
		t.Errorf("err = %v, calls %v", err, runner.calls)
	}
	// Without a spec the same agent is fine.
	runner = &fakeRunner{}
	runner.agent.Hello = helloFor(protocol.KindImages, 60, bothImages...)
	if err := runWith(t, runner, deployConfig(t, &config.Deploy{Host: "vps"}), deployAll); err != nil {
		t.Errorf("without a spec: %v", err)
	}
}

// The agent's current services are the old release's; with a spec the
// release brings its own, so they aren't checked against .cicd.yaml.
func TestSpecDeploySkipsTheAgentsCurrentComponents(t *testing.T) {
	runner := &fakeRunner{}
	h := helloFor(protocol.KindImages, 60, bothImages[0])
	h.Features = []string{"agent_spec"}
	runner.agent.Hello = h
	cfg := deployConfig(t, &config.Deploy{Host: "vps", AgentSpec: "agent.yaml"})
	if _, err := specPipeline(specDir(t, testSpec), runner).Run(context.Background(), cfg); err != nil {
		t.Errorf("err = %v", err)
	}
}

func TestCheckAgentForAPlan(t *testing.T) {
	runner := &fakeRunner{}
	h := helloFor(protocol.KindImages, 60, bothImages...)
	h.OpenJournal = &protocol.Journal{RequestID: "r0", Phase: protocol.PhaseApplying}
	runner.agent.Hello = h
	cfg := deployConfig(t, &config.Deploy{Host: "vps", AgentSpec: "agent.yaml"})
	warnings, err := specPipeline(specDir(t, testSpec), runner).CheckAgent(context.Background(), cfg)
	if err == nil || len(warnings) != 0 {
		t.Errorf("too-old agent: warnings %v, err %v", warnings, err)
	}
	h.Features = []string{"agent_spec"}
	warnings, err = specPipeline(specDir(t, testSpec), runner).CheckAgent(context.Background(), cfg)
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], "interrupted") {
		t.Errorf("warnings %v, err %v", warnings, err)
	}
	if len(runner.agent.Requests) != 0 {
		t.Errorf("a plan sent requests: %+v", runner.agent.Requests)
	}
}
