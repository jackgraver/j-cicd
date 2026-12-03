package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"j-cicd/internal/protocol"
)

// This file is the boundary between the wire protocol and the deploy
// code: it turns a protocol request (a manifest and its bundle) into
// what Deploy, DeployFiles and Rollback's internals take. Refs are parsed
// by internal/protocol here, not by the regexes in agent.go and files.go.

// Serve carries out a request read from a bundle, a deploy, whose payload
// (compose file, artifacts) is received from b under the project's lock,
// or a rollback, and returns its Result.
//
// Until the deploy engine (ADR 0001, j-cicd-3) reports its phase and
// outcome directly, they are derived here from the error the deploy code
// returns, and the components from the state file before and after.
func (a *Agent) Serve(ctx context.Context, b *protocol.BundleReader) *protocol.Result {
	start := a.now()
	req := b.Request()
	var before *State
	err := a.do(ctx, req, b, func(st *State) { before = st.clone() })
	res := a.resultOf(req, err, before)
	res.Started, res.Finished = start.UTC(), a.now().UTC()
	res.Duration(res.Finished.Sub(res.Started))
	if err != nil {
		res.Error = err.Error()
	}
	return res
}

// refusal is a request refused before anything was locked or touched.
type refusal struct{ error }

func (r refusal) Unwrap() error { return r.error }

// do is Serve's body. snap is called with the project's state as the
// operation starts from it.
func (a *Agent) do(ctx context.Context, req *protocol.Request, b *protocol.BundleReader, snap func(*State)) error {
	proj, err := a.cfg.Project(req.Project)
	if err != nil {
		return refusal{err}
	}
	kind := projectKind(proj)
	if req.Kind != "" && req.Kind != kind {
		return refusal{fmt.Errorf("project %q deploys %s, but the request sends %s (check .cicd.yaml's images:/artifacts: against the agent config)", proj.Name, kind, req.Kind)}
	}
	var (
		releases []release
		rels     []fileRelease
		compose  []byte
	)
	switch {
	case req.Operation == protocol.OpRollback:
	case req.Operation != protocol.OpDeploy:
		return refusal{fmt.Errorf("unknown operation %q", req.Operation)}
	case kind == protocol.KindFiles:
		if rels, err = proj.fileReleases(req); err != nil {
			return refusal{err}
		}
	default:
		if releases, err = proj.imageReleases(req); err != nil {
			return refusal{err}
		}
		if compose, err = readCompose(req, b); err != nil {
			return refusal{fmt.Errorf("receiving the compose file: %w", err)}
		}
	}
	a.log.Printf("request %s: %s %s (from j-cicd %s)", req.RequestID, req.Operation, proj.Name, orUnknown(req.ClientVersion))
	untrack, err := a.track(proj.Name, req.RequestID)
	if err != nil {
		return fmt.Errorf("recording the request: %w (nothing was changed)", err)
	}
	defer untrack()

	if req.Operation == protocol.OpRollback {
		// Rollback takes the lock itself; the state read here is what it
		// starts from unless another deploy gets in first.
		if st, err := LoadState(a.cfg.StateDir, proj.Name); err == nil {
			snap(st)
		}
		return a.Rollback(ctx, proj.Name)
	}
	if kind == protocol.KindFiles {
		return a.locked(ctx, proj, func(st *State) error {
			snap(st)
			// Under the lock: pruning after another deploy can't then
			// delete what this one just received.
			if err := a.receiveBundle(proj, rels, req, b); err != nil {
				a.recordFilesUntouched(proj, st, rels, resultReceiveFailed)
				return fmt.Errorf("receiving artifacts: %w (nothing was changed)", err)
			}
			return a.deployFiles(ctx, proj, st, rels)
		})
	}
	return a.locked(ctx, proj, func(st *State) error {
		snap(st)
		target := st.composeCurrent()
		if compose != nil {
			if target, err = storeCompose(a.cfg.StateDir, proj.Name, compose); err != nil {
				return fmt.Errorf("storing the compose file: %w (nothing was changed)", err)
			}
		}
		return a.deploy(ctx, proj, st, releases, target)
	})
}

