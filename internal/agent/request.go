package agent

import (
	"archive/tar"
	"context"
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

// This file is the boundary between the wire protocol and the engine: it
// turns a protocol request (a manifest and its bundle) into an engine
// Request, and the engine's Result into the protocol's.

// Serve carries out a request read from a bundle, a deploy, whose payload
// (compose file, artifacts) is received from b, or a rollback, through the
// engine (Do), and returns its Result.
func (a *Agent) Serve(ctx context.Context, b *protocol.BundleReader) *protocol.Result {
	start := a.now()
	req := b.Request()
	res := a.serve(ctx, req, b)
	if res.Started.IsZero() {
		res.Started = start.UTC()
	}
	if res.Finished.IsZero() {
		res.Finished = a.now().UTC()
	}
	res.Duration(res.Finished.Sub(res.Started))
	return res
}

func (a *Agent) serve(ctx context.Context, req *protocol.Request, b *protocol.BundleReader) *protocol.Result {
	proj, err := a.cfg.Project(req.Project)
	if err != nil {
		return protocol.Refused(req, err)
	}
	kind := projectKind(proj)
	if req.Kind != "" && req.Kind != kind {
		return protocol.Refused(req, fmt.Errorf("project %q deploys %s, but the request sends %s (check .cicd.yaml's images:/artifacts: against the agent config)", proj.Name, kind, req.Kind))
	}
	er := Request{ID: req.RequestID, Project: proj.Name, Revision: req.Revision}
	switch req.Operation {
	case protocol.OpRollback:
		er.Operation = OpRollback
	case protocol.OpDeploy:
		er.Operation = OpDeploy
	default:
		return protocol.Refused(req, fmt.Errorf("unknown operation %q", req.Operation))
	}
	var stop func()
	if er.Operation == OpDeploy {
		if kind == protocol.KindFiles {
			for _, f := range req.FileRefs() {
				er.Files = append(er.Files, f.String())
			}
			er.Artifacts, stop = artifactsTar(req, b)
			defer stop()
		} else {
			refs, err := req.ImageRefs()
			if err != nil {
				return protocol.Refused(req, err)
			}
			for _, r := range refs {
				er.Images = append(er.Images, r.String())
			}
			if er.Compose, er.Spec, err = readReleaseFiles(req, b); err != nil {
				return protocol.Refused(req, err)
			}
		}
	}
	a.log.Printf("request %s: %s %s (from j-cicd %s)", req.RequestID, req.Operation, proj.Name, orUnknown(req.ClientVersion))
	untrack, err := a.track(proj.Name, req.RequestID)
	if err != nil {
		return protocol.Refused(req, fmt.Errorf("recording the request: %w (nothing was changed)", err))
	}
	defer untrack()
	res := toProtocol(a.Do(ctx, er))
	if res.Kind == "" {
		res.Kind = kind
	}
	return res
}

// artifactsTar re-frames a bundle's files (files/<name>, verified against
// their hashes as they are read) as the tar of name -> content the files
// target receives. Reading happens only if the engine gets as far as
// receiving; stop releases the copier either way.
func artifactsTar(req *protocol.Request, b *protocol.BundleReader) (io.Reader, func()) {
	names := map[string]string{}
	for _, f := range req.Files {
		names[f.Path] = f.Name
	}
	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		for {
			p, r, err := b.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				pw.CloseWithError(err)
				return
			}
			name, ok := names[p.Path]
			if !ok {
				pw.CloseWithError(fmt.Errorf("the bundle sends %s, which the manifest doesn't declare", p.Path))
				return
			}
			if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: p.Size, Typeflag: tar.TypeReg}); err != nil {
				pw.CloseWithError(err)
				return
			}
			if _, err := io.Copy(tw, r); err != nil {
				pw.CloseWithError(err)
				return
			}
		}
		pw.CloseWithError(tw.Close())
	}()
	return pr, func() { pr.Close() }
}

