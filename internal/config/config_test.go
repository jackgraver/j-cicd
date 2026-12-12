package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// write puts body in a temp file and returns its path.
func write(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), DefaultFile)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func loadOK(t *testing.T, body, revision string) *Config {
	t.Helper()
	cfg, err := Load(write(t, body), revision)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg
}

func loadErr(t *testing.T, body string) string {
	t.Helper()
	_, err := Load(write(t, body), "")
	if err == nil {
		t.Fatalf("Load succeeded, want an error:\n%s", body)
	}
	return err.Error()
}

func TestLoadAppliesImageDefaults(t *testing.T) {
	cfg := loadOK(t, `
name: demo
images:
  - repository: ghcr.io/o/demo
`, "abc123456789")

	img := cfg.Images[0]
	if img.Dockerfile != "Dockerfile" || img.Context != "." {
		t.Errorf("dockerfile/context = %q/%q, want Dockerfile/.", img.Dockerfile, img.Context)
	}
	// Every build must leave behind a tag that still points at this image
	// after the next push moves "latest".
	want := []string{"latest", "abc123456789"}
	if strings.Join(img.Tags, ",") != strings.Join(want, ",") {
		t.Errorf("tags = %v, want %v", img.Tags, want)
	}
}

func TestLoadWithoutRevisionTagsLatestOnly(t *testing.T) {
	cfg := loadOK(t, "name: demo\nimages:\n  - repository: ghcr.io/o/demo\n", "")
	if len(cfg.Images[0].Tags) != 1 || cfg.Images[0].Tags[0] != "latest" {
		t.Errorf("tags = %v, want [latest]", cfg.Images[0].Tags)
	}
}

func TestLoadKeepsExplicitTags(t *testing.T) {
	cfg := loadOK(t, "name: demo\nimages:\n  - repository: ghcr.io/o/demo\n    tags: [v1]\n", "abc123")
	if len(cfg.Images[0].Tags) != 1 || cfg.Images[0].Tags[0] != "v1" {
		t.Errorf("tags = %v, want [v1]", cfg.Images[0].Tags)
	}
}

func TestLoadRejectsUnknownKeys(t *testing.T) {
	// A typo like "dockerFile" would otherwise be dropped silently and
	// the build would use the default Dockerfile instead.
	got := loadErr(t, `
name: demo
images:
  - repository: ghcr.io/o/demo
    dockerFile: backend/Dockerfile
`)
	if !strings.Contains(got, "dockerFile") {
		t.Errorf("error = %q, want it to name the unknown field", got)
	}
}

func TestLoadRejectsStepWithoutRun(t *testing.T) {
	// `sh -c ""` exits 0: "no test ran" must never look like "tests passed".
	got := loadErr(t, "name: demo\nsteps:\n  - name: test\n")
	if !strings.Contains(got, "steps[0].run is required") {
		t.Errorf("error = %q, want it to name the step with no run", got)
	}
}

func TestLoadRejectsDuplicateImageRefs(t *testing.T) {
	// Two images pushing one ref means the last build silently wins and
	// a deploy pulling that tag gets whichever it happened to be.
	got := loadErr(t, `
name: demo
images:
  - repository: ghcr.io/o/demo
    dockerfile: Dockerfile
    tags: [latest]
  - repository: ghcr.io/o/demo
    dockerfile: Dockerfile.dev
    tags: [latest, dev]
`)
	if !strings.Contains(got, "both push ghcr.io/o/demo:latest") {
		t.Errorf("error = %q, want it to name the colliding ref", got)
	}
}

func TestLoadAllowsSameRepositoryWithDistinctTags(t *testing.T) {
	loadOK(t, `
name: demo
images:
  - repository: ghcr.io/o/demo
    tags: [backend]
  - repository: ghcr.io/o/demo
    dockerfile: Dockerfile.dev
    tags: [frontend]
`, "")
}

