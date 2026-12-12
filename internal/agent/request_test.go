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

// imagesRequest is a deploy of refs as the build host sends it, revision
// included (newRequest always sets it).
func imagesRequest(refs []string, compose string) (*protocol.Request, map[string]string) {
	req := &protocol.Request{Protocol: protocol.Version, RequestID: "r1", Operation: protocol.OpDeploy, Project: "st", Kind: protocol.KindImages, Revision: "c1"}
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
	res := a.Serve(context.Background(), bundle(t, req, payload))
	if res.Outcome != protocol.OutcomeCommitted || res.PhaseReached != protocol.PhaseHealthy || res.RequestID != "r1" || res.Kind != protocol.KindImages || res.Revision != "c1" {
		t.Fatalf("result = %+v", res)
	}
	// backend and frontend, first deploys, plus the compose file.
	if len(res.Components) != 3 {
		t.Fatalf("components = %+v", res.Components)
	}
	be := res.Components[0]
	if be.Name != "backend" || !be.Changed || be.From != nil || be.To.Ref != beV1Digest || be.To.Tag != "c1" || be.Running.Ref != beV1Digest {
		t.Errorf("backend = %+v", be)
	}
	if c := res.Components[2]; c.Name != protocol.ComposeFileComponent || c.To.Ref != "sha256:"+composeHash("services: v1\n") {
		t.Errorf("compose = %+v", c)
	}
	if ups := docker.composeCalls("up"); len(ups) != 1 || !usesCompose(cfg, ups[0], "services: v1\n") {
		t.Errorf("up = %q", ups)
	}
	st := state(t, cfg)
	if st.Components["backend"].Current.Ref != beV1Digest || st.Components[ComposeComponent].Current.Ref != "sha256:"+composeHash("services: v1\n") {
		t.Errorf("state = %+v / %+v", st.Components["backend"], st.Components[ComposeComponent])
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
			res := testAgent(cfg, docker).Serve(context.Background(), bundle(t, req, payload))
			if res.Outcome != protocol.OutcomeRefused || !strings.Contains(res.Error, tc.want) {
				t.Errorf("result = %+v, want refused with %q", res, tc.want)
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
	if res := fx.agent.Serve(context.Background(), bundle(t, req, payload)); res.Outcome != protocol.OutcomeCommitted {
		t.Fatalf("result = %+v", res)
	} else if c := res.Components[0]; c.To.Ref != "mini-bot@sha256:"+hashOf("bot v1") || c.To.Tag != "c1" {
		t.Errorf("component = %+v", c)
	}
	if fx.live() != "bot v1" {
		t.Errorf("installed %q", fx.live())
	}
	if ss := fx.state(); ss.Current == nil || ss.Current.Ref != "sha256:"+hashOf("bot v1") || ss.Current.Tag != "c1" {
		t.Errorf("state = %+v", ss)
	}

	// The same release again needn't be sent: it's in the store.
	if res := fx.agent.Serve(context.Background(), bundle(t, req, nil)); res.Outcome != protocol.OutcomeNothingToDo {
		t.Errorf("redeploy from the store: %+v", res)
	}
	// One that isn't stored must be.
	req3, _ := filesRequest("bot v3", "c3")
	if res := fx.agent.Serve(context.Background(), bundle(t, req3, nil)); res.Outcome != protocol.OutcomeAborted || !strings.Contains(res.Error, "was not sent") {
		t.Errorf("result = %+v", res)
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
	res := fx.agent.Serve(context.Background(), bundle(t, req, map[string]string{"files/mini-bot": "evil"}))
	if res.Outcome != protocol.OutcomeAborted || !strings.Contains(res.Error, "nothing was changed") {
		t.Errorf("result = %+v", res)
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
	res := a.Serve(context.Background(), bundle(t, req, nil))
	if res.Outcome != protocol.OutcomeCommitted || res.Operation != protocol.OpRollback {
		t.Fatalf("result = %+v", res)
	}
	if c := res.Components; len(c) != 1 || c[0].From.Ref != beV2Digest || c[0].To.Ref != beV1Digest || c[0].Running.Ref != beV1Digest {
		t.Errorf("components = %+v", c)
	}
	if got := state(t, cfg).Components["backend"].Current.Ref; got != beV1Digest {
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
	done := make(chan *protocol.Result, 1)
	go func() { done <- a.Serve(ctx, b) }()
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
	case res := <-done:
		if res.Outcome != protocol.OutcomeRolledBack || res.FailedPhase != protocol.PhaseApplying {
			t.Errorf("result = %+v, want rolled back", res)
		} else if c := res.Components[0]; !c.Changed || c.Running.Ref != beV1Digest || c.From.Ref != beV1Digest {
			t.Errorf("component = %+v", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the deploy didn't stop")
	}
	if got := state(t, cfg).Components["backend"].Current.Ref; got != beV1Digest {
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

// Each way a deploy can end becomes its own outcome, so the build host can
// tell "rolled back cleanly" from "production needs a human".
func TestServeOutcomes(t *testing.T) {
	cases := map[string]struct {
		docker  func() *fakeDocker
		first   bool // deploy beV1 first
		then    func(*fakeDocker)
		outcome protocol.Outcome
		failed  protocol.Phase
		running string // backend's Running ref, "" for nil
	}{
		"rolled back": {func() *fakeDocker { return &fakeDocker{health: map[string]string{beV2Digest: "running unhealthy"}} },
			true, nil, protocol.OutcomeRolledBack, protocol.PhaseApplying, beV1Digest},
		"rollback failed": {func() *fakeDocker { return &fakeDocker{health: map[string]string{beV2Digest: "running unhealthy"}} },
			true, func(d *fakeDocker) { d.health[beV1Digest] = "exited none" }, protocol.OutcomeRollbackFailed, protocol.PhaseApplying, ""},
		"failed in place": {func() *fakeDocker { return &fakeDocker{health: map[string]string{beV2Digest: "restarting none"}} },
			false, nil, protocol.OutcomeFailedInPlace, protocol.PhaseApplying, beV2Digest},
		"pull failed": {func() *fakeDocker { return &fakeDocker{failOn: " pull "} },
			false, nil, protocol.OutcomeAborted, protocol.PhaseReceived, "-"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, docker := testConfig(t), tc.docker()
			a := testAgent(cfg, docker)
			if tc.first {
				deploy(t, a, []string{beV1}, "")
			}
			if tc.then != nil {
				tc.then(docker)
			}
			req, payload := imagesRequest([]string{beV2}, "")
			res := a.Serve(context.Background(), bundle(t, req, payload))
			if res.Outcome != tc.outcome || res.FailedPhase != tc.failed || res.Error == "" {
				t.Fatalf("result = %+v", res)
			}
			if tc.running == "-" {
				// Aborted before staging: no plan, so no components.
				if len(res.Components) != 0 {
					t.Errorf("components = %+v", res.Components)
				}
				return
			}
			if len(res.Components) != 1 {
				t.Fatalf("components = %+v", res.Components)
			}
			c := res.Components[0]
			got := ""
			if c.Running != nil {
				got = c.Running.Ref
			}
			if got != tc.running {
				t.Errorf("running = %q, want %q (%+v)", got, tc.running, c)
			}
		})
	}
}

func TestHello(t *testing.T) {
	cfg := testConfig(t)
	a := testAgent(cfg, &fakeDocker{})
	h, err := a.Hello("st", "v9")
	if err != nil {
		t.Fatal(err)
	}
	p := h.Project
	if h.Protocol != protocol.Version || h.AgentVersion != "v9" || p.Kind != protocol.KindImages || len(p.Components) != 2 ||
		p.Components[1].Repository != "ghcr.io/o/fe" || p.TimeoutSeconds != 900 || p.WorstCaseSeconds != 1860 || h.OpenJournal != nil {
		t.Errorf("hello = %+v / %+v", h, p)
	}
	if h, err := a.Hello("nope", "v9"); err == nil || h.Project != nil || h.Protocol != protocol.Version {
		t.Errorf("unknown project: %+v, %v", h, err)
	}

	// A request in progress shows.
	untrack, err := a.track("st", "run-5")
	if err != nil {
		t.Fatal(err)
	}
	defer untrack()
	if h, _ := a.Hello("st", "v9"); h.OpenJournal == nil || h.OpenJournal.RequestID != "run-5" || !h.OpenJournal.InProgress {
		t.Errorf("open journal = %+v", h.OpenJournal)
	}
}

func TestServeReceivesTheComposeFileAndAgentSpec(t *testing.T) {
	cfg, docker := testConfig(t), &fakeDocker{}
	cfg.Projects[0].Services = nil
	req, payload := imagesRequest([]string{beV1, feV1}, "services: v1\n")
	req.AgentSpec = &protocol.Payload{Path: "agent-spec.yaml", SHA256: composeHash(v2Spec), Size: int64(len(v2Spec))}
	payload["agent-spec.yaml"] = v2Spec
	res := testAgent(cfg, docker).Serve(context.Background(), bundle(t, req, payload))
	if res.Outcome != protocol.OutcomeCommitted {
		t.Fatalf("result = %+v", res)
	}
	var spec *protocol.Component
	for i := range res.Components {
		if res.Components[i].Name == protocol.AgentSpecComponent {
			spec = &res.Components[i]
		}
	}
	if spec == nil || spec.To.Ref != "sha256:"+composeHash(v2Spec) {
		t.Errorf("components = %+v", res.Components)
	}
	if ups := docker.composeCalls("up"); len(ups) != 1 || !usesCompose(cfg, ups[0], "services: v1\n") || !strings.Contains(ups[0], "BE_IMAGE=") {
		t.Errorf("up = %q", ups)
	}
}
