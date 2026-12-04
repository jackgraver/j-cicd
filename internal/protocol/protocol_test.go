package protocol

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden files")

var (
	hexA = strings.Repeat("a", 64)
	hexB = strings.Repeat("b", 64)
)

func TestImageRefRoundTrip(t *testing.T) {
	for _, s := range []string{
		"ghcr.io/o/be:7fc0b4b12345",
		"registry:5000/o/be:abc123",
		"ghcr.io/o/be:abc-dirty",
		"ghcr.io/o/be@sha256:" + hexA,
		"registry:5000/o/be@sha256:" + hexB,
	} {
		ref, err := ParseImageRef(s)
		if err != nil {
			t.Errorf("ParseImageRef(%q): %v", s, err)
			continue
		}
		if ref.String() != s {
			t.Errorf("round trip %q -> %+v -> %q", s, ref, ref.String())
		}
	}
	ref, _ := ParseImageRef("registry:5000/o/be:abc123")
	if ref.Repository != "registry:5000/o/be" || ref.Tag != "abc123" {
		t.Errorf("registry port: %+v", ref)
	}
}

func TestImageRefRejects(t *testing.T) {
	for s, want := range map[string]string{
		"ghcr.io/o/be:latest":               "not latest",
		"ghcr.io/o/be":                      "neither repository:tag",
		"registry:5000/o/be":                "neither repository:tag",
		"ghcr.io/o/be:":                     "invalid tag",
		"ghcr.io/o/be:-x":                   "invalid tag",
		"ghcr.io/o/be@sha256:abc":           "neither",
		"@sha256:" + hexA:                   "neither",
		"ghcr.io/o/be@md5:" + hexA:          "neither",
		"ghcr.io/o b:abc":                   "neither",
		":abc":                              "neither",
		"ghcr.io/o/be:" + hexA + hexA + "x": "invalid tag",
	} {
		if _, err := ParseImageRef(s); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseImageRef(%q) = %v, want an error mentioning %q", s, err, want)
		}
	}
}

func TestFileRefRoundTripAndRejects(t *testing.T) {
	s := "mini-bot@sha256:" + hexA
	ref, err := ParseFileRef(s)
	if err != nil || ref.Name != "mini-bot" || ref.SHA256 != hexA || ref.String() != s {
		t.Fatalf("ParseFileRef(%q) = %+v, %v", s, ref, err)
	}
	for _, bad := range []string{
		"mini-bot", "mini-bot@sha256:abc", "../x@sha256:" + hexA, "@sha256:" + hexA,
		"x@sha256:" + strings.ToUpper(hexA), "a/b@sha256:" + hexA,
	} {
		if _, err := ParseFileRef(bad); err == nil {
			t.Errorf("ParseFileRef(%q) accepted", bad)
		}
	}
}

func TestReleaseLabels(t *testing.T) {
	img := Release{Ref: "ghcr.io/o/be@sha256:" + hexA, Tag: "7fc0b4b12345"}
	if got := img.Label(); got != "7fc0b4b12345 (sha256:aaaaaaaaaaaa)" {
		t.Errorf("Label = %q", got)
	}
	if got := img.ShortLabel(); got != "7fc0b4b12345" {
		t.Errorf("ShortLabel = %q", got)
	}
	file := Release{Ref: "mini-bot@sha256:" + hexB}
	if got := file.Label(); got != "sha256:bbbbbbbbbbbb" || file.ShortLabel() != got {
		t.Errorf("Label = %q, ShortLabel = %q", got, file.ShortLabel())
	}
}

func TestOutcomeExitCodes(t *testing.T) {
	for o, want := range map[Outcome]int{
		OutcomeCommitted: 0, OutcomeNothingToDo: 0, OutcomeRefused: 2,
		OutcomeAborted: 1, OutcomeRolledBack: 1, OutcomeRollbackFailed: 1, OutcomeFailedInPlace: 1, OutcomeUncommitted: 1,
	} {
		if got := o.ExitCode(); got != want {
			t.Errorf("%s.ExitCode() = %d, want %d", o, got, want)
		}
	}
}