func TestLoadValidationErrors(t *testing.T) {
	cases := []struct {
		name, body, want string
	}{
		{"empty file", "", "config is empty"},
		{"no name", "steps:\n  - run: make\n", "name is required"},
		{"nothing to do", "name: demo\n", "at least one step, image, artifact or deploy.run"},
		{"image without repository", "name: demo\nimages:\n  - name: backend\n", "images[0].repository is required"},
		{"empty tag", "name: demo\nimages:\n  - repository: r\n    tags: [\"\"]\n", "empty tag"},
		{"bad duration", "name: demo\ntimeout: soon\nsteps:\n  - run: make\n", "invalid duration"},
		{"negative duration", "name: demo\ntimeout: -5m\nsteps:\n  - run: make\n", "must not be negative"},
		{"malformed yaml", "name: [demo\n", "parsing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := loadErr(t, tc.body); !strings.Contains(got, tc.want) {
				t.Errorf("error = %q, want it to contain %q", got, tc.want)
			}
		})
	}
}

func TestLoadDefaultsStepNames(t *testing.T) {
	cfg := loadOK(t, "name: demo\nsteps:\n  - run: make build\n  - name: test\n    run: make test\n", "")
	if cfg.Steps[0].Name != "step 1" {
		t.Errorf("steps[0].name = %q, want \"step 1\"", cfg.Steps[0].Name)
	}
	if cfg.Steps[1].Name != "test" {
		t.Errorf("steps[1].name = %q, want \"test\"", cfg.Steps[1].Name)
	}
}

func TestStepTimeoutPrecedence(t *testing.T) {
	cfg := loadOK(t, `
name: demo
timeout: 10m
steps:
  - run: quick
  - run: slow
    timeout: 1h
  - run: unbounded
    timeout: 0s
`, "")

	const fallback = 42 * time.Minute
	cases := []struct {
		step int
		want time.Duration
	}{
		{0, 10 * time.Minute}, // inherits the config default
		{1, time.Hour},        // its own timeout wins
		{2, 0},                // explicit 0 means no limit
	}
	for _, tc := range cases {
		if got := cfg.StepTimeout(&cfg.Steps[tc.step], fallback); got != tc.want {
			t.Errorf("steps[%d] timeout = %v, want %v", tc.step, got, tc.want)
		}
	}
	if got := cfg.ImageTimeout(fallback); got != 10*time.Minute {
		t.Errorf("image timeout = %v, want 10m", got)
	}
}

func TestTimeoutFallsBackWhenUnset(t *testing.T) {
	cfg := loadOK(t, "name: demo\nsteps:\n  - run: make\n", "")
	const fallback = 7 * time.Minute
	if got := cfg.StepTimeout(&cfg.Steps[0], fallback); got != fallback {
		t.Errorf("step timeout = %v, want the fallback %v", got, fallback)
	}
	if got := cfg.ImageTimeout(fallback); got != fallback {
		t.Errorf("image timeout = %v, want the fallback %v", got, fallback)
	}
}

func TestImageLabel(t *testing.T) {
	named := Image{Name: "backend", Repository: "ghcr.io/o/demo"}
	if got := named.Label(); got != "backend" {
		t.Errorf("Label() = %q, want backend", got)
	}
	unnamed := Image{Repository: "ghcr.io/o/demo"}
	if got := unnamed.Label(); got != "ghcr.io/o/demo" {
		t.Errorf("Label() = %q, want the repository", got)
	}
}

func TestLoadDeployDefaults(t *testing.T) {
	cfg := loadOK(t, `
name: simple-track
images:
  - name: backend
    repository: ghcr.io/o/be
deploy:
  host: deploy@vps
`, "")
	d := cfg.Deploy
	if d.Command != DefaultAgentCommand || d.Project != "simple-track" {
		t.Errorf("command/project = %q/%q, want %q/simple-track", d.Command, d.Project, DefaultAgentCommand)
	}
	if got := cfg.DeployImages(); len(got) != 1 || got[0].Name != "backend" {
		t.Errorf("DeployImages = %v, want [backend]", got)
	}
}

