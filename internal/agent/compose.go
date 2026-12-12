package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// composeTarget deploys a compose project's images: tags are pinned to
// the digests they resolve to before anything runs, only the services
// that change are recreated (--no-deps), untouched services stay pinned
// to their recorded digests, and the compose file and spec sent with a
// release are stored and are components like any other, so they go back
// with a rollback.
type composeTarget struct {
	a    *Agent
	proj *Project
}

func (t *composeTarget) Kind() Kind { return KindImages }

var (
	digestRef = regexp.MustCompile(`^([^@\s]+)@(sha256:[a-f0-9]{64})$`)
	tagName   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
)

// parseRef splits a requested reference into repository and either a tag
// or a full digest reference.
func parseRef(ref string) (repo, tag, digest string, err error) {
	if m := digestRef.FindStringSubmatch(ref); m != nil {
		return m[1], "", ref, nil
	}
	i := strings.LastIndex(ref, ":")
	// A colon followed by a slash is a registry port, not a tag.
	if i <= 0 || strings.Contains(ref[i+1:], "/") {
		return "", "", "", fmt.Errorf("%q is neither repository:tag nor repository@sha256:<digest>", ref)
	}
	repo, tag = ref[:i], ref[i+1:]
	if !tagName.MatchString(tag) {
		return "", "", "", fmt.Errorf("%q has an invalid tag", ref)
	}
	if tag == "latest" {
		// The agent records a digest either way, but "latest" says nothing
		// about which build was meant, and is the tag most likely to have
		// moved again between the push and this pull.
		return "", "", "", fmt.Errorf("%q: deploy a per-commit tag or a digest, not latest", ref)
	}
	return repo, tag, "", nil
}

// Want maps each ref the build host sent to the service that runs its
// repository. A repository the project doesn't track is an error, not a
// skip: it means .cicd.yaml and this config disagree about image names,
// and that mismatch is otherwise silent in both directions (green build,
// green deploy, production unchanged).
func (t *composeTarget) Want(req *Request) (Releases, error) {
	p, spec := t.proj, Release{}
	if req.Spec != nil {
		s, err := ParseSpec(req.Spec)
		if err != nil {
			return nil, fmt.Errorf("the release's agent spec: %w", err)
		}
		p, spec = p.withSpec(s), Release{Ref: "sha256:" + sha256Hex(req.Spec)}
	} else if len(p.Services) == 0 {
		return nil, fmt.Errorf("project %q has no services: in the agent config, so each deploy must send them (deploy.agent_spec in .cicd.yaml)", p.Name)
	}
	// Revision is allowed: the build host sends it with every deploy, and
	// it is recorded in the result. Only files mark an artifacts request.
	if len(req.Files) > 0 || req.Artifacts != nil {
		return nil, fmt.Errorf("project %q runs compose services, so it is deployed with images, not artifacts", p.Name)
	}
	if len(req.Images) == 0 {
		return nil, errors.New("no images to deploy")
	}
	want := Releases{}
	for _, ref := range req.Images {
		repo, tag, _, err := parseRef(ref)
		if err != nil {
			return nil, err
		}
		svc := p.serviceFor(repo)
		if svc == nil {
			return nil, fmt.Errorf("project %q has no service for repository %s (check services: in the agent spec or config against images: in .cicd.yaml)", p.Name, repo)
		}
		if _, dup := want[svc.Name]; dup {
			return nil, fmt.Errorf("service %q was given two images", svc.Name)
		}
		want[svc.Name] = Release{Ref: ref, Tag: tag}
	}
	if req.Compose != nil {
		want[ComposeComponent] = Release{Ref: "sha256:" + sha256Hex(req.Compose)}
	}
	// Always wanted, unlike the compose file: a deploy without a spec runs
	// the config's services:, which needn't match a spec still recorded.
	want[SpecComponent] = spec
	return want, nil
}

// Receive stores the compose file and spec sent with the deploy, if any,
// under their content hashes.
func (t *composeTarget) Receive(req *Request) error {
	if req.Compose != nil {
		if _, err := composeFiles.store(t.a.cfg.StateDir, t.proj.Name, req.Compose); err != nil {
			return fmt.Errorf("storing the compose file: %w", err)
		}
	}
	if req.Spec != nil {
		if _, err := specFiles.store(t.a.cfg.StateDir, t.proj.Name, req.Spec); err != nil {
			return fmt.Errorf("storing the agent spec: %w", err)
		}
	}
	return nil
}