func imagesRequest() *Request {
	return &Request{
		Protocol:  Version,
		RequestID: "20261203-101500-ab12cd",
		Operation: OpDeploy,
		Project:   "simple-track",
		Kind:      KindImages,
		Revision:  "7fc0b4b12345",
		Images: []Image{
			{Ref: "ghcr.io/jackgraver/st-backend:7fc0b4b12345"},
			{Ref: "ghcr.io/jackgraver/st-frontend:7fc0b4b12345"},
		},
		ComposeFile:   &Payload{Path: "compose.yaml", SHA256: sum("services: {}\n"), Size: int64(len("services: {}\n"))},
		ClientVersion: "666b9fe",
	}
}

func filesRequest(content string) *Request {
	return &Request{
		Protocol:      Version,
		RequestID:     "20261203-102200-9f00aa",
		Operation:     OpDeploy,
		Project:       "mini-bot",
		Kind:          KindFiles,
		Revision:      "51d2a0e9c3f7",
		Files:         []File{{Name: "mini-bot", Payload: Payload{Path: "files/mini-bot", SHA256: sum(content), Size: int64(len(content))}}},
		ClientVersion: "666b9fe",
	}
}

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func TestRequestValidate(t *testing.T) {
	if err := imagesRequest().Validate(); err != nil {
		t.Errorf("images request: %v", err)
	}
	if err := filesRequest("x").Validate(); err != nil {
		t.Errorf("files request: %v", err)
	}
	rb := &Request{Protocol: Version, RequestID: "r1", Operation: OpRollback, Project: "st"}
	if err := rb.Validate(); err != nil {
		t.Errorf("rollback: %v", err)
	}
	cases := map[string]struct {
		mutate func(*Request)
		want   string
	}{
		"old protocol":       {func(r *Request) { r.Protocol = 1 }, "protocol 1"},
		"bad id":             {func(r *Request) { r.RequestID = "../x" }, "request_id"},
		"bad project":        {func(r *Request) { r.Project = "" }, "project"},
		"unknown op":         {func(r *Request) { r.Operation = "destroy" }, "unknown operation"},
		"unknown kind":       {func(r *Request) { r.Kind = "vm" }, "unknown kind"},
		"images and files":   {func(r *Request) { r.Files = filesRequest("x").Files }, "no files"},
		"no images":          {func(r *Request) { r.Images = nil }, "no images"},
		"latest":             {func(r *Request) { r.Images[0].Ref = "ghcr.io/o/be:latest" }, "not latest"},
		"bad revision":       {func(r *Request) { r.Revision = "a b" }, "revision"},
		"huge compose":       {func(r *Request) { r.ComposeFile.Size = MaxCompose + 1 }, "compose file"},
		"manifest path":      {func(r *Request) { r.ComposeFile.Path = ManifestName }, "clean relative path"},
		"escaping path":      {func(r *Request) { r.ComposeFile.Path = "../x" }, "clean relative path"},
		"bad sha":            {func(r *Request) { r.ComposeFile.SHA256 = "abc" }, "64 hex"},
		"rollback w/ images": {func(r *Request) { r.Operation = OpRollback }, "carries no"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := imagesRequest()
			tc.mutate(r)
			if err := r.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Validate = %v, want it to mention %q", err, tc.want)
			}
		})
	}
	f := filesRequest("x")
	f.Files = append(f.Files, f.Files[0])
	if err := f.Validate(); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("duplicate file: %v", err)
	}
	var verr *RequestVersionError
	old := imagesRequest()
	old.Protocol = 3
	if !errors.As(old.Validate(), &verr) || verr.Got != 3 {
		t.Errorf("want a RequestVersionError, got %v", old.Validate())
	}
}

