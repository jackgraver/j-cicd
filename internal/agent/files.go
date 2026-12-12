package agent

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// A files project is deployed from artifacts (binaries, mostly) instead of
// images, with the same guarantees as a compose deploy:
//
//   - the release is named by content: each file by its sha256, the way
//     an image is by its digest, and every stored copy is checked against
//     it before it's installed;
//   - nothing changes until everything that can be checked up front has
//     been (files received and verified, target directories writable,
//     the unit known to systemd, pre_deploy passed);
//   - each file is replaced atomically (written beside it, renamed over
//     it), so a running process keeps its old inode and nothing ever
//     sees half a binary;
//   - the unit is restarted and must stay up, then check: must pass, or
//     the previous files go back and the unit is restarted on them;
//   - every installed release is kept in <state_dir>/<project>.files/, so
//     rollback needs nothing from the build host.

// maxArtifact bounds one received file.
const maxArtifact = 2 << 30

var fileRef = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]{0,127})@sha256:([a-f0-9]{64})$`)

// filesTarget installs a files project's files and restarts its unit.
type filesTarget struct {
	a    *Agent
	proj *Project
}

func (t *filesTarget) Kind() Kind { return KindFiles }

// DeployFiles installs refs (name@sha256:<hex>) for a files project:
// receive them from artifacts (a tar of name -> content, which Serve makes from the request bundle; nil to
// deploy files already in the store), check everything that can be
// checked, replace the files, restart the unit, wait for it to stay up,
// run check:, and put the previous files back if any of that fails.
// revision is what the files were built from, for the record and check.
func (a *Agent) DeployFiles(ctx context.Context, projectName string, refs []string, revision string, artifacts io.Reader) error {
	return a.Do(ctx, Request{Operation: OpDeploy, Project: projectName, Files: refs, Revision: revision, Artifacts: artifacts}).Err
}

// Want maps each name@sha256:<hex> ref to the file it replaces. As with
// images, a name the project doesn't have is an error: it means
// .cicd.yaml and this config disagree.
func (t *filesTarget) Want(req *Request) (Releases, error) {
	p := t.proj
	if len(req.Images) > 0 || req.Compose != nil || req.Spec != nil {
		return nil, fmt.Errorf("project %q installs files (files: in the agent config), so it is deployed with artifacts, not images", p.Name)
	}
	if req.Revision != "" && !tagName.MatchString(req.Revision) {
		return nil, fmt.Errorf("revision %q is not a valid revision", req.Revision)
	}
	if len(req.Files) == 0 {
		return nil, errors.New("no artifacts to deploy")
	}
	want := Releases{}
	for _, ref := range req.Files {
		m := fileRef.FindStringSubmatch(ref)
		if m == nil {
			return nil, fmt.Errorf("%q is not name@sha256:<hex>", ref)
		}
		f := p.fileNamed(m[1])
		if f == nil {
			return nil, fmt.Errorf("project %q has no file %q (check files: in the agent config against artifacts: in .cicd.yaml)", p.Name, m[1])
		}
		if _, dup := want[f.Name]; dup {
			return nil, fmt.Errorf("file %q was given twice", f.Name)
		}
		want[f.Name] = Release{Ref: "sha256:" + m[2], Tag: req.Revision}
	}
	return want, nil
}

// Receive reads a tar of artifacts and stores each in the project's blob
// store, refusing any file that isn't one being deployed or doesn't hash
// to the sha256 its ref names. A file already stored needn't be sent
// again. It runs under the lock, so pruning after another deploy can't
// delete what this one just received.
func (t *filesTarget) Receive(req *Request) error {
	if req.Artifacts == nil {
		return nil
	}
	want, err := t.Want(req)
	if err != nil {
		return err
	}
	stateDir, project := t.a.cfg.StateDir, t.proj.Name
	got := map[string]bool{}
	tr := tar.NewReader(req.Artifacts)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("reading the artifacts sent: %w", err)
		}
		rel, ok := want[h.Name]
		switch {
		case !ok:
			return fmt.Errorf("%q was sent but isn't one of the files being deployed", h.Name)
		case got[h.Name]:
			return fmt.Errorf("%q was sent twice", h.Name)
		case h.Typeflag != tar.TypeReg:
			return fmt.Errorf("%q was sent as something other than a regular file", h.Name)
		case h.Size > maxArtifact:
			return fmt.Errorf("%q is %d bytes; the most the agent accepts is %d", h.Name, h.Size, int64(maxArtifact))
		}
		got[h.Name] = true
		if err := storeBlob(stateDir, project, hexOf(rel.Ref), h.Name, tr); err != nil {
			return fmt.Errorf("%s: %w", h.Name, err)
		}
		t.a.log.Printf("[%s] received %d bytes, %s verified", h.Name, h.Size, ShortDigest(rel.Ref))
	}
	for _, name := range sortedNames(want) {
		if got[name] {
			continue
		}
		if _, err := os.Stat(blobPath(stateDir, project, hexOf(want[name].Ref), name)); err != nil {
			return fmt.Errorf("%s@%s was not sent", name, want[name].Ref)
		}
	}
	return nil
}

// Stage checks everything a files deploy needs before it changes
// anything (each release stored and intact, its directory writable, the
// unit loaded), then compares what is on disk with what the state says
// was installed. A file the agent didn't put there (the release before
// the first deploy, or one replaced by hand since) is stored and adopted
// as the release to roll back to, so even the first deploy can be undone
// and a hand edit is never silently lost. Recovery of an interrupted
// deploy runs before this, so a crash is never mistaken for drift.
func (t *filesTarget) Stage(ctx context.Context, committed, want Releases) (Plan, error) {
	a, p := t.a, t.proj
	stateDir := a.cfg.StateDir
	for name := range want {
		if p.fileNamed(name) == nil {
			return Plan{}, fmt.Errorf("project %q has no file %q", p.Name, name)
		}
	}
	for _, f := range p.Files {
		w, ok := want[f.Name]
		if !ok {
			continue
		}
		got, err := hashFile(blobPath(stateDir, p.Name, hexOf(w.Ref), f.Name))
		if errors.Is(err, fs.ErrNotExist) {
			return Plan{}, fmt.Errorf("%s@%s isn't in the agent's store; deploy it from the build host (j-cicd deploy sends it)", f.Name, w.Ref)
		}
		if err != nil {
			return Plan{}, err
		}
		if got != hexOf(w.Ref) {
			return Plan{}, fmt.Errorf("[%s] the stored copy of %s is corrupt (it hashes to sha256:%s)", f.Name, ShortDigest(w.Ref), shortID(got))
		}
		if err := checkWritable(filepath.Dir(f.Path)); err != nil {
			return Plan{}, fmt.Errorf("[%s] can't install into %s: %w", f.Name, filepath.Dir(f.Path), err)
		}
	}
	if p.Systemd != nil {
		if err := a.checkUnitLoaded(ctx, p.Systemd); err != nil {
			return Plan{}, err
		}
	}

	plan := Plan{Adopt: Releases{}}
	for i := range p.Files {
		f := &p.Files[i]
		w, ok := want[f.Name]
		if !ok {
			continue
		}
		var from *Release
		if cur, ok := committed[f.Name]; ok {
			from = &cur
		}
		adopted, err := t.reconcile(f, from, w)
		if err != nil {
			return Plan{}, err
		}
		if adopted != nil {
			plan.Adopt[f.Name] = *adopted
			from = adopted
		}
		if from != nil && from.same(w) {
			a.log.Printf("[%s] already installed: %s", f.Name, w.Label())
			continue
		}
		if from == nil {
			a.log.Printf("[%s] warning: nothing is installed at %s yet, so this deploy cannot be rolled back", f.Name, f.Path)
		}
		plan.Changes = append(plan.Changes, Change{Component: f.Name, From: from, To: w})
	}
	if len(plan.Changes) > 0 && p.Systemd == nil && len(p.Check) == 0 {
		a.log.Printf("warning: %q has no systemd: unit and no check:, so nothing confirms the new files work", p.Name)
	}
	return plan, nil
}

// reconcile returns the release found at f's path if it isn't the one
// recorded (nil if it is, or if there is no file), keeping a copy of it.
func (t *filesTarget) reconcile(f *File, recorded *Release, want Release) (*Release, error) {
	live, err := hashFile(f.Path)
	if errors.Is(err, fs.ErrNotExist) {
		if recorded != nil {
			t.a.log.Printf("[%s] warning: %s is missing; its recorded release %s is what a rollback restores", f.Name, f.Path, recorded.Label())
		}
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("[%s] reading %s: %w", f.Name, f.Path, err)
	}
	if recorded != nil && hexOf(recorded.Ref) == live {
		return nil, nil
	}
	if recorded == nil {
		t.a.log.Printf("[%s] keeping the existing %s (sha256:%s) as the release to roll back to", f.Name, f.Path, shortID(live))
	} else {
		t.a.log.Printf("[%s] warning: %s was changed outside the agent (recorded %s, found sha256:%s); keeping the file found as the release to roll back to", f.Name, f.Path, recorded.Label(), shortID(live))
	}
	src, err := os.Open(f.Path)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	if err := storeBlob(t.a.cfg.StateDir, t.proj.Name, live, f.Name, src); err != nil {
		return nil, fmt.Errorf("[%s] keeping a copy of %s: %w", f.Name, f.Path, err)
	}
	r := Release{Ref: "sha256:" + live, Origin: OriginAdopted}
	if live == hexOf(want.Ref) {
		r.Tag = want.Tag
	}
	return &r, nil
}

// PreSwapName: files projects have no pre_swap.
func (t *filesTarget) PreSwapName(Plan) string { return "" }

// PreSwap: files projects have no pre_swap.
func (t *filesTarget) PreSwap(context.Context, Plan, string) error { return nil }

// Apply installs each new file and restarts the unit on them.
func (t *filesTarget) Apply(ctx context.Context, p Plan) error {
	for _, c := range p.Changes {
		if err := t.install(c.Component, c.To); err != nil {
			return err
		}
	}
	return t.restart(ctx)
}

// Revert installs each file's From release, whatever Apply left on disk,
// and restarts the unit: it may be running (or crash-looping on) the
// failed release.
func (t *filesTarget) Revert(ctx context.Context, p Plan) error {
	for _, c := range p.Changes {
		if err := t.install(c.Component, *c.From); err != nil {
			return err
		}
	}
	return t.restart(ctx)
}

func (t *filesTarget) restart(ctx context.Context) error {
	if t.proj.Systemd == nil {
		return nil
	}
	return t.a.restartUnit(ctx, t.proj.Systemd)
}

// Healthy waits for the unit (if any) to stay up, then runs check: (if
// any) with the revision of the first named file.
func (t *filesTarget) Healthy(ctx context.Context, live Releases, names []string) error {
	a, p := t.a, t.proj
	if p.Systemd != nil {
		if err := a.waitSettled(ctx, p); err != nil {
			a.unitLog(ctx, p.Systemd)
			return err
		}
	}
	if len(p.Check) == 0 {
		return nil
	}
	revision := ""
	if len(names) > 0 {
		revision = live[names[0]].Tag
	}
	cctx, cancel := context.WithTimeout(ctx, p.healthTimeout())
	defer cancel()
	a.log.Printf("check: %s", strings.Join(p.Check, " "))
	argv := append([]string{"J_CICD_PROJECT=" + p.Name, "J_CICD_REVISION=" + revision}, p.Check...)
	if err := a.runner.Run(cctx, "", "env", argv...); err != nil {
		if errors.Is(cctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("check timed out after %s", p.healthTimeout())
		}
		return fmt.Errorf("check failed: %w", err)
	}
	return nil
}

// install replaces a file with a stored release: copied beside the
// target (checked against its hash on the way), given its mode, synced,
// and renamed over the target, so the switch is atomic.
func (t *filesTarget) install(name string, r Release) error {
	f := t.proj.fileNamed(name)
	if f == nil {
		return fmt.Errorf("project %q has no file %q", t.proj.Name, name)
	}
	t.a.log.Printf("[%s] installing %s at %s", name, r.Label(), f.Path)
	if err := installFile(t.a.cfg.StateDir, t.proj.Name, f, hexOf(r.Ref)); err != nil {
		return fmt.Errorf("[%s] installing %s: %w", name, f.Path, err)
	}
	return nil
}

func installFile(stateDir, project string, f *File, hash string) error {
	src, err := os.Open(blobPath(stateDir, project, hash, f.Name))
	if err != nil {
		return err
	}
	defer src.Close()
	dir := filepath.Dir(f.Path)
	tmp, err := os.CreateTemp(dir, installTempPrefix(f)+"*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), src); err != nil {
		tmp.Close()
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != hash {
		tmp.Close()
		return fmt.Errorf("the stored copy of sha256:%s is corrupt (it hashes to sha256:%s)", shortID(hash), shortID(got))
	}
	if err := tmp.Chmod(f.mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), f.Path); err != nil {
		return err
	}
	return syncDirErr(dir)
}

// installTempPrefix is the name of an install's temp file beside f.
func installTempPrefix(f *File) string {
	return "." + filepath.Base(f.Path) + ".j-cicd-"
}

// Abandon removes install temp files a killed deploy left beside the
// installed files (a deferred remove doesn't run on SIGKILL).
func (t *filesTarget) Abandon(_ context.Context, _ *Journal) error {
	var errs error
	for i := range t.proj.Files {
		f := &t.proj.Files[i]
		matches, _ := filepath.Glob(filepath.Join(filepath.Dir(f.Path), installTempPrefix(f)+"*"))
		for _, m := range matches {
			t.a.log.Printf("[%s] removing %s, left by an interrupted install", f.Name, m)
			errs = errors.Join(errs, os.Remove(m))
		}
	}
	return errs
}

// Prune deletes stored releases other than those kept, and stale
// .incoming-* files left by a receive that was killed.
func (t *filesTarget) Prune(keep map[string][]Release) error {
	kept := map[string]bool{}
	for name, rs := range keep {
		for _, r := range rs {
			kept[filepath.Join(hexOf(r.Ref), name)] = true
		}
	}
	dir := blobDir(t.a.cfg.StateDir, t.proj.Name)
	hashes, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs error
	for _, h := range hashes {
		if !h.IsDir() {
			if strings.HasPrefix(h.Name(), ".incoming-") {
				errs = errors.Join(errs, os.Remove(filepath.Join(dir, h.Name())))
			}
			continue
		}
		files, err := os.ReadDir(filepath.Join(dir, h.Name()))
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		left := len(files)
		for _, f := range files {
			if kept[filepath.Join(h.Name(), f.Name())] {
				continue
			}
			if err := os.Remove(filepath.Join(dir, h.Name(), f.Name())); err != nil {
				errs = errors.Join(errs, err)
				continue
			}
			left--
		}
		if left == 0 {
			errs = errors.Join(errs, os.Remove(filepath.Join(dir, h.Name())))
		}
	}
	return errs
}

func blobDir(stateDir, project string) string {
	return filepath.Join(stateDir, project+".files")
}

// blobPath is where a release of a file is kept: by hash, then under the
// file's own name, so the copy is recognisable for what it is.
func blobPath(stateDir, project, hash, name string) string {
	return filepath.Join(blobDir(stateDir, project), hash, name)
}

// storeBlob saves r as the release of name with the given hash, durably,
// failing (and keeping nothing) if the contents hash to anything else.
// Storing a release that is already there is a no-op.
func storeBlob(stateDir, project, hash, name string, r io.Reader) error {
	path := blobPath(stateDir, project, hash, name)
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	dir := blobDir(stateDir, project)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".incoming-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), r); err != nil {
		tmp.Close()
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != hash {
		tmp.Close()
		return fmt.Errorf("contents hash to sha256:%s, not the sha256:%s it was sent as", shortID(got), shortID(hash))
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return errors.Join(syncDirErr(filepath.Dir(path)), syncDirErr(dir))
}

// hashFile returns the hex sha256 of the file at path.
func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil {
		return "", err
	} else if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// checkWritable reports whether a file can be created in dir, which is
// what an atomic replace needs (not write access to the file itself).
func checkWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".j-cicd-probe-*")
	if err != nil {
		return err
	}
	f.Close()
	return os.Remove(f.Name())
}