func TestLoadDeployTimeoutFallsBack(t *testing.T) {
	cfg := loadOK(t, "name: d\ntimeout: 5m\nimages: [{repository: r}]\ndeploy: {host: h}\n", "")
	if got := cfg.DeployTimeout(time.Hour); got != 5*time.Minute {
		t.Errorf("DeployTimeout = %v, want the top-level 5m", got)
	}
	cfg = loadOK(t, "name: d\ntimeout: 5m\nimages: [{repository: r}]\ndeploy: {host: h, timeout: 2m}\n", "")
	if got := cfg.DeployTimeout(time.Hour); got != 2*time.Minute {
		t.Errorf("DeployTimeout = %v, want deploy's own 2m", got)
	}
}

func TestLoadRejectsBadDeploy(t *testing.T) {
	cases := map[string]struct{ body, want string }{
		"missing host": {
			"name: d\nimages: [{repository: r}]\ndeploy: {command: x}\n", "host is required",
		},
		"host looks like an ssh option": {
			"name: d\nimages: [{repository: r}]\ndeploy: {host: -oProxyCommand=x}\n", "not a valid ssh destination",
		},
		"nothing to deploy": {
			"name: d\nsteps: [{run: make}]\ndeploy: {host: h}\n", "no images",
		},
		// The name doubles as the agent's lock/state file name.
		"unsafe project name": {
			"name: my project\nimages: [{repository: r}]\ndeploy: {host: h}\n", "project \"my project\"",
		},
		"unknown image": {
			"name: d\nimages: [{name: be, repository: r}]\ndeploy: {host: h, images: [fe]}\n", "no images: entry has that name",
		},
		"duplicate image": {
			"name: d\nimages: [{name: be, repository: r}]\ndeploy: {host: h, images: [be, be]}\n", "twice",
		},
		"typo": {
			"name: d\nimages: [{repository: r}]\ndeploy: {hostname: h}\n", "hostname",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := loadErr(t, tc.body); !strings.Contains(got, tc.want) {
				t.Errorf("error = %q, want it to mention %q", got, tc.want)
			}
		})
	}
}

func TestLoadBranch(t *testing.T) {
	if cfg := loadOK(t, "name: app\nbranch: release/v2\nsteps:\n  - run: make\n", ""); cfg.Branch != "release/v2" {
		t.Errorf("branch = %q", cfg.Branch)
	}
	for _, bad := range []string{"-main", "my branch"} {
		if msg := loadErr(t, "name: app\nbranch: \""+bad+"\"\nsteps:\n  - run: make\n"); !strings.Contains(msg, "not a valid branch name") {
			t.Errorf("branch %q: err = %q", bad, msg)
		}
	}
}

func TestLoadVerifyDefaults(t *testing.T) {
	cfg := loadOK(t, `
name: d
images: [{repository: r}]
deploy:
  host: h
  verify:
    - url: https://example.com/version.json
      expect_body_contains: "{{revision}}"
    - url: http://example.com/health
      expect_status: 204
      timeout: 0s
`, "")
	v := cfg.Deploy.Verify
	if len(v) != 2 || v[0].ExpectStatus != 200 || v[0].RetryFor() != DefaultVerifyTimeout || v[0].ExpectBodyContains != RevisionPlaceholder {
		t.Errorf("verify[0] = %+v", v[0])
	}
	if v[1].ExpectStatus != 204 || v[1].RetryFor() != 0 {
		t.Errorf("verify[1] = %+v", v[1])
	}
}

