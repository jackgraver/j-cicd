package protocol

import (
	"errors"
	"fmt"
	"path"
)

// Limits on what a request may carry. The manifest and the compose file
// are held in memory; artifacts are streamed to disk.
const (
	MaxManifest = 1 << 20
	MaxCompose  = 1 << 20
	MaxSpec     = 1 << 20
	MaxArtifact = 2 << 30
)

// ManifestName is the bundle's first entry: the Request, as JSON.
const ManifestName = "manifest.json"

// Request is what the build host asks of the agent. It travels as the
// manifest (manifest.json) at the head of a bundle on the agent's stdin,
// followed by the payload it declares: the compose file and the
// artifacts.
type Request struct {
	Protocol int `json:"protocol"`
	// RequestID is the build host's run id, so the run record and the
	// agent's record of the operation can be matched later.
	RequestID string    `json:"request_id"`
	Operation Operation `json:"operation"`
	// Project names the project in the agent's config.
	Project string `json:"project"`
	// Kind is what the project deploys. Required for a deploy; a rollback
	// may leave it out.
	Kind Kind `json:"kind,omitempty"`
	// Revision is the commit the release was built from.
	Revision string `json:"revision,omitempty"`
	// Images are the images to deploy (kind images), as repo:tag or
	// repo@sha256:...
	Images []Image `json:"images,omitempty"`
	// ComposeFile is the compose file that goes with the release (kind
	// images), if the build host sends one.
	ComposeFile *Payload `json:"compose_file,omitempty"`
	// AgentSpec is the release's agent spec (kind images): its services
	// and pre_swap, if the build host sends one. Only an agent whose Hello
	// lists the "agent_spec" feature accepts it; an older one refuses the
	// manifest's unknown field.
	AgentSpec *Payload `json:"agent_spec,omitempty"`
	// Files are the files to install (kind files).
	Files []File `json:"files,omitempty"`
	// ClientVersion is the j-cicd that sent the request, for the agent's
	// log.
	ClientVersion string `json:"client_version,omitempty"`
}

// Manifest is the name the ADR gives a Request on the wire.
type Manifest = Request

// Image is one image of a deploy.
type Image struct {
	Ref string `json:"ref"`
}

// Payload is a bundle entry a manifest declares: its path in the tar,
// and the sha256 and size its contents must have.
type Payload struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// File is one file of a files deploy. Its Payload says where in the
// bundle its contents are; a file the agent already has stored may be
// declared without being sent.
type File struct {
	Name string `json:"name"`
	Payload
}

// Ref is f as a FileRef.
func (f File) Ref() FileRef { return FileRef{Name: f.Name, SHA256: f.SHA256} }

// ImageRefs parses the request's image refs.
func (r *Request) ImageRefs() ([]ImageRef, error) {
	out := make([]ImageRef, len(r.Images))
	for i, img := range r.Images {
		ref, err := ParseImageRef(img.Ref)
		if err != nil {
			return nil, err
		}
		out[i] = ref
	}
	return out, nil
}

// FileRefs is the request's files as refs.
func (r *Request) FileRefs() []FileRef {
	out := make([]FileRef, len(r.Files))
	for i, f := range r.Files {
		out[i] = f.Ref()
	}
	return out
}

// Payloads is every entry the manifest declares, in bundle order: the
// compose file, the agent spec, then the files.
func (r *Request) Payloads() []Payload {
	var out []Payload
	if r.ComposeFile != nil {
		out = append(out, *r.ComposeFile)
	}
	if r.AgentSpec != nil {
		out = append(out, *r.AgentSpec)
	}
	for _, f := range r.Files {
		out = append(out, f.Payload)
	}
	return out
}

// RequestVersionError is a request in a protocol the agent doesn't speak.
type RequestVersionError struct{ Got int }

