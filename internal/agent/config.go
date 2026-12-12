// Package agent is the VPS half of j-cicd: given digests the build host
// just pushed, it rolls them out through docker compose, waits for the
// services' own healthchecks, and rolls back to the last healthy release
// if they don't pass. It is driven by `j-cicd-agent request`, which the
// build host runs over ssh as the last stage of `j-cicd deploy`.
package agent

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"gopkg.in/yaml.v3"

	"j-cicd/internal/config"
)

// DefaultConfigFile is where the agent looks for its config when neither
// --config nor $J_CICD_AGENT_CONFIG says otherwise.
const DefaultConfigFile = "/etc/j-cicd-agent.yaml"

// Defaults for the optional config fields.
const (
	DefaultStateDir      = "/var/lib/j-cicd-agent"
	DefaultHealthTimeout = 90 * time.Second
	DefaultTimeout       = 15 * time.Minute
)

// Config is the agent's own config. It lives on the VPS, next to the
// compose files it drives, and is the single place that maps a pushed
// repository to the compose service that runs it.
type Config struct {
	// StateDir holds one lock and one state file per project.
	StateDir string    `yaml:"state_dir,omitempty"`
	Projects []Project `yaml:"projects"`
}

// Project is one thing the agent may deploy: either a compose stack
// (compose_file + services:, deployed from images) or a set of installed
// files (files:, deployed from artifacts the build host sends), with an
// optional systemd unit that runs them.
type Project struct {
	// Name is what the build host's deploy.project refers to.
	Name        string `yaml:"name"`
	ComposeFile string `yaml:"compose_file,omitempty"`
	// EnvFile is passed to compose as --env-file. Variables the agent
	// sets for a deploy override values in it.
	EnvFile string `yaml:"env_file,omitempty"`
	// HealthTimeout bounds the wait for deployed services to report
	// healthy. Size it from the compose healthchecks: roughly
	// start_period + interval × retries, plus slack.
	HealthTimeout *config.Duration `yaml:"health_timeout,omitempty"`
	// Timeout bounds a whole deploy (pull, up, health wait). A rollback
	// gets a fresh budget of the same size.
	Timeout *config.Duration `yaml:"timeout,omitempty"`
	// PreDeploy is a shell command run (sh -c, from the compose file's
	// directory; for a files project, from the agent's working directory)
	// once the new images are pulled (files received) and before any
	// container (file) is touched — e.g. a database backup. If it fails the deploy stops
	// with nothing changed. It runs for manual rollbacks too, but not for
	// the automatic rollback after a failed deploy (it already ran).
	// J_CICD_PROJECT, J_CICD_SERVICES (space-separated) and J_CICD_RELEASE
	// (e.g. "backend=7fc0b4b12345") describe what is about to change.
	PreDeploy string `yaml:"pre_deploy,omitempty"`
	// PreSwap runs a command in one service's new image after pre_deploy
	// and before any container changes (e.g. database migrations).
	// Services and PreSwap may instead come with each release (Spec); the
	// config's then apply only to releases sent without one.
	PreSwap  *PreSwap  `yaml:"pre_swap,omitempty"`
	Services []Service `yaml:"services,omitempty"`

	// Files are what a files project installs, each atomically replaced
	// by the artifact of the same name.
	Files []File `yaml:"files,omitempty"`
	// Systemd is the unit that runs the files, restarted after they are
	// replaced and watched until it has stayed up. Optional: a CLI has
	// none.
	Systemd *Unit `yaml:"systemd,omitempty"`
	// Check is a command (exec form, no shell) run once the files are in
	// place and the unit has settled; a non-zero exit fails the deploy and
	// rolls it back. J_CICD_PROJECT and J_CICD_REVISION are in its
	// environment.
	Check []string `yaml:"check,omitempty"`

	// inUse, when set, is a compose file from a release (sent by the build
	// host) to run instead of ComposeFile. ComposeFile's directory stays
	// the project directory either way, so the compose project name and
	// relative paths don't change. See Agent.withCompose.
	inUse string
}

// Service ties a pushed repository to the compose service that runs it.
type Service struct {
	// Name is the compose service name.
	Name string `yaml:"name"`
	// ImageVar is the variable the compose file interpolates into the
	// service's image: (e.g. image: ${BACKEND_IMAGE:-...}). The agent
	// sets it to repo@sha256:... — this is the one piece of coupling
	// that can't be inferred.
	ImageVar   string `yaml:"image_var"`
	Repository string `yaml:"repository"`
}

var envVarName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// LoadConfig reads and validates the agent config at path.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	// Same rule as .cicd.yaml: this decides what runs in production, so
	// a typo must not quietly become a default.
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s: config is empty", path)
		}
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &cfg, nil
}

func (c *Config) validate() error {
	if c.StateDir == "" {
		c.StateDir = DefaultStateDir
	}
	if len(c.Projects) == 0 {
		return errors.New("projects: must list at least one project")
	}
	names := map[string]bool{}
	for i := range c.Projects {
		p := &c.Projects[i]
		if !config.ValidProjectName(p.Name) {
			return fmt.Errorf("projects[%d].name %q must contain only letters, digits, '.', '_' and '-'", i, p.Name)
		}
		if names[p.Name] {
			return fmt.Errorf("project %q is listed twice", p.Name)
		}
		names[p.Name] = true
		if err := p.validate(); err != nil {
			return fmt.Errorf("project %q: %w", p.Name, err)
		}
	}
	return nil
}

