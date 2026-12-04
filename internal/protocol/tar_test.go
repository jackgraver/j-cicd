package protocol

import (
	"archive/tar"
	"io"
	"testing"
)

// writeTar writes name/contents pairs as a tar, for hand-made bundles.
func writeTar(t *testing.T, w io.Writer, pairs ...string) {
	t.Helper()
	tw := tar.NewWriter(w)
	for i := 0; i+1 < len(pairs); i += 2 {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: pairs[i], Size: int64(len(pairs[i+1])), Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(pairs[i+1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
}
