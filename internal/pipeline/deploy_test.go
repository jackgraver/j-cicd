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
	"time"

	"j-cicd/internal/config"
	"j-cicd/internal/protocol"
)

const rev = "abc123456789"

// deployConfig loads a two-image config with the given deploy section,
// tagged the way a real run with revision rev would be.
func deployConfig(t *testing.T, deploy *config.Deploy) *config.Config {
	t.Helper()
	return writeAndLoad(t, &config.Config{
		Name:  "demo",
		Steps: []config.Step{{Name: "test", Run: "make test"}},
		Images: []config.Image{
			{Name: "backend", Repository: "ghcr.io/o/be"},
			{Name: "frontend", Repository: "ghcr.io/o/fe"},
		},
		Deploy: deploy,
	}, rev)
}

type runOpts struct {
	push, deploy, deployDirty bool
	revision                  string
}

func runWith(t *testing.T, runner *fakeRunner, cfg *config.Config, o runOpts) error {
	t.Helper()
	p := New("/proj", Options{
		Push: o.push, Deploy: o.deploy, Revision: o.revision, DeployDirty: o.deployDirty,
		Runner: runner, Logger: log.New(io.Discard, "", 0),
	})
	_, err := p.Run(context.Background(), cfg)
	return err
}

var deployAll = runOpts{push: true, deploy: true, revision: rev}

// sshCalls are the ssh commands other than the handshake's hello.
func sshCalls(calls []string) []string {
	var out []string
	for _, c := range calls {
		if strings.HasPrefix(c, "ssh ") && !strings.Contains(c, "'hello'") {
			out = append(out, c)
		}
	}
	return out
}

func TestDeployRunsLastWithPerCommitTags(t *testing.T) {
	runner := &fakeRunner{}
	cfg := deployConfig(t, &config.Deploy{Host: "deploy@vps"})
	if err := runWith(t, runner, cfg, deployAll); err != nil {
		t.Fatalf("Run: %v", err)
	}

	want := "ssh -o BatchMode=yes -o ServerAliveInterval=15 -o ServerAliveCountMax=4 -- deploy@vps j-cicd-agent 'request'"
	if last := runner.calls[len(runner.calls)-1]; last != want {
		t.Errorf("last command:\n got %q\nwant %q", last, want)
	}
	req, payload := runner.agent.Last()
	if req == nil {
		t.Fatal("the agent got no request")
	}
	if req.Operation != protocol.OpDeploy || req.Project != "demo" || req.Kind != protocol.KindImages || req.Revision != rev ||
		imageRefs(req) != "ghcr.io/o/be:"+rev+" ghcr.io/o/fe:"+rev || len(payload) != 0 || req.ComposeFile != nil {
		t.Errorf("request = %+v, payload %v", req, payload)
	}
	if n := len(sshCalls(runner.calls)); n != 1 {
		t.Errorf("ran ssh %d times, want once for the whole deploy", n)
	}
}

func TestDeployRestrictedToListedImages(t *testing.T) {
	runner := &fakeRunner{}
	cfg := deployConfig(t, &config.Deploy{
		Host:    "vps",
		Command: "sudo /usr/local/bin/j-cicd-agent",
		Project: "simple-track",
		Images:  []string{"frontend"},
	})
	if err := runWith(t, runner, cfg, deployAll); err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := []string{"ssh -o BatchMode=yes -o ServerAliveInterval=15 -o ServerAliveCountMax=4 -- vps sudo /usr/local/bin/j-cicd-agent 'request'"}
	assertCalls(t, sshCalls(runner.calls), want)
	if req, _ := runner.agent.Last(); req.Project != "simple-track" || imageRefs(req) != "ghcr.io/o/fe:"+rev {
		t.Errorf("request = %+v", req)
	}
}

// imageRefs is a request's image refs, space-separated.
func imageRefs(req *protocol.Request) string {
	var refs []string
	for _, img := range req.Images {
		refs = append(refs, img.Ref)
	}
	return strings.Join(refs, " ")
}

func TestDeploySkippedWithoutPushOrWithNoDeploy(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts runOpts
	}{
		// Deploying after --no-push would roll out whatever was in the
		// registry before, while the log claims this build went out.
		{"no-push", runOpts{push: false, deploy: true, revision: rev}},
		{"no-deploy", runOpts{push: true, deploy: false, revision: rev}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeRunner{}
			cfg := deployConfig(t, &config.Deploy{Host: "vps"})
			if err := runWith(t, runner, cfg, tc.opts); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if got := sshCalls(runner.calls); len(got) != 0 {
				t.Errorf("deployed anyway: %q", got)
			}
		})
	}
}