// golden compares v, as JSON, with testdata/<name>.json, so a change to
// the wire format shows up as a failing test.
func golden(t *testing.T, name string, v any) {
	t.Helper()
	got, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", name+".json")
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s changed (go test -update to accept):\n%s", path, got)
	}
}

func TestWireFormatGolden(t *testing.T) {
	golden(t, "manifest-images", imagesRequest())
	golden(t, "manifest-files", filesRequest("bot"))
	golden(t, "manifest-rollback", &Request{Protocol: Version, RequestID: "20261203-110000-000001", Operation: OpRollback, Project: "simple-track"})

	digest := func(repo, h string) *Release { return &Release{Ref: repo + "@sha256:" + h, Tag: ""} }
	from := digest("ghcr.io/jackgraver/st-backend", hexA)
	from.Tag = "51d2a0e9c3f7"
	to := digest("ghcr.io/jackgraver/st-backend", hexB)
	to.Tag = "7fc0b4b12345"
	res := &Result{
		Protocol: Version, RequestID: "20261203-101500-ab12cd", Operation: OpDeploy, Project: "simple-track",
		Outcome: OutcomeRolledBack, PhaseReached: PhaseApplying, FailedPhase: PhaseApplying,
		Error:      "service backend: container 3f2a9c1b0d4e is unhealthy",
		Recovered:  &Recovered{RequestID: "20261202-221000-77aa01", Phase: PhaseHealthy, Outcome: OutcomeCommitted},
		Components: []Component{{Name: "backend", Changed: true, From: from, To: to, Running: from}},
	}
	res.Duration(41234e6)
	golden(t, "result", res)

	golden(t, "hello", &Hello{
		Protocol: Version, AgentVersion: "7fc0b4b",
		Project: &HelloProject{
			Name: "simple-track", Kind: KindImages,
			Components: []HelloComponent{
				{Name: "backend", Repository: "ghcr.io/jackgraver/st-backend"},
				{Name: "frontend", Repository: "ghcr.io/jackgraver/st-frontend"},
			},
			TimeoutSeconds: 900, HealthTimeoutSeconds: 90, WorstCaseSeconds: 1830,
		},
		OpenJournal: &Journal{RequestID: "20261203-090000-aaaaaa", Operation: OpDeploy, Phase: PhaseApplying},
	})
}