func TestLoadRejectsBadVerify(t *testing.T) {
	cases := map[string]struct{ verify, want string }{
		"no url":        {"- expect_status: 200", "verify[0]: url"},
		"not http":      {"- url: ftp://example.com/x", "http:// or https://"},
		"no host":       {"- url: https:///version.json", "http:// or https://"},
		"bad status":    {"- url: https://e.com\n      expect_status: 999", "not an HTTP status"},
		"negative wait": {"- url: https://e.com\n      timeout: -1s", "negative"},
		"typo in a key": {"- url: https://e.com\n      expect_body: x", "expect_body"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			body := "name: d\nimages: [{repository: r}]\ndeploy:\n  host: h\n  verify:\n    " + tc.verify + "\n"
			path := filepath.Join(t.TempDir(), DefaultFile)
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path, ""); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestLoadArtifactDeploy(t *testing.T) {
	cfg := loadOK(t, `
name: tool
steps: [{run: go build -o bin/ ./...}]
artifacts:
  - {name: tool, path: ./bin/tool}
  - {name: tool-agent, path: bin/tool-agent}
deploy: {local: true}
`, "abc")
	if !cfg.Deploy.SendsArtifacts() || cfg.Deploy.Target() != LocalTarget {
		t.Fatalf("sends artifacts = %v, target = %q", cfg.Deploy.SendsArtifacts(), cfg.Deploy.Target())
	}
	if got := cfg.DeployArtifacts(); len(got) != 2 || got[0].Path != "bin/tool" {
		t.Errorf("DeployArtifacts = %+v, want both, paths cleaned", got)
	}
	if cfg.DeployImages() != nil {
		t.Errorf("DeployImages = %v, want none for an artifacts deploy", cfg.DeployImages())
	}
	if cfg.Deploy.Command != DefaultAgentCommand || cfg.Deploy.Project != "tool" {
		t.Errorf("command/project = %q/%q", cfg.Deploy.Command, cfg.Deploy.Project)
	}
}

func TestLoadDeployPicksKind(t *testing.T) {
	both := "name: d\nimages: [{name: be, repository: r}]\nartifacts: [{name: bin, path: b}]\n"
	cfg := loadOK(t, both+"deploy: {host: h, artifacts: [bin]}\n", "")
	if !cfg.Deploy.SendsArtifacts() || len(cfg.DeployArtifacts()) != 1 {
		t.Errorf("deploy.artifacts should select an artifacts deploy")
	}
	cfg = loadOK(t, both+"deploy: {host: h, images: [be]}\n", "")
	if cfg.Deploy.SendsArtifacts() || len(cfg.DeployImages()) != 1 {
		t.Errorf("deploy.images should select an images deploy")
	}
	// Artifacts without a deploy are still checked and reported.
	cfg = loadOK(t, "name: d\nsteps: [{run: make}]\nartifacts: [{name: bin, path: b}]\n", "")
	if cfg.DeployArtifacts() != nil {
		t.Errorf("DeployArtifacts without deploy: = %v", cfg.DeployArtifacts())
	}
}

func TestLoadRejectsBadArtifacts(t *testing.T) {
	both := "name: d\nimages: [{name: be, repository: r}]\nartifacts: [{name: bin, path: b}]\n"
	cases := map[string]struct{ body, want string }{
		"no path":      {"name: d\nartifacts: [{name: bin}]\n", "path is required"},
		"outside":      {"name: d\nartifacts: [{name: bin, path: ../bin}]\n", "inside the project"},
		"absolute":     {"name: d\nartifacts: [{name: bin, path: /usr/bin/x}]\n", "inside the project"},
		"bad name":     {"name: d\nartifacts: [{name: 'a b', path: b}]\n", "letters, digits"},
		"no name":      {"name: d\nartifacts: [{path: b}]\n", "letters, digits"},
		"twice":        {"name: d\nartifacts: [{name: b, path: b}, {name: b, path: c}]\n", "twice"},
		"ambiguous":    {both + "deploy: {host: h}\n", "say which"},
		"both listed":  {both + "deploy: {host: h, images: [be], artifacts: [bin]}\n", "one kind"},
		"unknown":      {both + "deploy: {host: h, artifacts: [nope]}\n", "no artifacts: entry"},
		"compose file": {"name: d\nartifacts: [{name: b, path: b}]\ndeploy: {host: h, compose_file: c.yml}\n", "compose_file goes with images"},
		"agent spec":   {"name: d\nartifacts: [{name: b, path: b}]\ndeploy: {host: h, agent_spec: s.yaml}\n", "agent_spec goes with images"},
		"host + local": {"name: d\nartifacts: [{name: b, path: b}]\ndeploy: {host: h, local: true}\n", "not both"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := loadErr(t, tc.body); !strings.Contains(got, tc.want) {
				t.Errorf("error = %q, want it to mention %q", got, tc.want)
			}
		})
	}
}

func TestLoadRemote(t *testing.T) {
	if cfg := loadOK(t, "name: app\nbranch: main\nremote: origin\nsteps:\n  - run: make\n", ""); cfg.Remote != "origin" {
		t.Errorf("remote = %q", cfg.Remote)
	}
	cases := map[string]struct{ body, want string }{
		"no branch": {"name: app\nremote: origin\nsteps:\n  - run: make\n", "remote: needs branch:"},
		"dash":      {"name: app\nbranch: main\nremote: \"-x\"\nsteps:\n  - run: make\n", "not a valid remote name"},
		"a url":     {"name: app\nbranch: main\nremote: \"https://x/y\"\nsteps:\n  - run: make\n", "not a valid remote name"},
	}
	for name, tc := range cases {
		if got := loadErr(t, tc.body); !strings.Contains(got, tc.want) {
			t.Errorf("%s: error = %q, want %q", name, got, tc.want)
		}
	}
}

func TestStepGroups(t *testing.T) {
	cfg := loadOK(t, `
name: demo
steps:
  - name: stamp
    run: ./stamp
  - name: vet
    group: checks
    run: go vet ./...
  - name: e2e
    group: checks
    run: ./e2e
  - name: lone
    group: solo
    run: ./lone
  - name: last
    run: ./last
  - name: again
    run: ./again
`, "")
	var got []string
	for _, g := range cfg.StepGroups() {
		var names []string
		for _, s := range g {
			names = append(names, s.Name)
		}
		got = append(got, strings.Join(names, "+"))
	}
	want := "stamp|vet+e2e|lone|last|again"
	if strings.Join(got, "|") != want {
		t.Errorf("groups = %s, want %s", strings.Join(got, "|"), want)
	}
	// The groups are views of Steps, not copies.
	if &cfg.StepGroups()[1][0] != &cfg.Steps[1] {
		t.Error("a group should be a subslice of Steps")
	}
}

func TestStepGroupsWithoutGroupsIsOnePerStep(t *testing.T) {
	cfg := loadOK(t, "name: demo\nsteps:\n  - run: a\n  - run: b\n", "")
	if g := cfg.StepGroups(); len(g) != 2 || len(g[0]) != 1 || len(g[1]) != 1 {
		t.Errorf("groups = %v, want one per step", g)
	}
}

func TestLoadRejectsBadGroups(t *testing.T) {
	for _, tc := range []struct{ name, steps, want string }{
		{"split group", `
  - {name: a, group: g, run: a}
  - {name: b, run: b}
  - {name: c, group: g, run: c}`, `steps[2] (c): group "g" is split by other steps`},
		{"split by another group", `
  - {name: a, group: g, run: a}
  - {name: b, group: h, run: b}
  - {name: c, group: g, run: c}`, `steps[2] (c): group "g" is split`},
		{"duplicate name", `
  - {name: test, group: g, run: a}
  - {name: test, group: g, run: b}`, `group "g" has two steps named "test"`},
		{"defaulted name collides", `
  - {name: step 2, group: g, run: a}
  - {group: g, run: b}`, `two steps named "step 2"`},
		{"blank group", `
  - {name: a, group: " ", run: a}`, "group must not be blank"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := loadErr(t, "name: demo\nsteps:"+tc.steps+"\n"); !strings.Contains(got, tc.want) {
				t.Errorf("error = %q, want it to contain %q", got, tc.want)
			}
		})
	}
	// The same name in different groups, or outside any, is fine.
	loadOK(t, `
name: demo
steps:
  - {name: test, group: g, run: a}
  - {name: other, group: g, run: a}
  - {name: test, group: h, run: b}
  - {name: test, run: c}
`, "")
}