func projectKind(p *Project) protocol.Kind {
	if p.IsFiles() {
		return protocol.KindFiles
	}
	return protocol.KindImages
}

// clone is a deep copy of s.
func (s *State) clone() *State {
	data, err := json.Marshal(s)
	c := &State{Services: map[string]*ServiceState{}}
	if err == nil {
		_ = json.Unmarshal(data, c)
	}
	if c.Services == nil {
		c.Services = map[string]*ServiceState{}
	}
	return c
}

// outcomeOf classifies how the deploy code ended, from its error. The
// deploy code ends every path that changed something live with one of a
// few fixed phrases, so any other error stopped it before that.
func outcomeOf(err error) (outcome protocol.Outcome, reached, failed protocol.Phase) {
	if err == nil {
		return protocol.OutcomeCommitted, protocol.PhaseHealthy, ""
	}
	var ref refusal
	if errors.As(err, &ref) {
		return protocol.OutcomeRefused, "", ""
	}
	msg := err.Error()
	const rbFailed = "ROLLBACK FAILED, needs attention: "
	switch {
	case strings.Contains(msg, rbFailed):
		// A rollback with nothing to go back to (a first deploy) is
		// reported the same way; alone, it is a failure in place.
		rest := msg[strings.Index(msg, rbFailed)+len(rbFailed):]
		if strings.HasPrefix(rest, "no previous release of ") && !strings.Contains(rest, "\n") && strings.HasSuffix(rest, "the failed release was left in place") {
			return protocol.OutcomeFailedInPlace, protocol.PhaseRollingBack, protocol.PhaseApplying
		}
		return protocol.OutcomeRollbackFailed, protocol.PhaseRollbackFailed, protocol.PhaseApplying
	case strings.Contains(msg, "(rolled back to the previous release)"):
		return protocol.OutcomeRolledBack, protocol.PhaseRollingBack, protocol.PhaseApplying
	case strings.Contains(msg, "deploy succeeded but recording it failed"):
		return protocol.OutcomeUncommitted, protocol.PhaseHealthy, protocol.PhaseHealthy
	case errors.Is(err, errRestored):
		return protocol.OutcomeAborted, protocol.PhaseApplying, protocol.PhaseApplying
	case strings.Contains(msg, "pre_swap failed"):
		return protocol.OutcomeAborted, protocol.PhasePreDeployed, protocol.PhasePreDeployed
	case strings.Contains(msg, "pre_deploy failed"):
		return protocol.OutcomeAborted, protocol.PhaseStaged, protocol.PhaseStaged
	}
	return protocol.OutcomeAborted, protocol.PhaseReceived, protocol.PhaseReceived
}

// resultOf builds the Result of req, which ended with err, from the state
// the operation started from (before; nil if it never got that far) and
// the state it left.
func (a *Agent) resultOf(req *protocol.Request, err error, before *State) *protocol.Result {
	outcome, reached, failed := outcomeOf(err)
	res := &protocol.Result{
		Protocol: protocol.Version, RequestID: req.RequestID, Operation: req.Operation, Project: req.Project,
		Kind: req.Kind, Revision: req.Revision,
		Outcome: outcome, PhaseReached: reached, FailedPhase: failed, Components: []protocol.Component{},
	}
	proj, perr := a.cfg.Project(req.Project)
	if perr == nil {
		res.Kind = projectKind(proj)
	}
	if perr != nil || outcome == protocol.OutcomeRefused || before == nil {
		return res
	}
	after, lerr := LoadState(a.cfg.StateDir, proj.Name)
	if lerr != nil {
		after = before
	}
	requested := map[string]protocol.Release{}
	if req.Operation == protocol.OpDeploy {
		if rs, err := proj.imageReleases(req); err == nil {
			for _, r := range rs {
				requested[r.svc.Name] = protocol.Release{Ref: r.ref, Tag: r.tag}
			}
		}
		if rs, err := proj.fileReleases(req); err == nil {
			for _, r := range rs {
				requested[r.file.Name] = protocol.Release{Ref: r.ref(), Tag: r.rev}
			}
		}
	}
	anyChanged := false
	for _, name := range componentNames(proj) {
		c, ok := component(name, before.Services[name], after.Services[name], requested, outcome)
		if !ok {
			continue
		}
		anyChanged = anyChanged || (c.From == nil) != (c.Running == nil) || c.From != nil && c.Running != nil && c.From.Ref != c.Running.Ref
		res.Components = append(res.Components, c)
	}
	if c, ok := composeComponent(before.Compose, after.Compose); ok {
		anyChanged = true
		res.Components = append(res.Components, c)
	}
	if outcome == protocol.OutcomeCommitted && !anyChanged {
		res.Outcome, res.PhaseReached = protocol.OutcomeNothingToDo, protocol.PhaseStaged
		for i := range res.Components {
			res.Components[i].Changed = false
		}
	}
	return res
}

