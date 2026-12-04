package protocol

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
)

// A bundle is how a request travels: a tar stream whose first entry is
// manifest.json (the Request), followed by the entries the manifest
// declares, each by path with its sha256 and size. The manifest comes
// first so the agent can refuse a bad request before reading 50 MB of
// artifacts. An entry the agent already has stored may be declared
// without being sent.

// Opener opens a declared payload entry for sending. It returns a nil
// reader and nil error to leave the entry out of the bundle.
type Opener func(Payload) (io.ReadCloser, error)

// WriteBundle writes r's bundle to w: the manifest, then each payload r
// declares, as open supplies it. An entry whose contents are shorter or
// longer than declared is an error (the agent would refuse it anyway).
func WriteBundle(w io.Writer, r *Request, open Opener) error {
	manifest, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if len(manifest) > MaxManifest {
		return fmt.Errorf("the manifest is %d bytes; the most the agent accepts is %d", len(manifest), MaxManifest)
	}
	tw := tar.NewWriter(w)
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: ManifestName, Size: int64(len(manifest)), Mode: 0o644}); err != nil {
		return err
	}
	if _, err := tw.Write(manifest); err != nil {
		return err
	}
	for _, p := range r.Payloads() {
		if err := writeEntry(tw, p, open); err != nil {
			return fmt.Errorf("sending %s: %w", p.Path, err)
		}
	}
	return tw.Close()
}

func writeEntry(tw *tar.Writer, p Payload, open Opener) error {
	if open == nil {
		return nil
	}
	rc, err := open(p)
	if err != nil {
		return err
	}
	if rc == nil {
		return nil
	}
	defer rc.Close()
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: p.Path, Size: p.Size, Mode: 0o644}); err != nil {
		return err
	}
	n, err := io.Copy(tw, io.LimitReader(rc, p.Size+1))
	switch {
	case err != nil && !errors.Is(err, tar.ErrWriteTooLong):
		return err
	case n != p.Size || err != nil:
		return fmt.Errorf("it changed since it was hashed (declared %d bytes)", p.Size)
	}
	return nil
}

// BundleReader reads a bundle. The manifest has been read and checked by
// the time ReadBundle returns it; Next yields the payload entries.
type BundleReader struct {
	tr       *tar.Reader
	req      *Request
	declared map[string]Payload
	received map[string]bool
}

// ReadBundle reads the manifest at the head of a bundle and validates it.
// If the manifest could be decoded, the reader is returned even when it
// is invalid, so the caller can still answer with the request's id.
func ReadBundle(r io.Reader) (*BundleReader, error) {
	tr := tar.NewReader(r)
	h, err := tr.Next()
	if err != nil {
		return nil, fmt.Errorf("reading the request: %w", err)
	}
	if h.Name != ManifestName || h.Typeflag != tar.TypeReg {
		return nil, fmt.Errorf("the request's first entry is %q, not %s", h.Name, ManifestName)
	}
	if h.Size > MaxManifest {
		return nil, fmt.Errorf("the manifest is %d bytes; the most the agent accepts is %d", h.Size, MaxManifest)
	}
	data, err := io.ReadAll(io.LimitReader(tr, MaxManifest))
	if err != nil {
		return nil, fmt.Errorf("reading the manifest: %w", err)
	}
	req, err := DecodeRequest(data)
	if err != nil {
		return nil, err
	}
	b := &BundleReader{tr: tr, req: req, declared: map[string]Payload{}, received: map[string]bool{}}
	for _, p := range req.Payloads() {
		b.declared[p.Path] = p
	}
	return b, req.Validate()
}

// DecodeRequest decodes a manifest strictly: an unknown field is an
// error, as it is in .cicd.yaml, rather than silently dropped.
func DecodeRequest(data []byte) (*Request, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var req Request
	if err := dec.Decode(&req); err != nil {
		return nil, fmt.Errorf("decoding the manifest: %w", err)
	}
	return &req, nil
}

// Request is the bundle's manifest.
func (b *BundleReader) Request() *Request { return b.req }

// Next returns the next payload entry and a reader of its contents,
// or io.EOF at the end of the bundle. An undeclared, duplicate,
// non-regular or wrongly sized entry is refused. The reader returns an
// error instead of io.EOF if the contents don't hash to the declared
// sha256, so a consumer that reads to the end has verified them.
func (b *BundleReader) Next() (Payload, io.Reader, error) {
	h, err := b.tr.Next()
	if errors.Is(err, io.EOF) {
		return Payload{}, nil, io.EOF
	}
	if err != nil {
		return Payload{}, nil, fmt.Errorf("reading the bundle: %w", err)
	}
	p, ok := b.declared[h.Name]
	switch {
	case !ok:
		return Payload{}, nil, fmt.Errorf("%q was sent but the manifest doesn't declare it", h.Name)
	case b.received[h.Name]:
		return Payload{}, nil, fmt.Errorf("%q was sent twice", h.Name)
	case h.Typeflag != tar.TypeReg:
		return Payload{}, nil, fmt.Errorf("%q was sent as something other than a regular file", h.Name)
	case h.Size != p.Size:
		return Payload{}, nil, fmt.Errorf("%q is %d bytes, but the manifest declares %d", h.Name, h.Size, p.Size)
	}
	b.received[h.Name] = true
	return p, &verifyingReader{r: b.tr, p: p, h: sha256.New()}, nil
}

// Received reports whether the entry at path was in the bundle (as far
// as Next has read).
func (b *BundleReader) Received(path string) bool { return b.received[path] }

// ReadAll reads an entry of at most limit bytes into memory, verified.
func ReadAll(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("more than %d bytes", limit)
	}
	return data, nil
}

// HashMismatchError is a bundle entry whose contents don't hash to what
// the manifest declares.
type HashMismatchError struct {
	Path, Want, Got string
}

func (e *HashMismatchError) Error() string {
	return fmt.Sprintf("%s: contents hash to sha256:%s, not the declared sha256:%s", e.Path, short(e.Got), short(e.Want))
}

func short(hex string) string { return hex[:min(12, len(hex))] }

type verifyingReader struct {
	r    io.Reader
	p    Payload
	h    hash.Hash
	n    int64
	done bool
}

func (v *verifyingReader) Read(b []byte) (int, error) {
	if v.done {
		return 0, io.EOF
	}
	n, err := v.r.Read(b)
	v.h.Write(b[:n])
	v.n += int64(n)
	if errors.Is(err, io.EOF) {
		v.done = true
		if v.n != v.p.Size {
			return n, fmt.Errorf("%s: got %d bytes, the manifest declares %d", v.p.Path, v.n, v.p.Size)
		}
		if got := hex.EncodeToString(v.h.Sum(nil)); got != v.p.SHA256 {
			return n, &HashMismatchError{Path: v.p.Path, Want: v.p.SHA256, Got: got}
		}
	}
	return n, err
}
