package pipeline

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"j-cicd/internal/config"
)

// ArtifactResult is an artifact Run found after the steps.
type ArtifactResult struct {
	Name string
	// Path is relative to the project dir.
	Path string
	// SHA256 is the hex sha256 of the file: what identifies this release
	// of it to the agent, as a digest identifies an image.
	SHA256 string
	Size   int64
	// path is the file on disk, for sending it.
	path string
}

// collectArtifacts checks that the steps produced every artifact and
// hashes each one. A missing artifact fails the run here, by name, rather
// than as a confusing error halfway through a deploy.
func (p *Pipeline) collectArtifacts(cfg *config.Config) error {
	for _, a := range cfg.Artifacts {
		path := filepath.Join(p.projectDir, a.Path)
		sum, size, err := hashFile(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("artifact %s: the steps didn't produce %s", a.Name, a.Path)
			}
			return fmt.Errorf("artifact %s: %w", a.Name, err)
		}
		p.opts.Logger.Printf("[artifact] %s: %s (%d bytes, sha256:%s)", a.Name, a.Path, size, sum[:12])
		p.res.Artifacts = append(p.res.Artifacts, ArtifactResult{Name: a.Name, Path: a.Path, SHA256: sum, Size: size, path: path})
	}
	return nil
}

// hashFile returns the hex sha256 and size of a regular file.
func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, fmt.Errorf("%s is not a regular file", path)
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// deployedArtifacts returns the artifacts the deploy sends, in order.
func (p *Pipeline) deployedArtifacts(cfg *config.Config) []ArtifactResult {
	var out []ArtifactResult
	for _, want := range cfg.DeployArtifacts() {
		for _, a := range p.res.Artifacts {
			if a.Name == want.Name {
				out = append(out, a)
			}
		}
	}
	return out
}