func componentNames(p *Project) []string {
	var names []string
	for _, s := range p.Services {
		names = append(names, s.Name)
	}
	for _, f := range p.Files {
		names = append(names, f.Name)
	}
	return names
}

// component is one service's or file's part in an operation, from its
// state before and after, and false if the operation didn't concern it.
func component(name string, before, after *ServiceState, requested map[string]protocol.Release, outcome protocol.Outcome) (protocol.Component, bool) {
	if before == nil {
		before = &ServiceState{}
	}
	if after == nil {
		after = &ServiceState{}
	}
	want, isRequested := requested[name]
	touched := !after.LastDeploy.Equal(before.LastDeploy)
	if !isRequested && !touched {
		return protocol.Component{}, false
	}
	c := protocol.Component{Name: name, From: releaseOf(name, before.Current, before.CurrentTag)}
	switch {
	case after.Current != before.Current:
		c.To = releaseOf(name, after.Current, after.CurrentTag)
	case touched && after.LastAttempt != "":
		c.To = &protocol.Release{Ref: after.LastAttempt, Tag: tagOf(after.LastAttempt, want)}
	case isRequested:
		c.To = &want
	}
	c.Changed = touched && outcome != protocol.OutcomeAborted
	switch outcome {
	case protocol.OutcomeRollbackFailed:
		// Nothing can be said about what runs.
	case protocol.OutcomeFailedInPlace, protocol.OutcomeUncommitted:
		c.Running = c.To
	default:
		c.Running = releaseOf(name, after.Current, after.CurrentTag)
	}
	return c, true
}

// releaseOf is a recorded release as the protocol names it: an image by
// its repo@sha256:..., a file (recorded as sha256:<hex>) as
// name@sha256:<hex>. Nil for none.
func releaseOf(name, current, tag string) *protocol.Release {
	if current == "" {
		return nil
	}
	if strings.HasPrefix(current, "sha256:") {
		current = name + "@" + current
	}
	return &protocol.Release{Ref: current, Tag: tag}
}

// tagOf is the tag of an attempted ref: its own if it was sent as
// repo:tag, else the one requested.
func tagOf(ref string, want protocol.Release) string {
	if r, err := protocol.ParseImageRef(ref); err == nil && r.Tag != "" {
		return r.Tag
	}
	return want.Tag
}

// composeComponent is the compose file's part in an operation, and false
// if it didn't change.
func composeComponent(before, after *ComposeState) (protocol.Component, bool) {
	cur := func(c *ComposeState) string {
		if c == nil {
			return ""
		}
		return c.Current
	}
	from, to := cur(before), cur(after)
	if from == to {
		return protocol.Component{}, false
	}
	rel := func(h string) *protocol.Release {
		if h == "" {
			return &protocol.Release{Ref: "configured"}
		}
		return &protocol.Release{Ref: "sha256:" + h}
	}
	return protocol.Component{Name: protocol.ComposeFileComponent, Changed: true, From: rel(from), To: rel(to), Running: rel(to)}, true
}

