package pipeline

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"j-cicd/internal/config"
	"j-cicd/internal/protocol"
)

// artifactProject writes the files an artifacts config expects and loads
// the config, deploying with d.
func artifactProject(t *testing.T, files map[string]string, d *config.Deploy) (string, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	for path, body := range files {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := writeAndLoad(t, &config.Config{
		Name:  "tool",
		Steps: []config.Step{{Name: "build", Run: "go build -o bin/ ./..."}},
		Artifacts: []config.Artifact{
			{Name: "tool", Path: "bin/tool"},
			{Name: "tool-agent", Path: "bin/tool-agent"},
		},
		Deploy: d,
	}, rev)
	return dir, cfg
}

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func runIn(t *testing.T, dir string, runner *fakeRunner, cfg *config.Config, o runOpts) (Result, error) {
	t.Helper()
	p := New(dir, Options{
		Push: o.push, Deploy: o.deploy, Revision: o.revision, DeployDirty: o.deployDirty,
		Runner: runner, Logger: log.New(io.Discard, "", 0),
	})
	return p.Run(t.Context(), cfg)
}

func TestArtifactsDeploySendsFilesByHash(t *testing.T) {
	files := map[string]string{"bin/tool": "tool v2", "bin/tool-agent": "agent v2"}
	dir, cfg := artifactProject(t, files, &config.Deploy{Host: "vps"})
	runner := &fakeRunner{}
	res, err := runIn(t, dir, runner, cfg, deployAll)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if last := runner.calls[len(runner.calls)-1]; last != "ssh -o BatchMode=yes -o ServerAliveInterval=15 -o ServerAliveCountMax=4 -- vps j-cicd-agent 'request'" {
		t.Errorf("deploy command = %q", last)
	}
	// The bundle declares each file by name and hash, and carries it.
	req, payload := runner.agent.Last()
	if req == nil || req.Kind != protocol.KindFiles || req.Revision != rev || len(req.Files) != 2 {
		t.Fatalf("request = %+v", req)
	}
	for i, want := range []struct{ name, content string }{{"tool", "tool v2"}, {"tool-agent", "agent v2"}} {
		f := req.Files[i]
		if f.Name != want.name || f.SHA256 != sha(want.content) || f.Size != int64(len(want.content)) || payload[f.Path] != want.content {
			t.Errorf("file %d = %+v, sent %q", i, f, payload[f.Path])
		}
	}
	if arts := res.Artifacts; len(arts) != 2 || arts[0].SHA256 != sha("tool v2") || arts[0].Size != 7 {
		t.Errorf("Artifacts = %+v", arts)
	}
	if !res.Deployed {
		t.Error("Deployed = false")
	}
}

func TestArtifactsDeployLocalRunsAgentThroughSh(t *testing.T) {
	files := map[string]string{"bin/tool": "a", "bin/tool-agent": "b"}
	dir, cfg := artifactProject(t, files, &config.Deploy{Local: true, Command: "J_CICD_AGENT_CONFIG=$HOME/a.yaml j-cicd-agent", Artifacts: []string{"tool"}})
	runner := &fakeRunner{}
	if _, err := runIn(t, dir, runner, cfg, deployAll); err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := "sh -c J_CICD_AGENT_CONFIG=$HOME/a.yaml j-cicd-agent 'request'"
	if last := runner.calls[len(runner.calls)-1]; last != want {
		t.Errorf("deploy command:\n got %q\nwant %q", last, want)
	}
	if req, _ := runner.agent.Last(); len(req.Files) != 1 || req.Files[0].Ref().String() != "tool@sha256:"+sha("a") {
		t.Errorf("request = %+v", req)
	}
	if len(sshCalls(runner.calls)) != 0 {
		t.Errorf("a local deploy ran ssh: %v", runner.calls)
	}
}

func TestMissingArtifactFailsBeforeDeploy(t *testing.T) {
	dir, cfg := artifactProject(t, map[string]string{"bin/tool": "a"}, &config.Deploy{Host: "vps"})
	runner := &fakeRunner{}
	_, err := runIn(t, dir, runner, cfg, deployAll)
	if err == nil || !strings.Contains(err.Error(), "artifact tool-agent: the steps didn't produce bin/tool-agent") {
		t.Fatalf("err = %v, want the missing artifact named", err)
	}
	if len(sshCalls(runner.calls)) != 0 {
		t.Errorf("deployed despite a missing artifact: %v", runner.calls)
	}
}

func TestArtifactsDeployRefusesDirtyTreeBeforeSteps(t *testing.T) {
	dir, cfg := artifactProject(t, map[string]string{"bin/tool": "a", "bin/tool-agent": "b"}, &config.Deploy{Host: "vps"})
	runner := &fakeRunner{}
	_, err := runIn(t, dir, runner, cfg, runOpts{push: true, deploy: true, revision: rev + "-dirty"})
	if err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatalf("err = %v, want the dirty tree refused", err)
	}
	if len(runner.calls) != 0 {
		t.Errorf("ran %v before refusing", runner.calls)
	}
}

func TestArtifactsBuildOnlyChecksButDoesNotDeploy(t *testing.T) {
	dir, cfg := artifactProject(t, map[string]string{"bin/tool": "a", "bin/tool-agent": "b"}, &config.Deploy{Host: "vps"})
	runner := &fakeRunner{}
	res, err := runIn(t, dir, runner, cfg, runOpts{push: false, deploy: true, revision: rev})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(sshCalls(runner.calls)) != 0 || res.Deployed {
		t.Errorf("--no-push deployed: %v", runner.calls)
	}
	if len(res.Artifacts) != 2 {
		t.Errorf("artifacts not checked on a build-only run: %+v", res.Artifacts)
	}
}

func TestRollbackLocal(t *testing.T) {
	_, cfg := artifactProject(t, nil, &config.Deploy{Local: true})
	runner := &fakeRunner{}
	p := New("/proj", Options{Runner: runner, Logger: log.New(io.Discard, "", 0)})
	if err := p.Rollback(t.Context(), cfg); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if want := "sh -c j-cicd-agent 'request'"; runner.calls[0] != want {
		t.Errorf("rollback command = %q, want %q", runner.calls[0], want)
	}
	if req, payload := runner.agent.Last(); req.Operation != protocol.OpRollback || req.Project != "tool" || req.Kind != protocol.KindFiles || len(payload) != 0 {
		t.Errorf("request = %+v", req)
	}
}
