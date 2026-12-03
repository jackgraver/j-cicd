package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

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

// A cancel finds the process carrying out the request and SIGTERMs it;
// the process (here, this test) treats that as cancellation and the
// deploy rolls back.
func TestCancelSignalsTheRequestInProgress(t *testing.T) {
	cfg, docker := testConfig(t), &fakeDocker{}
	runner := &hangOnce{fakeDocker: docker, on: " up -d ", entered: make(chan struct{})}
	a := testAgent(cfg, docker)
	deploy(t, a, []string{beV1}, "")
	a.runner = runner

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM)
	defer signal.Stop(sigs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-sigs:
			cancel()
		case <-ctx.Done():
		}
	}()

	req, payload := imagesRequest([]string{beV2}, "")
	req.RequestID = "run-42"
	b := bundle(t, req, payload)
	done := make(chan error, 1)
	go func() { done <- a.Do(ctx, b) }()
	select {
	case <-runner.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the deploy never started its services")
	}

	running, err := a.Cancel("st", "run-42")
	if err != nil || !running {
		t.Fatalf("Cancel = %v, %v", running, err)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "rolled back") {
			t.Errorf("Do = %v, want a rolled-back deploy", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the deploy didn't stop")
	}
	if got := state(t, cfg).Services["backend"].Current; got != beV1Digest {
		t.Errorf("current = %s", got)
	}
	// Finished: the record is gone, and cancelling again is a no-op.
	if running, err := a.Cancel("st", "run-42"); running || err != nil {
		t.Errorf("second Cancel = %v, %v", running, err)
	}
}

func TestCancelIgnoresWhatIsntRunning(t *testing.T) {
	cfg := testConfig(t)
	a := testAgent(cfg, &fakeDocker{})
	if running, err := a.Cancel("st", "never-ran"); running || err != nil {
		t.Errorf("Cancel = %v, %v", running, err)
	}
	// A crash's leftover (nobody holds its lock) names a pid that may
	// have been reused: it is removed, never signalled.
	path := requestPath(cfg.StateDir, "st", "crashed")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	if running, err := a.Cancel("st", "crashed"); running || err != nil {
		t.Errorf("Cancel = %v, %v", running, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("leftover not removed: %v", err)
	}
	if _, err := a.Cancel("nope", "x"); err == nil {
		t.Error("cancel for an unknown project succeeded")
	}
	if _, err := a.Cancel("st", "../x"); err == nil {
		t.Error("a bad request id was accepted")
	}
}

// hangOnce is a fakeDocker whose first command matching on blocks until
// cancelled, after closing entered.
type hangOnce struct {
	*fakeDocker
	on      string
	entered chan struct{}
	done    bool
}

func (h *hangOnce) Run(ctx context.Context, dir, name string, args ...string) error {
	if cmd := strings.Join(append([]string{name}, args...), " "); !h.done && strings.Contains(cmd, h.on) {
		h.done = true
		close(h.entered)
		<-ctx.Done()
		return errors.New("signal: killed")
	}
	return h.fakeDocker.Run(ctx, dir, name, args...)
}