// Stage pulls the wanted images and pins each to the digest it resolved
// to. From here on only the digest is used, so what runs (and what is
// recorded for rollback) can't change if the tag is moved later.
func (t *composeTarget) Stage(ctx context.Context, committed, want Releases) (Plan, error) {
	a := t.a
	curCompose, newCompose, composeChanged := wantedFile(committed, want, ComposeComponent)
	curSpec, newSpec, specChanged := wantedFile(committed, want, SpecComponent)
	configChanged := composeChanged || specChanged
	p, err := t.projectFor(Releases{ComposeComponent: newCompose, SpecComponent: newSpec})
	if err != nil {
		return Plan{}, err
	}

	var svcs []string
	for _, s := range p.Services {
		if _, ok := want[s.Name]; ok {
			svcs = append(svcs, s.Name)
		}
	}
	for name := range want {
		if !releaseFileComponent(name) && p.serviceNamed(name) == nil {
			return Plan{}, fmt.Errorf("project %q has no service %q", p.Name, name)
		}
	}
	// Pull first, separately: if the registry is unreachable or the tag
	// doesn't exist, nothing has been touched yet. Pulling a digest again
	// matters too: a rollback's image may have been pruned locally.
	pull := Releases{}
	for k, v := range committed {
		pull[k] = v
	}
	for k, v := range want {
		pull[k] = v
	}
	if len(svcs) > 0 {
		if err := a.compose(ctx, p, imageEnv(p, pull), append([]string{"pull"}, svcs...)...); err != nil {
			return Plan{}, fmt.Errorf("pulling: %w", err)
		}
	}

	var plan Plan
	for _, name := range svcs {
		w := want[name]
		if !digestRef.MatchString(w.Ref) {
			digest, err := t.repoDigest(ctx, p.serviceNamed(name), w.Ref)
			if err != nil {
				return Plan{}, fmt.Errorf("resolving %s: %w", w.Ref, err)
			}
			w.Ref = digest
		}
		ch := Change{Component: name, To: w}
		if cur, ok := committed[name]; ok {
			if cur.same(w) && !configChanged {
				a.log.Printf("[%s] already running %s", name, cur.Label())
				continue
			}
			ch.From = &cur
		}
		plan.Changes = append(plan.Changes, ch)
	}
	if configChanged {
		// A new compose file or spec can change any service's config
		// (environment, ports, healthcheck, image variable), so every
		// deployed service is brought up with it; compose itself recreates
		// only those whose config actually differs. Services never
		// deployed are left alone.
		if composeChanged {
			a.log.Printf("compose file changed (%s -> %s): applying it to every deployed service", curCompose.Label(), newCompose.Label())
		}
		if specChanged {
			a.log.Printf("agent spec changed (%s -> %s): applying it to every deployed service", curSpec.Label(), newSpec.Label())
		}
		var all []Change
		for _, s := range p.Services {
			if c, ok := plan.change(s.Name); ok {
				all = append(all, c)
			} else if cur, ok := committed[s.Name]; ok {
				all = append(all, Change{Component: s.Name, From: &cur, To: cur.bare()})
			}
		}
		for _, f := range []struct {
			component string
			changed   bool
			to        Release
		}{{ComposeComponent, composeChanged, newCompose}, {SpecComponent, specChanged, newSpec}} {
			if !f.changed {
				continue
			}
			from := committed[f.component]
			all = append(all, Change{Component: f.component, From: &from, To: f.to})
		}
		plan.Changes = all
	}
	return plan, nil
}

// wantedFile is a release file component's committed release, the one to
// run, and whether that is a change.
func wantedFile(committed, want Releases, component string) (cur, next Release, changed bool) {
	if c, ok := committed[component]; ok {
		cur = c.bare()
	}
	if w, ok := want[component]; ok && !w.same(cur) {
		return cur, w, true
	}
	return cur, cur, false
}

// projectFor is the project as it runs the releases in rs: with their
// compose file and spec ("" for the config's own), each checked to be
// stored and intact before it's used.
func (t *composeTarget) projectFor(rs Releases) (*Project, error) {
	p := t.proj
	dir, name := t.a.cfg.StateDir, t.proj.Name
	if r := rs[SpecComponent]; r.Ref != "" {
		data, err := specFiles.read(dir, name, r)
		if err != nil {
			return nil, err
		}
		s, err := ParseSpec(data)
		if err != nil {
			return nil, fmt.Errorf("the stored agent spec %s: %w", r.Label(), err)
		}
		p = p.withSpec(s)
	} else if len(p.Services) == 0 {
		return nil, fmt.Errorf("project %q has no services: in the agent config, and its release has no agent spec", name)
	}
	if r := rs[ComposeComponent]; r.Ref != "" {
		if _, err := composeFiles.read(dir, name, r); err != nil {
			return nil, err
		}
		q := *p
		q.inUse = composeFiles.path(dir, name, hexOf(r.Ref))
		p = &q
	}
	return p, nil
}