// imageReleases maps each image of req to the service that runs its
// repository. As in resolve, a repository the project doesn't track is
// an error, not a skip.
func (p *Project) imageReleases(req *protocol.Request) ([]release, error) {
	refs, err := req.ImageRefs()
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return nil, errors.New("no images to deploy")
	}
	seen := map[string]bool{}
	out := make([]release, 0, len(refs))
	for _, ref := range refs {
		svc := p.serviceFor(ref.Repository)
		if svc == nil {
			return nil, fmt.Errorf("project %q has no service for repository %s (check services: in the agent config against images: in .cicd.yaml)", p.Name, ref.Repository)
		}
		if seen[svc.Name] {
			return nil, fmt.Errorf("service %q was given two images", svc.Name)
		}
		seen[svc.Name] = true
		r := release{svc: svc, ref: ref.String(), tag: ref.Tag}
		if ref.Digest != "" {
			r.digest = ref.String()
		}
		out = append(out, r)
	}
	return out, nil
}

// fileReleases maps each file of req to the file of the project it
// replaces. As in resolveFiles, an unknown name is an error.
func (p *Project) fileReleases(req *protocol.Request) ([]fileRelease, error) {
	if len(req.Files) == 0 {
		return nil, errors.New("no artifacts to deploy")
	}
	seen := map[string]bool{}
	out := make([]fileRelease, 0, len(req.Files))
	for _, ref := range req.FileRefs() {
		f := p.fileNamed(ref.Name)
		if f == nil {
			return nil, fmt.Errorf("project %q has no file %q (check files: in the agent config against artifacts: in .cicd.yaml)", p.Name, ref.Name)
		}
		if seen[f.Name] {
			return nil, fmt.Errorf("file %q was given twice", f.Name)
		}
		seen[f.Name] = true
		out = append(out, fileRelease{file: f, hash: ref.SHA256, rev: req.Revision})
	}
	return out, nil
}

// readCompose reads the compose file a request declares, if any. It is
// the only entry an images bundle carries.
func readCompose(req *protocol.Request, b *protocol.BundleReader) ([]byte, error) {
	if req.ComposeFile == nil {
		if _, _, err := b.Next(); !errors.Is(err, io.EOF) {
			return nil, unexpectedEntry(err)
		}
		return nil, nil
	}
	p, r, err := b.Next()
	if errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s was declared but not sent", req.ComposeFile.Path)
	}
	if err != nil {
		return nil, err
	}
	data, err := protocol.ReadAll(r, protocol.MaxCompose)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p.Path, err)
	}
	if _, _, err := b.Next(); !errors.Is(err, io.EOF) {
		return nil, unexpectedEntry(err)
	}
	return data, nil
}

func unexpectedEntry(err error) error {
	if err == nil {
		return errors.New("the bundle has more entries than the manifest declares")
	}
	return err
}

// receiveBundle stores each file the bundle carries in the project's blob
// store, verified against its hash on the way. A declared file that
// isn't sent must already be stored.
func (a *Agent) receiveBundle(proj *Project, rels []fileRelease, req *protocol.Request, b *protocol.BundleReader) error {
	byPath := map[string]fileRelease{}
	for i, f := range req.Files {
		byPath[f.Path] = rels[i]
	}
	for {
		p, r, err := b.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		rel := byPath[p.Path]
		if err := storeBlob(a.cfg.StateDir, proj.Name, rel.hash, rel.file.Name, r); err != nil {
			return fmt.Errorf("%s: %w", rel.file.Name, err)
		}
		a.log.Printf("[%s] received %d bytes, sha256:%s verified", rel.file.Name, p.Size, shortID(rel.hash))
	}
	for i, f := range req.Files {
		if b.Received(f.Path) {
			continue
		}
		if _, err := os.Stat(blobPath(a.cfg.StateDir, proj.Name, rels[i].hash, rels[i].file.Name)); err != nil {
			return fmt.Errorf("%s was not sent and isn't in the agent's store", rels[i].ref())
		}
	}
	return nil
}

func orUnknown(s string) string {
	if s == "" {
		return "(unknown version)"
	}
	return s
}

// A request in progress is recorded in <state_dir>/<project>.requests/
// <request-id>.pid, holding the pid of the process carrying it out, which
// keeps a flock on the file for as long as it runs. That is how `cancel`,
// which arrives over a second connection, finds the process to signal.
// The flock tells a live request from a file left behind by a crash, so
// a reused pid is never signalled.