func (e *RequestVersionError) Error() string {
	return fmt.Sprintf("the request is protocol %d, this j-cicd-agent speaks %d: upgrade whichever of j-cicd and j-cicd-agent is older", e.Got, Version)
}

// Validate checks r against the schema rules: the protocol version
// first (a *RequestVersionError), then the shape of the operation.
func (r *Request) Validate() error {
	if r.Protocol != Version {
		return &RequestVersionError{Got: r.Protocol}
	}
	switch {
	case !ValidRequestID(r.RequestID):
		return fmt.Errorf("request_id %q is not a valid id", r.RequestID)
	case !ValidName(r.Project):
		return fmt.Errorf("project %q is not a valid project name", r.Project)
	case r.Revision != "" && !ValidTag(r.Revision):
		return fmt.Errorf("revision %q is not a valid revision", r.Revision)
	}
	switch r.Operation {
	case OpRollback:
		if len(r.Images) > 0 || len(r.Files) > 0 || r.ComposeFile != nil || r.AgentSpec != nil {
			return errors.New("a rollback carries no images, files, compose file or agent spec")
		}
		if r.Kind != "" && r.Kind != KindImages && r.Kind != KindFiles {
			return fmt.Errorf("unknown kind %q", r.Kind)
		}
		return nil
	case OpDeploy:
	default:
		return fmt.Errorf("unknown operation %q", r.Operation)
	}
	switch r.Kind {
	case KindImages:
		if len(r.Files) > 0 {
			return errors.New("an images deploy carries no files")
		}
		if len(r.Images) == 0 {
			return errors.New("no images to deploy")
		}
		if _, err := r.ImageRefs(); err != nil {
			return err
		}
	case KindFiles:
		if len(r.Images) > 0 || r.ComposeFile != nil || r.AgentSpec != nil {
			return errors.New("a files deploy carries no images, compose file or agent spec")
		}
		if len(r.Files) == 0 {
			return errors.New("no files to deploy")
		}
	default:
		return fmt.Errorf("unknown kind %q", r.Kind)
	}
	names := map[string]bool{}
	for _, f := range r.Files {
		if !ValidName(f.Name) {
			return fmt.Errorf("file name %q is not valid", f.Name)
		}
		if names[f.Name] {
			return fmt.Errorf("file %q is declared twice", f.Name)
		}
		names[f.Name] = true
		if f.Size > MaxArtifact {
			return fmt.Errorf("file %q is %d bytes; the most the agent accepts is %d", f.Name, f.Size, int64(MaxArtifact))
		}
	}
	if c := r.ComposeFile; c != nil && (c.Size <= 0 || c.Size > MaxCompose) {
		return fmt.Errorf("compose file must be 1 byte to %d KiB, got %d bytes", MaxCompose>>10, c.Size)
	}
	if c := r.AgentSpec; c != nil && (c.Size <= 0 || c.Size > MaxSpec) {
		return fmt.Errorf("agent spec must be 1 byte to %d KiB, got %d bytes", MaxSpec>>10, c.Size)
	}
	paths := map[string]bool{}
	for _, p := range r.Payloads() {
		if err := p.validate(); err != nil {
			return err
		}
		if paths[p.Path] {
			return fmt.Errorf("bundle path %q is declared twice", p.Path)
		}
		paths[p.Path] = true
	}
	return nil
}

func (p Payload) validate() error {
	switch {
	case p.Path == "" || p.Path == ManifestName || path.Clean(p.Path) != p.Path || path.IsAbs(p.Path) || p.Path == ".." || len(p.Path) > 2 && p.Path[:3] == "../":
		return fmt.Errorf("bundle path %q must be a clean relative path other than %s", p.Path, ManifestName)
	case !ValidSHA256(p.SHA256):
		return fmt.Errorf("bundle entry %q: sha256 %q is not 64 hex digits", p.Path, p.SHA256)
	case p.Size < 0:
		return fmt.Errorf("bundle entry %q: negative size", p.Path)
	}
	return nil
}
