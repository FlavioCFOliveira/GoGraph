package shapegen

import (
	"archive/tar"
	"bytes"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// graphalytics_extract_test.go is the SHORT-layer, network-free proof
// that [extractGraphalyticsArchive] round-trips a zstd-compressed
// tarball: every regular file written into the archive comes back
// byte-identical at extractRoot/{base}, with any leading directory
// flattened. The soak test covers the real SURF archives; this test
// guards the zstd decoding path itself, so a dependency upgrade of
// github.com/klauspost/compress that changes decoder behaviour fails
// here without a multi-GB download.

// TestExtractGraphalyticsArchive_RoundTrip writes a synthetic .tar.zst
// holding a directory entry, a nested file larger than one zstd block
// (128 KiB) so the frame carries several blocks, and a root-level file,
// then requires the extraction to reproduce both files exactly.
func TestExtractGraphalyticsArchive_RoundTrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2)) // #nosec G404 -- deterministic test payload, not a secret.
	big := make([]byte, 300<<10)
	for i := range big {
		// A small alphabet keeps the payload compressible, so the
		// encoder emits compressed (FSE/Huffman) blocks, not raw ones.
		big[i] = "abcdefgh\n"[rng.IntN(9)]
	}
	files := []struct {
		name string
		body []byte
	}{
		{name: "ds/ds.v", body: big},
		{name: "ds.properties", body: []byte("graph.ds.vertex-file = ds.v\n")},
	}

	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	if err := tw.WriteHeader(&tar.Header{Name: "ds/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatalf("tar dir header: %v", err)
	}
	for _, f := range files {
		hdr := &tar.Header{Name: f.name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(f.body))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header %q: %v", f.name, err)
		}
		if _, err := tw.Write(f.body); err != nil {
			t.Fatalf("tar body %q: %v", f.name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}

	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	compressed := enc.EncodeAll(tarBuf.Bytes(), nil)
	if err := enc.Close(); err != nil {
		t.Fatalf("zstd encoder close: %v", err)
	}

	dir := t.TempDir()
	archive := filepath.Join(dir, "ds.tar.zst")
	if err := os.WriteFile(archive, compressed, 0o600); err != nil {
		t.Fatalf("write archive: %v", err)
	}
	root := filepath.Join(dir, "extract")
	if err := ensureGraphalyticsExtracted(archive, root); err != nil {
		t.Fatalf("ensureGraphalyticsExtracted: %v", err)
	}

	for _, f := range files {
		got, err := os.ReadFile(filepath.Join(root, filepath.Base(f.name))) // #nosec G304 -- t.TempDir() controlled path.
		if err != nil {
			t.Fatalf("read extracted %q: %v", f.name, err)
		}
		if !bytes.Equal(got, f.body) {
			t.Fatalf("extracted %q: %d bytes differ from the %d archived bytes", f.name, len(got), len(f.body))
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read extract root: %v", err)
	}
	if len(entries) != len(files) {
		t.Fatalf("extract root holds %d entries, want %d (directory entries must be skipped, files flattened)", len(entries), len(files))
	}
}