func TestResultRoundTrip(t *testing.T) {
	data, err := os.ReadFile("testdata/result.json")
	if err != nil {
		t.Fatal(err)
	}
	// Noise before the object (a tool that printed to stdout) is skipped.
	r, err := ParseResult(append([]byte("some stray line\n"), data...))
	if err != nil {
		t.Fatal(err)
	}
	if r.Outcome != OutcomeRolledBack || r.Components[0].Running.Tag != "51d2a0e9c3f7" || r.Recovered.Outcome != OutcomeCommitted {
		t.Errorf("parsed %+v", r)
	}
	for in, want := range map[string]string{
		"":                                     "no result",
		"Error: unknown command":               "no result",
		`{"protocol":1,"outcome":"committed"}`: "protocol 1",
		`{"protocol":2}`:                       "no outcome",
	} {
		if _, err := ParseResult([]byte(in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseResult(%q) = %v, want %q", in, err, want)
		}
	}
	h, err := ParseHello([]byte(`{"protocol":2,"agent_version":"x","open_journal":null}`))
	if err != nil || h.Protocol != 2 {
		t.Errorf("ParseHello = %+v, %v", h, err)
	}
}

func opener(contents map[string]string) Opener {
	return func(p Payload) (io.ReadCloser, error) {
		c, ok := contents[p.Path]
		if !ok {
			return nil, nil
		}
		return io.NopCloser(strings.NewReader(c)), nil
	}
}

func TestBundleRoundTrip(t *testing.T) {
	req := filesRequest("the binary")
	var buf bytes.Buffer
	if err := WriteBundle(&buf, req, opener(map[string]string{"files/mini-bot": "the binary"})); err != nil {
		t.Fatal(err)
	}
	b, err := ReadBundle(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if b.Request().Project != "mini-bot" || b.Request().Files[0].SHA256 != sum("the binary") {
		t.Errorf("manifest = %+v", b.Request())
	}
	p, r, err := b.Next()
	if err != nil || p.Path != "files/mini-bot" {
		t.Fatalf("Next = %+v, %v", p, err)
	}
	if data, err := io.ReadAll(r); err != nil || string(data) != "the binary" {
		t.Errorf("contents %q, %v", data, err)
	}
	if !b.Received("files/mini-bot") {
		t.Error("not marked received")
	}
	if _, _, err := b.Next(); !errors.Is(err, io.EOF) {
		t.Errorf("end: %v", err)
	}
}

func TestBundleEntryMayBeLeftOut(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteBundle(&buf, filesRequest("stored already"), opener(nil)); err != nil {
		t.Fatal(err)
	}
	b, err := ReadBundle(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.Next(); !errors.Is(err, io.EOF) {
		t.Errorf("Next = %v, want EOF", err)
	}
	if b.Received("files/mini-bot") {
		t.Error("marked received")
	}
}

func TestBundleRefusesBadEntries(t *testing.T) {
	req := filesRequest("good")
	t.Run("wrong contents", func(t *testing.T) {
		var buf bytes.Buffer
		// Same size as declared, different bytes.
		if err := WriteBundle(&buf, req, opener(map[string]string{"files/mini-bot": "evil"})); err != nil {
			t.Fatal(err)
		}
		b, err := ReadBundle(&buf)
		if err != nil {
			t.Fatal(err)
		}
		_, r, err := b.Next()
		if err != nil {
			t.Fatal(err)
		}
		var mm *HashMismatchError
		if _, err := io.ReadAll(r); !errors.As(err, &mm) {
			t.Errorf("read = %v, want a hash mismatch", err)
		}
	})
	t.Run("changed size", func(t *testing.T) {
		var buf bytes.Buffer
		err := WriteBundle(&buf, req, opener(map[string]string{"files/mini-bot": "longer than declared"}))
		if err == nil || !strings.Contains(err.Error(), "changed since it was hashed") {
			t.Errorf("WriteBundle = %v", err)
		}
	})
	t.Run("undeclared entry", func(t *testing.T) {
		var buf bytes.Buffer
		manifest, _ := json.Marshal(req)
		writeTar(t, &buf, ManifestName, string(manifest), "extra", "x")
		b, err := ReadBundle(&buf)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := b.Next(); err == nil || !strings.Contains(err.Error(), "doesn't declare") {
			t.Errorf("Next = %v", err)
		}
	})
	t.Run("manifest not first", func(t *testing.T) {
		var buf bytes.Buffer
		writeTar(t, &buf, "files/mini-bot", "good")
		if _, err := ReadBundle(&buf); err == nil || !strings.Contains(err.Error(), "first entry") {
			t.Errorf("ReadBundle = %v", err)
		}
	})
	t.Run("unknown manifest field", func(t *testing.T) {
		var buf bytes.Buffer
		writeTar(t, &buf, ManifestName, `{"protocol":2,"surprise":true}`)
		if _, err := ReadBundle(&buf); err == nil || !strings.Contains(err.Error(), "surprise") {
			t.Errorf("ReadBundle = %v", err)
		}
	})
	t.Run("invalid manifest still returned", func(t *testing.T) {
		var buf bytes.Buffer
		writeTar(t, &buf, ManifestName, `{"protocol":1,"request_id":"r9","operation":"deploy","project":"x"}`)
		b, err := ReadBundle(&buf)
		if err == nil || b == nil || b.Request().RequestID != "r9" {
			t.Errorf("ReadBundle = %v, %v", b, err)
		}
	})
}