// repoDigest returns the repo@sha256:... docker recorded for ref's tag
// when it pulled it.
func (t *composeTarget) repoDigest(ctx context.Context, svc *Service, ref string) (string, error) {
	out, err := t.a.runner.Output(ctx, "", "docker", "image", "inspect",
		"--format", "{{range .RepoDigests}}{{println .}}{{end}}", ref)
	if err != nil {
		return "", err
	}
	prefix := svc.Repository + "@"
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); digestRef.MatchString(line) && strings.HasPrefix(line, prefix) {
			return line, nil
		}
	}
	return "", fmt.Errorf("docker recorded no digest for %s", ref)
}

// services lists the plan's compose services (the release files aside).
func services(p Plan) []string {
	var out []string
	for _, c := range p.Changes {
		if !releaseFileComponent(c.Component) {
			out = append(out, c.Component)
		}
	}
	return out
}

// Apply recreates the plan's services on their new digests, with the new
// compose file.
func (t *composeTarget) Apply(ctx context.Context, p Plan) error {
	return t.up(ctx, p.to(), services(p))
}

// Revert recreates them on their From releases, compose file and spec.
// The images are pulled again first: the old one may have been pruned.
func (t *composeTarget) Revert(ctx context.Context, p Plan) error {
	rs, names := p.from(), services(p)
	if len(names) == 0 {
		return nil
	}
	proj, err := t.projectFor(rs)
	if err != nil {
		return err
	}
	if err := t.a.compose(ctx, proj, imageEnv(proj, rs), append([]string{"pull"}, names...)...); err != nil {
		return fmt.Errorf("pulling: %w", err)
	}
	return t.up(ctx, rs, names)
}

func (t *composeTarget) up(ctx context.Context, rs Releases, names []string) error {
	if len(names) == 0 {
		return nil
	}
	proj, err := t.projectFor(rs)
	if err != nil {
		return err
	}
	// --no-deps: only the services that changed are recreated; stateful
	// dependencies like a database are never cycled by a deploy.
	if err := t.a.compose(ctx, proj, imageEnv(proj, rs), append([]string{"up", "-d", "--no-deps"}, names...)...); err != nil {
		return fmt.Errorf("starting: %w", err)
	}
	return nil
}

// Healthy waits for the named services' containers to pass their compose
// healthchecks.
func (t *composeTarget) Healthy(ctx context.Context, live Releases, names []string) error {
	var svcs []string
	for _, n := range names {
		if !releaseFileComponent(n) {
			svcs = append(svcs, n)
		}
	}
	if len(svcs) == 0 {
		return nil
	}
	proj, err := t.projectFor(live)
	if err != nil {
		return err
	}
	return t.a.waitHealthy(ctx, proj, imageEnv(proj, live), svcs)
}

// Abandon stops a pre_swap container an interrupted deploy left running:
// killing the compose client doesn't stop its container.
func (t *composeTarget) Abandon(ctx context.Context, j *Journal) error {
	if j.PreSwapContainer != "" {
		t.a.stopPreSwap(ctx, j.PreSwapContainer)
	}
	return nil
}

// Prune deletes stored compose files and specs (and stale temp files)
// other than those kept.
func (t *composeTarget) Prune(keep map[string][]Release) error {
	dir, name := t.a.cfg.StateDir, t.proj.Name
	return errors.Join(composeFiles.prune(dir, name, keep[ComposeComponent]), specFiles.prune(dir, name, keep[SpecComponent]))
}

// imageEnv sets every service's image variable to its release in rs.
// Pinning the untouched services too keeps compose from seeing them as
// changed and from falling back to whatever default tag the compose file
// names.
func imageEnv(proj *Project, rs Releases) []string {
	var env []string
	for _, svc := range proj.Services {
		if r, ok := rs[svc.Name]; ok {
			env = append(env, svc.ImageVar+"="+r.Ref)
		}
	}
	return env
}

// compose runs `docker compose` for proj with env set, from the compose
// file's directory so relative paths in it resolve as they do by hand.
func (a *Agent) compose(ctx context.Context, proj *Project, env []string, args ...string) error {
	name, argv := composeArgv(proj, env, args)
	a.log.Printf("%s %s", name, strings.Join(argv, " "))
	return a.runner.Run(ctx, filepath.Dir(proj.ComposeFile), name, argv...)
}