func TestLoadImageAfter(t *testing.T) {
	cfg := loadOK(t, `
name: demo
steps:
  - {name: stamp, run: ./stamp}
  - {name: vet, group: checks, run: go vet ./...}
  - {name: e2e, group: checks, run: ./e2e}
images:
  - {name: be, repository: r/be, after: stamp}
  - {name: fe, repository: r/fe, after: vet}
  - {name: other, repository: r/other}
`, "")
	if got := cfg.Images[0].After + "," + cfg.Images[1].After + "," + cfg.Images[2].After; got != "stamp,vet," {
		t.Errorf("after = %q", got)
	}
	for _, tc := range []struct{ name, body, want string }{
		{"no such step", "name: d\nsteps: [{name: a, run: a}]\nimages: [{name: be, repository: r, after: b}]\n",
			`images[0] (be): after: "b" is not the name of a step`},
		{"no steps", "name: d\nimages: [{repository: r, after: b}]\n", `after: "b" is not the name of a step`},
		{"ambiguous", "name: d\nsteps: [{name: t, group: g, run: a}, {name: t, run: b}]\nimages: [{repository: r, after: t}]\n",
			`after: "t" names 2 steps`},
		{"defaulted name", "name: d\nsteps: [{run: a}]\nimages: [{repository: r, after: step 2}]\n", "is not the name of a step"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := loadErr(t, tc.body); !strings.Contains(got, tc.want) {
				t.Errorf("error = %q, want it to contain %q", got, tc.want)
			}
		})
	}
	// A defaulted step name can be named.
	loadOK(t, "name: d\nsteps: [{run: a}]\nimages: [{repository: r, after: step 1}]\n", "")
}

