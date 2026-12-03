package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"j-cicd/internal/protocol"
)

// This file is the boundary between the wire protocol and the deploy
// code: it turns a protocol request (a manifest and its bundle) into
// what Deploy, DeployFiles and Rollback's internals take. Refs are parsed
// by internal/protocol here, not by the regexes in agent.go and files.go.

// Do carries out a request read from a bundle: a deploy, whose payload
// (compose file, artifacts) is received from b under the project's lock,
// or a rollback.
func (a *Agent) Do(ctx context.Context, b *protocol.BundleReader) error {
	req := b.Request()
	proj, err := a.cfg.Project(req.Project)
	if err != nil {
		return err
	}
	kind := protocol.KindImages
	if proj.IsFiles() {
		kind = protocol.KindFiles
	}
	if req.Kind != "" && req.Kind != kind {
		return fmt.Errorf("project %q deploys %s, but the request sends %s (check .cicd.yaml's images:/artifacts: against the agent config)", proj.Name, kind, req.Kind)
	}
	a.log.Printf("request %s: %s %s (from j-cicd %s)", req.RequestID, req.Operation, proj.Name, orUnknown(req.ClientVersion))
	switch req.Operation {
	case protocol.OpRollback:
		return a.Rollback(ctx, proj.Name)
	case protocol.OpDeploy:
	default:
		return fmt.Errorf("unknown operation %q", req.Operation)
	}
	if kind == protocol.KindFiles {
		rels, err := proj.fileReleases(req)
		if err != nil {
			return err
		}
		return a.locked(ctx, proj, func(st *State) error {
			// Under the lock: pruning after another deploy can't then
			// delete what this one just received.
			if err := a.receiveBundle(proj, rels, req, b); err != nil {
				a.recordFilesUntouched(proj, st, rels, resultReceiveFailed)
				return fmt.Errorf("receiving artifacts: %w (nothing was changed)", err)
			}
			return a.deployFiles(ctx, proj, st, rels)
		})
	}
	releases, err := proj.imageReleases(req)
	if err != nil {
		return err
	}
	compose, err := readCompose(req, b)
	if err != nil {
		return fmt.Errorf("receiving the compose file: %w (nothing was changed)", err)
	}
	return a.locked(ctx, proj, func(st *State) error {
		target := st.composeCurrent()
		if compose != nil {
			if target, err = storeCompose(a.cfg.StateDir, proj.Name, compose); err != nil {
				return fmt.Errorf("storing the compose file: %w", err)
			}
		}
		return a.deploy(ctx, proj, st, releases, target)
	})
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