// A build that can't be deployed must fail before anything runs, not
// after a long build and a push.
func TestUndeployableBuildFailsUpFront(t *testing.T) {
	cases := map[string]struct {
		cfg  func(t *testing.T) *config.Config
		opts runOpts
		want string
	}{
		"dirty tree": {
			func(t *testing.T) *config.Config { return deployConfig(t, &config.Deploy{Host: "vps"}) },
			runOpts{push: true, deploy: true, revision: rev + "-dirty"},
			"uncommitted changes",
		},
		"no revision": {
			func(t *testing.T) *config.Config { return deployConfig(t, &config.Deploy{Host: "vps"}) },
			runOpts{push: true, deploy: true},
			"no git revision",
		},
		"explicit tags without the revision": {
			func(t *testing.T) *config.Config {
				return writeAndLoad(t, &config.Config{
					Name:   "demo",
					Steps:  []config.Step{{Run: "make"}},
					Images: []config.Image{{Name: "be", Repository: "ghcr.io/o/be", Tags: []string{"latest"}}},
					Deploy: &config.Deploy{Host: "vps"},
				}, rev)
			},
			deployAll,
			"isn't tagged",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			runner := &fakeRunner{}
			err := runWith(t, runner, tc.cfg(t), tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
			if len(runner.calls) != 0 {
				t.Errorf("ran %q before refusing", runner.calls)
			}
		})
	}
}