func TestStepReuse(t *testing.T) {
	cfg := loadOK(t, "name: demo\nsteps:\n  - name: e2e\n    run: ./e2e.sh\n    reuse: 6h\n  - run: make\n", "")
	if r := cfg.Steps[0].Reuse; r == nil || r.Duration != 6*time.Hour {
		t.Errorf("e2e reuse = %v, want 6h", r)
	}
	if cfg.Steps[1].Reuse != nil {
		t.Errorf("unset reuse = %v, want nil", cfg.Steps[1].Reuse)
	}
	if msg := loadErr(t, "name: demo\nsteps:\n  - name: e2e\n    run: ./e2e.sh\n    reuse: 0s\n"); !strings.Contains(msg, "reuse must be a positive duration") {
		t.Errorf("reuse: 0s error = %q", msg)
	}
	if msg := loadErr(t, "name: demo\nsteps:\n  - run: x\n    reuse: tree\n"); !strings.Contains(msg, "invalid duration") {
		t.Errorf("reuse: tree error = %q", msg)
	}
}

func TestLoadCommandDeploy(t *testing.T) {
	cfg := loadOK(t, `
name: site
branch: main
steps: [{run: npm ci}]
images: [{repository: r}]
deploy:
  run: npx wrangler deploy
  dir: ./worker
  rollback: npx wrangler rollback
  verify: [{url: "https://example.com/v"}]
`, "")
	d := cfg.Deploy
	if !d.IsCommand() || d.Dir != "worker" || d.Target() != CommandTarget || d.Verify[0].ExpectStatus != 200 {
		t.Errorf("deploy = %+v", d)
	}
	if imgs := cfg.DeployImages(); len(imgs) != 0 {
		t.Errorf("DeployImages = %v, want none: a command deploy sends nothing to an agent", imgs)
	}
	if d := loadOK(t, "name: s\nsteps: [{run: make}]\ndeploy: {run: make deploy}\n", "").Deploy; d.Project != "" || d.Command != "" {
		t.Errorf("a command deploy needs no images: or artifacts: and gets no agent defaults: %+v", d)
	}
}

func TestLoadRejectsBadCommandDeploy(t *testing.T) {
	cases := map[string]struct{ body, want string }{
		"run and host":      {"name: d\ndeploy: {run: x, host: h}\n", "run and host can't be combined"},
		"run and local":     {"name: d\ndeploy: {run: x, local: true}\n", "run and local"},
		"run and images":    {"name: d\nimages: [{name: be, repository: r}]\ndeploy: {run: x, images: [be]}\n", "run and images"},
		"run and compose":   {"name: d\ndeploy: {run: x, compose_file: c.yaml}\n", "run and compose_file"},
		"rollback alone":    {"name: d\nsteps: [{run: make}]\ndeploy: {rollback: x}\n", "run is required"},
		"dir outside":       {"name: d\ndeploy: {run: x, dir: ../up}\n", "inside the project"},
		"verify still read": {"name: d\ndeploy: {run: x, verify: [{url: ftp://x}]}\n", "verify[0]"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := loadErr(t, tc.body); !strings.Contains(got, tc.want) {
				t.Errorf("error = %q, want it to mention %q", got, tc.want)
			}
		})
	}
}