// File is one file a files project installs.
type File struct {
	// Name matches the artifact name in the build host's .cicd.yaml.
	Name string `yaml:"name"`
	// Path is the absolute path the file is installed at. Its directory
	// must be writable by the agent: the new file is written beside it
	// and renamed over it, so nothing ever sees a half-written file.
	Path string `yaml:"path"`
	// Mode is the file's permissions, in octal. Default "0755".
	Mode string `yaml:"mode,omitempty"`

	mode os.FileMode
}

// IsFiles reports whether the project installs files rather than
// running compose services.
func (p *Project) IsFiles() bool { return len(p.Files) > 0 }

func (p *Project) validate() error {
	if p.IsFiles() {
		return p.validateFiles()
	}
	if p.Systemd != nil || len(p.Check) > 0 {
		return errors.New("systemd: and check: go with files:; a compose project is checked by its healthchecks")
	}
	if p.ComposeFile == "" {
		return errors.New("compose_file is required (or files: for a project that installs files)")
	}
	return p.validateServices()
}

// validateServices checks services: and pre_swap, from the host config or
// a release's spec. A compose project with none in its config takes them
// from every release (deploy.agent_spec).
func (p *Project) validateServices() error {
	// Each of these must be unambiguous: a repository that mapped to two
	// services, or two services sharing a variable, would deploy the
	// wrong thing without any error.
	names, vars, repos := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i, s := range p.Services {
		switch {
		case s.Name == "":
			return fmt.Errorf("services[%d].name is required", i)
		case !envVarName.MatchString(s.ImageVar):
			return fmt.Errorf("services[%d].image_var %q is not a valid variable name", i, s.ImageVar)
		case s.Repository == "":
			return fmt.Errorf("services[%d].repository is required", i)
		case releaseFileComponent(s.Name):
			return fmt.Errorf("service name %q is reserved for the agent's own use", s.Name)
		case names[s.Name]:
			return fmt.Errorf("service %q is listed twice", s.Name)
		case vars[s.ImageVar]:
			return fmt.Errorf("image_var %s is used by two services", s.ImageVar)
		case repos[s.Repository]:
			return fmt.Errorf("repository %s is mapped to two services", s.Repository)
		}
		names[s.Name], vars[s.ImageVar], repos[s.Repository] = true, true, true
	}
	if p.PreSwap != nil {
		return p.PreSwap.validate(p)
	}
	return nil
}

// Project returns the named project, or an error naming the ones that do
// exist.
func (c *Config) Project(name string) (*Project, error) {
	var known []string
	for i := range c.Projects {
		if c.Projects[i].Name == name {
			return &c.Projects[i], nil
		}
		known = append(known, c.Projects[i].Name)
	}
	return nil, fmt.Errorf("no project %q in the agent config (have %v)", name, known)
}

func (p *Project) healthTimeout() time.Duration {
	if p.HealthTimeout != nil {
		return p.HealthTimeout.Duration
	}
	return DefaultHealthTimeout
}

func (p *Project) timeout() time.Duration {
	if p.Timeout != nil {
		return p.Timeout.Duration
	}
	return DefaultTimeout
}

func (p *Project) validateFiles() error {
	switch {
	case p.ComposeFile != "" || len(p.Services) > 0 || p.EnvFile != "":
		return errors.New("has files: and compose settings; a project installs files or runs compose services, not both")
	case p.PreSwap != nil:
		return errors.New("pre_swap runs in a compose service's image; a files project has none (use check:, or pre_deploy)")
	case p.Check != nil && (len(p.Check) == 0 || p.Check[0] == ""):
		return errors.New("check: needs a command")
	}
	names, paths := map[string]bool{}, map[string]bool{}
	for i := range p.Files {
		f := &p.Files[i]
		switch {
		case !config.ValidArtifactName(f.Name):
			return fmt.Errorf("files[%d].name %q must be letters, digits, '.', '_' and '-'", i, f.Name)
		case !filepath.IsAbs(f.Path) || filepath.Clean(f.Path) != f.Path:
			return fmt.Errorf("files[%d].path %q must be a clean absolute path", i, f.Path)
		case names[f.Name]:
			return fmt.Errorf("file %q is listed twice", f.Name)
		case paths[f.Path]:
			return fmt.Errorf("path %s is used by two files", f.Path)
		}
		names[f.Name], paths[f.Path] = true, true
		f.mode = 0o755
		if f.Mode != "" {
			m, err := strconv.ParseUint(f.Mode, 8, 32)
			if err != nil || m > 0o7777 {
				return fmt.Errorf("files[%d].mode %q must be octal permissions like \"0755\"", i, f.Mode)
			}
			f.mode = os.FileMode(m) & os.ModePerm
			if m&0o7000 != 0 {
				return fmt.Errorf("files[%d].mode %q: setuid, setgid and sticky bits aren't supported", i, f.Mode)
			}
		}
	}
	if p.Systemd != nil {
		return p.Systemd.validate()
	}
	return nil
}

func (p *Project) fileNamed(name string) *File {
	for i := range p.Files {
		if p.Files[i].Name == name {
			return &p.Files[i]
		}
	}
	return nil
}

func (p *Project) serviceFor(repository string) *Service {
	for i := range p.Services {
		if p.Services[i].Repository == repository {
			return &p.Services[i]
		}
	}
	return nil
}
