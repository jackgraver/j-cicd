package agent

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"j-cicd/internal/protocol"
)

// bundle writes req with payload (bundle path -> contents) and opens it
// for reading, as the agent's stdin would be.
func bundle(t *testing.T, req *protocol.Request, payload map[string]string) *protocol.BundleReader {
	t.Helper()
	var buf bytes.Buffer
	err := protocol.WriteBundle(&buf, req, func(p protocol.Payload) (io.ReadCloser, error) {
		c, ok := payload[p.Path]
		if !ok {
			return nil, nil
		}
		return io.NopCloser(strings.NewReader(c)), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := protocol.ReadBundle(&buf)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func imagesRequest(refs []string, compose string) (*protocol.Request, map[string]string) {
	req := &protocol.Request{Protocol: protocol.Version, RequestID: "r1", Operation: protocol.OpDeploy, Project: "st", Kind: protocol.KindImages}
	for _, r := range refs {
		req.Images = append(req.Images, protocol.Image{Ref: r})
	}
	payload := map[string]string{}
	if compose != "" {
		req.ComposeFile = &protocol.Payload{Path: "compose.yaml", SHA256: composeHash(compose), Size: int64(len(compose))}
		payload["compose.yaml"] = compose
	}
	return req, payload
}

func TestDoDeploysImagesWithTheBundledComposeFile(t *testing.T) {
	cfg, docker := testConfig(t), &fakeDocker{}
	a := testAgent(cfg, docker)
	req, payload := imagesRequest([]string{beV1, feV1}, "services: v1\n")
	if err := a.Do(context.Background(), bundle(t, req, payload)); err != nil {
		t.Fatal(err)
	}
	if ups := docker.composeCalls("up"); len(ups) != 1 || !usesCompose(cfg, ups[0], "services: v1\n") {
		t.Errorf("up = %q", ups)
	}
	st := state(t, cfg)
	if st.Services["backend"].Current != beV1Digest || st.Compose.Current != composeHash("services: v1\n") {
		t.Errorf("state = %+v / %+v", st.Services["backend"], st.Compose)
	}
}

func TestDoRefusesBeforeTouchingAnything(t *testing.T) {
	cases := map[string]struct {
		req  func() (*protocol.Request, map[string]string)
		want string
	}{
		"unknown project": {func() (*protocol.Request, map[string]string) {
			r, p := imagesRequest([]string{beV1}, "")
			r.Project = "nope"
			return r, p
		}, `no project "nope"`},
		"wrong kind": {func() (*protocol.Request, map[string]string) {
			r := &protocol.Request{Protocol: protocol.Version, RequestID: "r1", Operation: protocol.OpDeploy, Project: "st", Kind: protocol.KindFiles,
				Files: []protocol.File{{Name: "x", Payload: protocol.Payload{Path: "files/x", SHA256: hashOf("x"), Size: 1}}}}
			return r, map[string]string{"files/x": "x"}
		}, "deploys images, but the request sends files"},
		"untracked repository": {func() (*protocol.Request, map[string]string) {
			return imagesRequest([]string{"ghcr.io/o/other:c1"}, "")
		}, "no service for repository ghcr.io/o/other"},
		"compose declared, not sent": {func() (*protocol.Request, map[string]string) {
			r, _ := imagesRequest([]string{beV1}, "services: {}\n")
			return r, nil
		}, "declared but not sent"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, docker := testConfig(t), &fakeDocker{}
			req, payload := tc.req()
			err := testAgent(cfg, docker).Do(context.Background(), bundle(t, req, payload))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if len(docker.calls) != 0 {
				t.Errorf("ran %q", docker.calls)
			}
		})
	}
}

func filesRequest(body, rev string) (*protocol.Request, map[string]string) {
	return &protocol.Request{
		Protocol: protocol.Version, RequestID: "r2", Operation: protocol.OpDeploy, Project: "bot", Kind: protocol.KindFiles, Revision: rev,
		Files: []protocol.File{{Name: "mini-bot", Payload: protocol.Payload{Path: "files/mini-bot", SHA256: hashOf(body), Size: int64(len(body))}}},
	}, map[string]string{"files/mini-bot": body}
}

func TestDoInstallsFilesFromTheBundle(t *testing.T) {
	fx := newFilesFixture(t)
	req, payload := filesRequest("bot v1", "c1")
	if err := fx.agent.Do(context.Background(), bundle(t, req, payload)); err != nil {
		t.Fatal(err)
	}
	if fx.live() != "bot v1" {
		t.Errorf("installed %q", fx.live())
	}
	if ss := fx.state(); ss.Current != "sha256:"+hashOf("bot v1") || ss.CurrentTag != "c1" {
		t.Errorf("state = %+v", ss)
	}

	// The same release again needn't be sent: it's in the store.
	if err := fx.agent.Do(context.Background(), bundle(t, req, nil)); err != nil {
		t.Errorf("redeploy from the store: %v", err)
	}
	// One that isn't stored must be.
	req3, _ := filesRequest("bot v3", "c3")
	if err := fx.agent.Do(context.Background(), bundle(t, req3, nil)); err == nil || !strings.Contains(err.Error(), "not sent and isn't in the agent's store") {
		t.Errorf("err = %v", err)
	}
	if fx.live() != "bot v1" {
		t.Errorf("installed %q after a refused deploy", fx.live())
	}
}

func TestDoRefusesFilesThatDontMatchTheirHash(t *testing.T) {
	fx := newFilesFixture(t)
	if err := os.WriteFile(fx.bin, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	req, _ := filesRequest("good", "c1")
	err := fx.agent.Do(context.Background(), bundle(t, req, map[string]string{"files/mini-bot": "evil"}))
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("err = %v", err)
	}
	if fx.live() != "old" {
		t.Errorf("installed %q", fx.live())
	}
}

func TestDoRollsBack(t *testing.T) {
	cfg, docker := testConfig(t), &fakeDocker{}
	a := testAgent(cfg, docker)
	deploy(t, a, []string{beV1}, "")
	deploy(t, a, []string{beV2}, "")
	req := &protocol.Request{Protocol: protocol.Version, RequestID: "r3", Operation: protocol.OpRollback, Project: "st", Kind: protocol.KindImages}
	if err := a.Do(context.Background(), bundle(t, req, nil)); err != nil {
		t.Fatal(err)
	}
	if got := state(t, cfg).Services["backend"].Current; got != beV1Digest {
		t.Errorf("current = %s, want %s", got, beV1Digest)
	}
}
