package agent

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// Spec is the part of a compose project's config that belongs to the
// release rather than the host: which service runs which repository, and
// the pre_swap hook. The build host sends it with a deploy
// (deploy.agent_spec), and it is stored and rolled back as a component,
// like the compose file, so a rollback runs the old images with the
// settings that went with them. The host config keeps the rest (paths,
// env_file, pre_deploy, timeouts); its own services: and pre_swap, if any,
// apply to releases that came without a spec.
type Spec struct {
	Services []Service `yaml:"services"`
	PreSwap  *PreSwap  `yaml:"pre_swap,omitempty"`
}

// FeatureAgentSpec is the Hello feature of an agent that accepts a
// deploy's spec. An agent from before it refuses the request outright.
const FeatureAgentSpec = "agent_spec"

// Features are what this agent supports beyond its protocol, for Hello.
var Features = []string{FeatureAgentSpec}

// ParseSpec reads and validates a spec. Unknown keys are an error, as in
// the agent config: this decides what runs in production.
func ParseSpec(data []byte) (*Spec, error) {
	var s Spec
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("the agent spec is empty")
		}
		return nil, fmt.Errorf("parsing the agent spec: %w", err)
	}
	if len(s.Services) == 0 {
		return nil, errors.New("the agent spec's services: must list at least one service")
	}
	p := &Project{Services: s.Services, PreSwap: s.PreSwap}
	if err := p.validateServices(); err != nil {
		return nil, fmt.Errorf("the agent spec: %w", err)
	}
	return &s, nil
}

// withSpec is p running a release with spec s: s's services and pre_swap
// in place of the host config's.
func (p *Project) withSpec(s *Spec) *Project {
	q := *p
	q.Services, q.PreSwap = s.Services, s.PreSwap
	return &q
}

// committedProject is proj as its committed release runs it: with that
// release's spec, if it came with one (else, or if the spec can't be
// read, the config's own services:).
func (a *Agent) committedProject(proj *Project) *Project {
	st, err := LoadState(a.cfg.StateDir, proj.Name)
	if err != nil {
		return proj
	}
	c := st.Components[SpecComponent]
	if c == nil || c.Current == nil || c.Current.Ref == "" {
		return proj
	}
	data, err := specFiles.read(a.cfg.StateDir, proj.Name, *c.Current)
	if err != nil {
		return proj
	}
	s, err := ParseSpec(data)
	if err != nil {
		return proj
	}
	return proj.withSpec(s)
}

// releaseFile is a kind of file a release carries to the agent (a compose
// file, a spec), stored under its content hash in the state dir so that
// every release a rollback may return to still has its copy.
type releaseFile struct {
	component, suffix, ext string
}

var (
	composeFiles = releaseFile{ComposeComponent, ".compose", ".yml"}
	specFiles    = releaseFile{SpecComponent, ".spec", ".yaml"}
)

func (f releaseFile) dir(stateDir, project string) string {
	return filepath.Join(stateDir, project+f.suffix)
}

func (f releaseFile) path(stateDir, project, hash string) string {
	return filepath.Join(f.dir(stateDir, project), hash+f.ext)
}

// store saves data durably under its hash and returns the hash. Storing
// the same file twice is a no-op.
func (f releaseFile) store(stateDir, project string, data []byte) (string, error) {
	hash := sha256Hex(data)
	if err := os.MkdirAll(f.dir(stateDir, project), 0o700); err != nil {
		return "", err
	}
	path := f.path(stateDir, project, hash)
	if existing, err := os.ReadFile(path); err == nil && sha256Hex(existing) == hash {
		return hash, nil
	}
	return hash, writeFileAtomic(path, data, 0o600)
}

// read returns release r's stored file, checking it is intact (I6, S3).
func (f releaseFile) read(stateDir, project string, r Release) ([]byte, error) {
	hash := hexOf(r.Ref)
	data, err := os.ReadFile(f.path(stateDir, project, hash))
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", f.component, r.Label(), err)
	}
	if sha256Hex(data) != hash {
		return nil, fmt.Errorf("the stored %s %s is corrupt", f.component, r.Label())
	}
	return data, nil
}

// prune deletes stored files (and stale temp files) other than keep's.
func (f releaseFile) prune(stateDir, project string, keep []Release) error {
	dir := f.dir(stateDir, project)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	kept := map[string]bool{}
	for _, r := range keep {
		if r.Ref != "" {
			kept[hexOf(r.Ref)+f.ext] = true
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