// toProtocol is the engine's Result as the protocol carries it. Files are
// recorded by content alone (sha256:<hex>); the protocol names them
// name@sha256:<hex>.
func toProtocol(r *Result) *protocol.Result {
	res := &protocol.Result{
		Protocol: protocol.Version, RequestID: r.RequestID, Operation: protocol.Operation(r.Operation),
		Project: r.Project, Kind: protocol.Kind(r.Kind), Revision: r.Revision, Outcome: protocol.Outcome(r.Outcome),
		PhaseReached: protocol.Phase(r.PhaseReached), FailedPhase: protocol.Phase(r.FailedPhase),
		Error: r.Error, Started: r.Started.UTC(), Finished: r.Finished.UTC(), Migrated: r.Migrated,
		Components: []protocol.Component{},
	}
	if res.Error == "" && r.Err != nil {
		res.Error = r.Err.Error()
	}
	if r.Started.IsZero() {
		res.Started = time.Time{}
	}
	if r.Finished.IsZero() {
		res.Finished = time.Time{}
	}
	if rc := r.Recovered; rc != nil {
		res.Recovered = &protocol.Recovered{RequestID: rc.RequestID, Operation: protocol.Operation(rc.Operation),
			Phase: protocol.Phase(rc.Phase), Outcome: protocol.Outcome(rc.Outcome), Error: rc.Error}
	}
	if oj := r.OpenJournal; oj != nil {
		res.OpenJournal = &protocol.Journal{RequestID: oj.RequestID, Operation: protocol.Operation(oj.Operation), Phase: protocol.Phase(oj.Phase)}
	}
	for _, c := range r.Components {
		res.Components = append(res.Components, protocol.Component{
			Name: c.Name, Changed: c.Changed,
			From: releaseOf(c.Name, c.From), To: releaseOf(c.Name, c.To), Running: releaseOf(c.Name, c.Running),
		})
	}
	return res
}

func releaseOf(component string, r *Release) *protocol.Release {
	if r == nil {
		return nil
	}
	ref := r.Ref
	if !releaseFileComponent(component) && strings.HasPrefix(ref, "sha256:") {
		ref = component + "@" + ref
	}
	return &protocol.Release{Ref: ref, Tag: r.Tag, Since: r.Since, Origin: r.Origin}
}

func projectKind(p *Project) protocol.Kind {
	if p.IsFiles() {
		return protocol.KindFiles
	}
	return protocol.KindImages
}

// readReleaseFiles reads the compose file and agent spec a request
// declares, if any, in bundle order; nothing may follow them.
func readReleaseFiles(req *protocol.Request, b *protocol.BundleReader) (compose, spec []byte, err error) {
	read := func(pl *protocol.Payload, max int64, what string) ([]byte, error) {
		if pl == nil {
			return nil, nil
		}
		p, r, err := b.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("receiving the %s: %s was declared but not sent", what, pl.Path)
		}
		if err != nil {
			return nil, fmt.Errorf("receiving the %s: %w", what, err)
		}
		if p.Path != pl.Path {
			return nil, fmt.Errorf("receiving the %s: the bundle sends %s where %s was expected", what, p.Path, pl.Path)
		}
		data, err := protocol.ReadAll(r, max)
		if err != nil {
			return nil, fmt.Errorf("receiving the %s: %s: %w", what, p.Path, err)
		}
		return data, nil
	}
	if compose, err = read(req.ComposeFile, protocol.MaxCompose, "compose file"); err != nil {
		return nil, nil, err
	}
	if spec, err = read(req.AgentSpec, protocol.MaxSpec, "agent spec"); err != nil {
		return nil, nil, err
	}
	if _, _, err := b.Next(); !errors.Is(err, io.EOF) {
		return nil, nil, unexpectedEntry(err)
	}
	return compose, spec, nil
}

func unexpectedEntry(err error) error {
	if err == nil {
		return errors.New("the bundle has more entries than the manifest declares")
	}
	return err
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
	h := &protocol.Hello{Protocol: protocol.Version, AgentVersion: version, Features: Features}
	proj, err := a.cfg.Project(project)
	if err != nil {
		return h, err
	}
	proj = a.committedProject(proj)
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
	if !proj.IsFiles() {
		// Any release may bring a pre_swap with its spec.
		worst += preSwapStopGrace + 30*time.Second
	}
	hp.WorstCaseSeconds = worst.Seconds()
	h.Project = hp
	h.OpenJournal = a.openJournal(proj.Name)
	return h, nil
}

// openJournal is the project's open operation: one whose journal is
// still open in the state file (in progress if its lock is held,
// otherwise interrupted), else a request whose pid file is held.
func (a *Agent) openJournal(project string) *protocol.Journal {
	if st, err := LoadState(a.cfg.StateDir, project); err == nil && st.Journal != nil {
		j := st.Journal
		inProgress, _ := InProgress(a.cfg.StateDir, project)
		return &protocol.Journal{RequestID: j.RequestID, Operation: protocol.Operation(j.Operation),
			Phase: protocol.Phase(j.Phase), InProgress: inProgress}
	}
	return a.runningRequest(project)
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