func TestDeployDirtyWhenAllowed(t *testing.T) {
	runner := &fakeRunner{}
	dirty := rev + "-dirty"
	cfg := writeAndLoad(t, &config.Config{
		Name:   "demo",
		Images: []config.Image{{Name: "be", Repository: "ghcr.io/o/be"}},
		Deploy: &config.Deploy{Host: "vps"},
	}, dirty)
	if err := runWith(t, runner, cfg, runOpts{push: true, deploy: true, revision: dirty, deployDirty: true}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if req, _ := runner.agent.Last(); req == nil || imageRefs(req) != "ghcr.io/o/be:"+dirty {
		t.Errorf("request = %+v, want a deploy of the dirty tag", req)
	}
}

func TestDeployNotReachedWhenPushFails(t *testing.T) {
	runner := &fakeRunner{failOn: "docker push ghcr.io/o/fe"}
	cfg := deployConfig(t, &config.Deploy{Host: "vps"})
	if err := runWith(t, runner, cfg, deployAll); err == nil {
		t.Fatal("Run succeeded, want push failure")
	}
	if got := sshCalls(runner.calls); len(got) != 0 {
		t.Errorf("deployed after a failed push: %q", got)
	}
}

func TestDeployFailureFailsTheRun(t *testing.T) {
	runner := &fakeRunner{failOn: "'request'"}
	cfg := deployConfig(t, &config.Deploy{Host: "vps"})
	err := runWith(t, runner, cfg, deployAll)
	if err == nil || !strings.Contains(err.Error(), "deploy to vps failed") {
		t.Fatalf("err = %v, want a deploy failure", err)
	}
}

func TestDeploySendsTheReleaseComposeFile(t *testing.T) {
	dir := t.TempDir()
	compose := "services:\n  backend:\n    image: ${BACKEND_IMAGE}\n"
	if err := os.WriteFile(filepath.Join(dir, "compose.vps.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := deployConfig(t, &config.Deploy{Host: "deploy@vps", ComposeFile: "compose.vps.yml"})
	runner := &fakeRunner{}
	var logged strings.Builder
	p := New(dir, Options{Push: true, Deploy: true, Revision: rev, Runner: runner, Logger: log.New(&logged, "", 0)})
	if _, err := p.Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}

	req, payload := runner.agent.Last()
	if req == nil || req.ComposeFile == nil || payload[req.ComposeFile.Path] != compose || req.ComposeFile.Size != int64(len(compose)) {
		t.Fatalf("request = %+v, payload %v", req, payload)
	}
	// The log says what was sent rather than dumping it.
	if !strings.Contains(logged.String(), "+ compose file (") || strings.Contains(logged.String(), "${BACKEND_IMAGE}") {
		t.Errorf("log:\n%s", logged.String())
	}
}

// A compose file larger than the old 64 KiB command-line limit goes in
// the bundle like any other.
func TestDeploySendsALargeComposeFile(t *testing.T) {
	dir := t.TempDir()
	compose := "services: {}\n" + strings.Repeat("# padding\n", 20000)
	if err := os.WriteFile(filepath.Join(dir, "compose.yml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := deployConfig(t, &config.Deploy{Host: "vps", ComposeFile: "compose.yml"})
	runner := &fakeRunner{}
	p := New(dir, Options{Push: true, Deploy: true, Revision: rev, Runner: runner, Logger: log.New(io.Discard, "", 0)})
	if _, err := p.Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if req, payload := runner.agent.Last(); payload[req.ComposeFile.Path] != compose {
		t.Errorf("compose file not sent whole (%d bytes)", len(payload[req.ComposeFile.Path]))
	}
}

func TestMissingComposeFileIsRefusedBeforeBuilding(t *testing.T) {
	cfg := deployConfig(t, &config.Deploy{Host: "deploy@vps", ComposeFile: "nope.yml"})
	runner := &fakeRunner{}
	p := New(t.TempDir(), Options{Push: true, Deploy: true, Revision: rev, Runner: runner, Logger: log.New(io.Discard, "", 0)})
	_, err := p.Run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "deploy.compose_file") {
		t.Fatalf("err = %v", err)
	}
	if len(runner.calls) != 0 {
		t.Errorf("ran %q before refusing", runner.calls)
	}
}

// Cancelling a run mid-deploy (Ctrl-C, j-cicd cancel, a timeout) sends the
// agent `cancel <project> <request-id>` and waits for it to roll back,
// rather than abandoning a half-finished deploy.
func TestCancelledDeployAsksTheAgentToStop(t *testing.T) {
	runner := &fakeRunner{}
	runner.agent.Block = true
	cfg := deployConfig(t, &config.Deploy{Host: "vps"})
	ctx, cancel := context.WithCancel(context.Background())
	p := New("/proj", Options{Push: true, Deploy: true, Revision: rev, RequestID: "run-7", Runner: runner, Logger: log.New(io.Discard, "", 0)})
	go func() {
		for {
			if req, _ := runner.agent.Last(); req != nil {
				cancel()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	done := make(chan error, 1)
	go func() {
		_, err := p.Run(ctx, cfg)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a cancelled deploy succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the run didn't end after the agent rolled back")
	}
	if got := runner.agent.Cancels; len(got) != 1 || got[0] != "'demo' 'run-7'" {
		t.Errorf("cancels = %q", got)
	}
}

// The agent's Result, not its exit status, decides how the deploy ended,
// and is kept in the run's result.
func TestDeployReadsTheAgentsResult(t *testing.T) {
	for _, tc := range []struct {
		outcome protocol.Outcome
		ok      bool
		want    string
	}{
		{protocol.OutcomeCommitted, true, ""},
		{protocol.OutcomeNothingToDo, true, ""},
		{protocol.OutcomeRolledBack, false, "rolled back to the previous release"},
		{protocol.OutcomeRollbackFailed, false, "ROLLBACK FAILED, production needs attention"},
		{protocol.OutcomeAborted, false, "nothing was changed"},
	} {
		t.Run(string(tc.outcome), func(t *testing.T) {
			runner := &fakeRunner{}
			runner.agent.Outcome, runner.agent.Error = tc.outcome, "backend unhealthy"
			cfg := deployConfig(t, &config.Deploy{Host: "vps"})
			p := New("/proj", Options{Push: true, Deploy: true, Revision: rev, Runner: runner, Logger: log.New(io.Discard, "", 0)})
			res, err := p.Run(context.Background(), cfg)
			if tc.ok {
				if err != nil || !res.Deployed {
					t.Fatalf("err = %v, deployed %v", err, res.Deployed)
				}
			} else {
				var ae *AgentError
				if !errors.As(err, &ae) || ae.Result == nil || ae.Result.Outcome != tc.outcome || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "backend unhealthy") {
					t.Fatalf("err = %v", err)
				}
			}
			if res.Agent == nil || res.Agent.Outcome != tc.outcome {
				t.Errorf("Agent = %+v", res.Agent)
			}
		})
	}
}

func TestDeployWithNoResultIsUnknown(t *testing.T) {
	runner := &fakeRunner{}
	runner.agent.NoResult = true
	cfg := deployConfig(t, &config.Deploy{Host: "vps"})
	res, err := New("/proj", Options{Push: true, Deploy: true, Revision: rev, Runner: runner, Logger: log.New(io.Discard, "", 0)}).Run(context.Background(), cfg)
	var ae *AgentError
	if !errors.As(err, &ae) || ae.Result != nil || !strings.Contains(err.Error(), "outcome is unknown") {
		t.Fatalf("err = %v", err)
	}
	if res.Deployed || res.Agent != nil {
		t.Errorf("result = %+v", res)
	}
}