func (a *Agent) composeOutput(ctx context.Context, proj *Project, env []string, args ...string) ([]byte, error) {
	name, argv := composeArgv(proj, env, args)
	return a.runner.Output(ctx, filepath.Dir(proj.ComposeFile), name, argv...)
}

// composeArgv goes through env(1) so the variables reach compose without
// CommandRunner needing an environment parameter.
func composeArgv(proj *Project, env []string, args []string) (string, []string) {
	argv := append([]string{}, env...)
	argv = append(argv, "docker", "compose")
	if proj.inUse != "" {
		// A release's compose file lives in the state dir; keep the
		// configured file's directory as the project directory so the
		// compose project (and its containers) and relative paths in the
		// file are the same as ever.
		argv = append(argv, "--project-directory", filepath.Dir(proj.ComposeFile), "-f", proj.inUse)
	} else {
		argv = append(argv, "-f", proj.ComposeFile)
	}
	if proj.EnvFile != "" {
		argv = append(argv, "--env-file", proj.EnvFile)
	}
	return "env", append(argv, args...)
}

// waitHealthy waits until every container of every named service passes
// its compose healthcheck, failing fast on one that reports unhealthy or
// stops, and failing on timeout. The compose file's healthchecks are the
// signal; the agent doesn't probe anything itself.
func (a *Agent) waitHealthy(ctx context.Context, proj *Project, env []string, services []string) error {
	timeout := proj.healthTimeout()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	pending := append([]string{}, services...)
	stopped := func() error {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%s not healthy after %s", strings.Join(pending, ", "), timeout)
		}
		return ctx.Err()
	}
	warned := map[string]bool{}
	for {
		var still []string
		for _, svc := range pending {
			ready, noHealthcheck, err := a.serviceReady(ctx, proj, env, svc)
			if err != nil {
				if ctx.Err() != nil {
					return stopped()
				}
				return fmt.Errorf("service %s: %w", svc, err)
			}
			if noHealthcheck && !warned[svc] {
				a.log.Printf("[%s] warning: no healthcheck defined, so \"running\" is all that can be checked", svc)
				warned[svc] = true
			}
			if !ready {
				still = append(still, svc)
			}
		}
		if len(still) == 0 {
			a.log.Printf("healthy: %s", strings.Join(services, ", "))
			return nil
		}
		pending = still
		select {
		case <-ctx.Done():
			return stopped()
		case <-time.After(a.pollInterval):
		}
	}
}

// serviceReady reports whether all of svc's containers are up and healthy.
// An error means the service has definitively failed.
func (a *Agent) serviceReady(ctx context.Context, proj *Project, env []string, svc string) (ready, noHealthcheck bool, err error) {
	// -a: an exited container must be seen (and fail the deploy), not
	// mistaken for one that hasn't been created yet.
	out, err := a.composeOutput(ctx, proj, env, "ps", "-a", "-q", svc)
	if err != nil {
		return false, false, err
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return false, false, nil
	}
	ready = true
	for _, id := range ids {
		out, err := a.runner.Output(ctx, "", "docker", "inspect", "--format",
			"{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}", id)
		if err != nil {
			return false, false, err
		}
		fields := strings.Fields(string(out))
		if len(fields) != 2 {
			return false, false, fmt.Errorf("unexpected docker inspect output %q", out)
		}
		status, health := fields[0], fields[1]
		switch {
		case status == "exited" || status == "dead" || status == "restarting":
			return false, false, fmt.Errorf("container %s is %s", shortID(id), status)
		case health == "unhealthy":
			return false, false, fmt.Errorf("container %s is unhealthy", shortID(id))
		case health == "healthy":
		case health == "none" && status == "running":
			noHealthcheck = true
		default:
			ready = false
		}
	}
	return ready, noHealthcheck, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (p *Project) serviceNamed(name string) *Service {
	i := slices.IndexFunc(p.Services, func(s Service) bool { return s.Name == name })
	if i < 0 {
		return nil
	}
	return &p.Services[i]
}

// ShortDigest abbreviates repo@sha256:<64 hex> (or sha256:<64 hex>) to
// sha256:<12 hex>.
func ShortDigest(ref string) string {
	_, d, ok := strings.Cut(ref, "@")
	if !ok {
		d = ref
	}
	if len(d) > len("sha256:")+12 {
		d = d[:len("sha256:")+12]
	}
	return d
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// hexOf strips the sha256: prefix of a content hash.
func hexOf(s string) string { return strings.TrimPrefix(s, "sha256:") }
