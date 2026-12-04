package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// composeTarget deploys a compose project's images: tags are pinned to
// the digests they resolve to before anything runs, only the services
// that change are recreated (--no-deps), untouched services stay pinned
// to their recorded digests, and the compose file sent with a release is
// stored and is a component like any other, so it goes back with a
// rollback.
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
	p := t.proj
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
			return nil, fmt.Errorf("project %q has no service for repository %s (check services: in the agent config against images: in .cicd.yaml)", p.Name, repo)
		}
		if _, dup := want[svc.Name]; dup {
			return nil, fmt.Errorf("service %q was given two images", svc.Name)
		}
		want[svc.Name] = Release{Ref: ref, Tag: tag}
	}
	if req.Compose != nil {
		want[ComposeComponent] = Release{Ref: "sha256:" + sha256Hex(req.Compose)}
	}
	return want, nil
}

// Receive stores the compose file sent with the deploy, if any, under its
// content hash.
func (t *composeTarget) Receive(req *Request) error {
	if req.Compose == nil {
		return nil
	}
	if _, err := storeCompose(t.a.cfg.StateDir, t.proj.Name, req.Compose); err != nil {
		return fmt.Errorf("storing the compose file: %w", err)
	}
	return nil
}

// Stage pulls the wanted images and pins each to the digest it resolved
// to. From here on only the digest is used, so what runs (and what is
// recorded for rollback) can't change if the tag is moved later.
func (t *composeTarget) Stage(ctx context.Context, committed, want Releases) (Plan, error) {
	a, p := t.a, t.proj
	curCompose := Release{}
	if c, ok := committed[ComposeComponent]; ok {
		curCompose = c.bare()
	}
	newCompose, composeChanged := curCompose, false
	if w, ok := want[ComposeComponent]; ok && !w.same(curCompose) {
		newCompose, composeChanged = w, true
	}
	if err := t.checkStored(newCompose); err != nil {
		return Plan{}, err
	}
	newProj := t.withCompose(newCompose)

	var svcs []string
	for _, s := range p.Services {
		if _, ok := want[s.Name]; ok {
			svcs = append(svcs, s.Name)
		}
	}
	for name := range want {
		if name != ComposeComponent && p.serviceNamed(name) == nil {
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
		if err := a.compose(ctx, newProj, imageEnv(p, pull), append([]string{"pull"}, svcs...)...); err != nil {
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
			if cur.same(w) && !composeChanged {
				a.log.Printf("[%s] already running %s", name, cur.Label())
				continue
			}
			ch.From = &cur
		}
		plan.Changes = append(plan.Changes, ch)
	}
	if composeChanged {
		// A new compose file can change any service's config (environment,
		// ports, healthcheck), so every deployed service is brought up
		// with it; compose itself recreates only those whose config
		// actually differs. Services never deployed are left alone.
		a.log.Printf("compose file changed (%s -> %s): applying it to every deployed service", curCompose.Label(), newCompose.Label())
		var all []Change
		for _, s := range p.Services {
			if c, ok := plan.change(s.Name); ok {
				all = append(all, c)
			} else if cur, ok := committed[s.Name]; ok {
				all = append(all, Change{Component: s.Name, From: &cur, To: cur.bare()})
			}
		}
		from := curCompose
		if c, ok := committed[ComposeComponent]; ok {
			from = c
		}
		plan.Changes = append(all, Change{Component: ComposeComponent, From: &from, To: newCompose})
	}
	return plan, nil
}

// checkStored makes sure a stored compose file is there and intact
// before it's used (I6, S3).
func (t *composeTarget) checkStored(r Release) error {
	if r.Ref == "" {
		return nil
	}
	hash := hexOf(r.Ref)
	data, err := os.ReadFile(composePath(t.a.cfg.StateDir, t.proj.Name, hash))
	if err != nil {
		return fmt.Errorf("compose file %s: %w", r.Label(), err)
	}
	if sha256Hex(data) != hash {
		return fmt.Errorf("the stored compose file %s is corrupt", r.Label())
	}
	return nil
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

// services lists the plan's compose services (the compose file aside).
func services(p Plan) []string {
	var out []string
	for _, c := range p.Changes {
		if c.Component != ComposeComponent {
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

// Revert recreates them on their From releases and compose file. The
// images are pulled again first: the old one may have been pruned.
func (t *composeTarget) Revert(ctx context.Context, p Plan) error {
	rs, names := p.from(), services(p)
	if len(names) == 0 {
		return nil
	}
	if err := t.a.compose(ctx, t.withCompose(rs[ComposeComponent]), imageEnv(t.proj, rs), append([]string{"pull"}, names...)...); err != nil {
		return fmt.Errorf("pulling: %w", err)
	}
	return t.up(ctx, rs, names)
}

func (t *composeTarget) up(ctx context.Context, rs Releases, names []string) error {
	if len(names) == 0 {
		return nil
	}
	// --no-deps: only the services that changed are recreated; stateful
	// dependencies like a database are never cycled by a deploy.
	if err := t.a.compose(ctx, t.withCompose(rs[ComposeComponent]), imageEnv(t.proj, rs), append([]string{"up", "-d", "--no-deps"}, names...)...); err != nil {
		return fmt.Errorf("starting: %w", err)
	}
	return nil
}

// Healthy waits for the named services' containers to pass their compose
// healthchecks.
func (t *composeTarget) Healthy(ctx context.Context, live Releases, names []string) error {
	var svcs []string
	for _, n := range names {
		if n != ComposeComponent {
			svcs = append(svcs, n)
		}
	}
	if len(svcs) == 0 {
		return nil
	}
	return t.a.waitHealthy(ctx, t.withCompose(live[ComposeComponent]), imageEnv(t.proj, live), svcs)
}

// Abandon stops a pre_swap container an interrupted deploy left running:
// killing the compose client doesn't stop its container.
func (t *composeTarget) Abandon(ctx context.Context, j *Journal) error {
	if j.PreSwapContainer != "" {
		t.a.stopPreSwap(ctx, j.PreSwapContainer)
	}
	return nil
}

// Prune deletes stored compose files (and stale temp files) other than
// those kept.
func (t *composeTarget) Prune(keep map[string][]Release) error {
	dir := composeDir(t.a.cfg.StateDir, t.proj.Name)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	kept := map[string]bool{}
	for _, r := range keep[ComposeComponent] {
		if r.Ref != "" {
			kept[hexOf(r.Ref)+".yml"] = true
		}
	}
	var errs error
	for _, e := range entries {
		if !kept[e.Name()] {
			errs = errors.Join(errs, os.Remove(filepath.Join(dir, e.Name())))
		}
	}
	return errs
}

// withCompose returns the project set up to run the given compose file
// release ("" for the configured file).
func (t *composeTarget) withCompose(r Release) *Project {
	if r.Ref == "" {
		return t.proj
	}
	p := *t.proj
	p.inUse = composePath(t.a.cfg.StateDir, t.proj.Name, hexOf(r.Ref))
	return &p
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

func composeDir(stateDir, project string) string {
	return filepath.Join(stateDir, project+".compose")
}

func composePath(stateDir, project, hash string) string {
	return filepath.Join(composeDir(stateDir, project), hash+".yml")
}

// storeCompose saves a compose file sent with a deploy under its content
// hash, durably, and returns the hash. Storing the same file twice is a
// no-op.
func storeCompose(stateDir, project string, data []byte) (string, error) {
	hash := sha256Hex(data)
	dir := composeDir(stateDir, project)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := composePath(stateDir, project, hash)
	if existing, err := os.ReadFile(path); err == nil && sha256Hex(existing) == hash {
		return hash, nil
	}
	return hash, writeFileAtomic(path, data, 0o600)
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
