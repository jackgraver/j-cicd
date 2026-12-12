package pipeline

import (
	"context"
	"errors"
	"io"
	"log"
	"strings"
	"testing"
	"time"

	"j-cicd/internal/config"
	"j-cicd/internal/protocol"
)

func helloFor(kind protocol.Kind, worst float64, comps ...protocol.HelloComponent) *protocol.Hello {
	return &protocol.Hello{Protocol: protocol.Version, AgentVersion: "abc", Project: &protocol.HelloProject{
		Name: "demo", Kind: kind, Components: comps, TimeoutSeconds: worst / 2, WorstCaseSeconds: worst,
	}}
}

var bothImages = []protocol.HelloComponent{{Name: "backend", Repository: "ghcr.io/o/be"}, {Name: "frontend", Repository: "ghcr.io/o/fe"}}

// A deploy the agent can't carry out fails in the preflight, before any
// step, build or push.
func TestHandshakeFailsBeforeBuilding(t *testing.T) {
	cases := map[string]struct {
		setup func(*fakeRunner)
		want  string
	}{
		"agent from before the handshake": {func(r *fakeRunner) { r.agent.OldAgent = true },
			"agent on vps speaks protocol 1, this j-cicd speaks 2: upgrade j-cicd-agent on vps"},
		"newer agent": {func(r *fakeRunner) { r.agent.Hello = &protocol.Hello{Protocol: 3} },
			"speaks protocol 3"},
		"unknown project": {func(r *fakeRunner) { r.agent.Hello = &protocol.Hello{Protocol: protocol.Version} },
			`no project "demo" in its config`},
		"files project": {func(r *fakeRunner) { r.agent.Hello = helloFor(protocol.KindFiles, 60) },
			"deploys files, but .cicd.yaml sends images"},
		"untracked repository": {func(r *fakeRunner) { r.agent.Hello = helloFor(protocol.KindImages, 60, bothImages[0]) },
			"nothing that deploys ghcr.io/o/fe"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			runner := &fakeRunner{}
			tc.setup(runner)
			err := runWith(t, runner, deployConfig(t, &config.Deploy{Host: "vps"}), deployAll)
			var se *StageError
			if !errors.As(err, &se) || se.Kind != KindPreflight || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a preflight failure mentioning %q", err, tc.want)
			}
			if len(runner.calls) != 1 {
				t.Errorf("ran %q after the handshake failed", runner.calls)
			}
		})
	}
	var me *protocol.MismatchError
	runner := &fakeRunner{}
	runner.agent.OldAgent = true
	if err := runWith(t, runner, deployConfig(t, &config.Deploy{Host: "vps"}), deployAll); !errors.As(err, &me) || me.Agent != 1 {
		t.Errorf("err = %v, want a MismatchError", err)
	}
}

func TestHandshakeBudgetsAndWarnings(t *testing.T) {
	runner := &fakeRunner{}
	h := helloFor(protocol.KindImages, 1800, bothImages...)
	h.OpenJournal = &protocol.Journal{RequestID: "old-run", Phase: protocol.PhaseApplying}
	runner.agent.Hello = h
	cfg := deployConfig(t, &config.Deploy{Host: "vps", Timeout: &config.Duration{Duration: 5 * time.Minute}})
	var progress, logged strings.Builder
	p := New("/proj", Options{Push: true, Deploy: true, Revision: rev, Runner: runner, Logger: log.New(&logged, "", 0), Progress: &progress})
	if _, err := p.Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if p.agentWait != 31*time.Minute || p.agentGrace != 31*time.Minute {
		t.Errorf("wait %s, grace %s", p.agentWait, p.agentGrace)
	}
	out := progress.String()
	if strings.Contains(out, "deploy.timeout") ||
		!strings.Contains(out, "was interrupted at applying; this deploy will first roll it back") {
		t.Errorf("progress:\n%s", out)
	}
	if !strings.Contains(logged.String(), "waiting up to 31m0s for the agent") {
		t.Errorf("log:\n%s", logged.String())
	}
}

func TestRollbackHandshakes(t *testing.T) {
	_, cfg := artifactProject(t, nil, &config.Deploy{Host: "vps"})
	runner := &fakeRunner{}
	runner.agent.OldAgent = true
	err := New("/proj", Options{Runner: runner, Logger: log.New(io.Discard, "", 0)}).Rollback(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "upgrade j-cicd-agent on vps") {
		t.Fatalf("err = %v", err)
	}
	if req, _ := runner.agent.Last(); req != nil {
		t.Errorf("sent %+v to an old agent", req)
	}
}