func requestPath(stateDir, project, id string) string {
	return filepath.Join(stateDir, project+".requests", id+".pid")
}

// track records this process as carrying out request id of project until
// the returned func is called.
func (a *Agent) track(project, id string) (func(), error) {
	if !protocol.ValidRequestID(id) {
		return nil, fmt.Errorf("request id %q is not valid", id)
	}
	path := requestPath(a.cfg.StateDir, project, id)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	unlock, err := lockFile(context.Background(), path, func() {})
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		unlock()
		return nil, err
	}
	return func() {
		os.Remove(path)
		unlock()
	}, nil
}

// Cancel asks the process carrying out request id of project to stop:
// it gets SIGTERM, which cancels the operation and makes a deploy roll
// back, as Ctrl-C does. It reports whether such a process was running;
// cancelling a request that has finished (or never ran here) is not an
// error, so a cancel that races the end of a deploy is harmless.
func (a *Agent) Cancel(project, id string) (bool, error) {
	if _, err := a.cfg.Project(project); err != nil {
		return false, err
	}
	if !protocol.ValidRequestID(id) {
		return false, fmt.Errorf("request id %q is not valid", id)
	}
	path := requestPath(a.cfg.StateDir, project, id)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Probe the flock without waiting: taking it means no process holds
	// it, so the file is a crash's leftover.
	probe, cancel := context.WithCancel(context.Background())
	cancel()
	unlock, err := lockFile(probe, path, func() {})
	if err == nil {
		unlock()
		os.Remove(path)
		return false, nil
	}
	if !errors.Is(err, context.Canceled) {
		return false, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return false, fmt.Errorf("%s doesn't hold a pid", path)
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false, err
	}
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		if errors.Is(err, os.ErrProcessDone) {
			return false, nil
		}
		return false, err
	}
	a.log.Printf("sent SIGTERM to pid %d, carrying out request %s of %q", pid, id, project)
	return true, nil
}

// Hello is the agent's side of the build host's handshake: the protocol it
// speaks and its view of the project, so a mismatch fails a run in its
// preflight rather than after the build. project nil (an unknown name)
// is answered with no project, and the error.
func (a *Agent) Hello(project, version string) (*protocol.Hello, error) {
	h := &protocol.Hello{Protocol: protocol.Version, AgentVersion: version}
	proj, err := a.cfg.Project(project)
	if err != nil {
		return h, err
	}
	hp := &protocol.HelloProject{
		Name: proj.Name, Kind: projectKind(proj), Components: []protocol.HelloComponent{},
		TimeoutSeconds:       proj.timeout().Seconds(),
		HealthTimeoutSeconds: proj.healthTimeout().Seconds(),
	}
	for _, s := range proj.Services {
		hp.Components = append(hp.Components, protocol.HelloComponent{Name: s.Name, Repository: s.Repository})
	}
	for _, f := range proj.Files {
		hp.Components = append(hp.Components, protocol.HelloComponent{Name: f.Name})
	}
	// A deploy's budget, then a fresh one for its rollback, plus the
	// grace a timed-out pre_swap gets to stop.
	worst := 2 * proj.timeout()
	if proj.PreSwap != nil {
		worst += preSwapStopGrace + 30*time.Second
	}
	hp.WorstCaseSeconds = worst.Seconds()
	h.Project = hp
	h.OpenJournal = a.runningRequest(proj.Name)
	return h, nil
}

// runningRequest is a request of project in progress, nil if none is.
func (a *Agent) runningRequest(project string) *protocol.Journal {
	dir := filepath.Dir(requestPath(a.cfg.StateDir, project, "x"))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".pid")
		if !ok {
			continue
		}
		probe, cancel := context.WithCancel(context.Background())
		cancel()
		unlock, err := lockFile(probe, filepath.Join(dir, e.Name()), func() {})
		if err == nil {
			unlock()
			continue
		}
		return &protocol.Journal{RequestID: id, InProgress: true}
	}
	return nil
}
