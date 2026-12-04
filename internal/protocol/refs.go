package protocol

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

var (
	digestRe = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	hexRe    = regexp.MustCompile(`^[a-f0-9]{64}$`)
	tagRe    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	// nameRe names an artifact (and a file of a files project): narrow,
	// since it becomes a file name in the agent's store.
	nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	// idRe is a request id: the build host's run id, used in a file name
	// on the agent.
	idRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// ValidTag reports whether s can be an image tag (and so a revision).
func ValidTag(s string) bool { return tagRe.MatchString(s) }

// ValidName reports whether s can name an artifact or file.
func ValidName(s string) bool { return nameRe.MatchString(s) }

// ValidRequestID reports whether s can be a request id.
func ValidRequestID(s string) bool { return idRe.MatchString(s) }

// ValidSHA256 reports whether s is a hex sha256 (64 lowercase hex digits).
func ValidSHA256(s string) bool { return hexRe.MatchString(s) }

// ImageRef names an image release: repository plus either a tag
// (repo:tag, what the build host sends) or a digest (repo@sha256:...,
// what the agent pins it to and records).
type ImageRef struct {
	Repository string
	Tag        string
	// Digest is sha256:<hex>, "" for a tag ref.
	Digest string
}

// ParseImageRef parses repo:tag or repo@sha256:<hex>. A colon followed by
// a slash is a registry port, not a tag. latest is refused: it says
// nothing about which build was meant and is the tag most likely to have
// moved between the push and the pull.
func ParseImageRef(s string) (ImageRef, error) {
	if repo, digest, ok := strings.Cut(s, "@"); ok {
		if repo == "" || strings.ContainsAny(repo, " \t\n") || !digestRe.MatchString(digest) {
			return ImageRef{}, fmt.Errorf("%q is neither repository:tag nor repository@sha256:<digest>", s)
		}
		return ImageRef{Repository: repo, Digest: digest}, nil
	}
	i := strings.LastIndex(s, ":")
	if i <= 0 || strings.Contains(s[i+1:], "/") || strings.ContainsAny(s, " \t\n") {
		return ImageRef{}, fmt.Errorf("%q is neither repository:tag nor repository@sha256:<digest>", s)
	}
	repo, tag := s[:i], s[i+1:]
	if !tagRe.MatchString(tag) {
		return ImageRef{}, fmt.Errorf("%q has an invalid tag", s)
	}
	if tag == "latest" {
		return ImageRef{}, fmt.Errorf("%q: deploy a per-commit tag or a digest, not latest", s)
	}
	return ImageRef{Repository: repo, Tag: tag}, nil
}

// String is the ref as it goes on the wire: repo@digest if pinned, else
// repo:tag.
func (r ImageRef) String() string {
	if r.Digest != "" {
		return r.Repository + "@" + r.Digest
	}
	return r.Repository + ":" + r.Tag
}

// FileRef names a release of one file of a files project by content:
// name@sha256:<hex>.
type FileRef struct {
	Name string
	// SHA256 is the hex sha256 of the contents, without a prefix.
	SHA256 string
}

// ParseFileRef parses name@sha256:<hex>.
func ParseFileRef(s string) (FileRef, error) {
	name, digest, ok := strings.Cut(s, "@sha256:")
	if !ok || !nameRe.MatchString(name) || !hexRe.MatchString(digest) {
		return FileRef{}, fmt.Errorf("%q is not name@sha256:<hex>", s)
	}
	return FileRef{Name: name, SHA256: digest}, nil
}

func (r FileRef) String() string { return r.Name + "@sha256:" + r.SHA256 }

// Release is one release of a component (a compose service, a file, the
// compose file): the ref that identifies it by content, and the tag it
// was deployed as (normally the commit it was built from), for humans.
type Release struct {
	// Ref is repo@sha256:<hex> for an image, name@sha256:<hex> for a file,
	// sha256:<hex> for a compose file.
	Ref string `json:"ref"`
	Tag string `json:"tag,omitempty"`
	// Since is when it became current, and Origin how ("deployed", or
	// "adopted" from disk), where the agent records them.
	Since  time.Time `json:"since,omitzero"`
	Origin string    `json:"origin,omitempty"`
}

// Label names r for humans: its tag plus the short digest it resolved
// to, or just the digest.
func (r Release) Label() string {
	d := ShortDigest(r.Ref)
	if r.Tag == "" {
		return d
	}
	if d == "" {
		return r.Tag
	}
	return r.Tag + " (" + d + ")"
}

// ShortLabel is Label without the digest: the tag, else the short digest.
func (r Release) ShortLabel() string {
	if r.Tag != "" {
		return r.Tag
	}
	return ShortDigest(r.Ref)
}

// ShortDigest abbreviates any ref that ends in sha256:<hex> to
// sha256:<12 hex>. Anything else is returned as it is.
func ShortDigest(ref string) string {
	i := strings.LastIndex(ref, "sha256:")
	if i < 0 {
		return ref
	}
	d := ref[i:]
	if len(d) > len("sha256:")+12 {
		d = d[:len("sha256:")+12]
	}
	return d
}
