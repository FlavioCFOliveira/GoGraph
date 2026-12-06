package snapshot

// stream_fuzz_test.go — damaged bytes reach the lpg appliers of the streamed
// restore before the whole-file checksum is known (rmp #3134), so the decode
// and apply path must never panic on them (rmp #3143 F2).
//
// Layer: short (the seed corpus runs on every `go test`; `go test -fuzz` runs
// the fuzzer).

import (
	"bytes"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/snaprestore"
)

// streamedFromBytes returns a LoadedSnapshot whose named component is the
// given bytes, written under dir, with the manifest size and CRC32C given.
func streamedFromBytes(tb testing.TB, base *LoadedSnapshot, dir, file string, data []byte, crc uint32) LoadedSnapshot {
	tb.Helper()
	path := filepath.Join(dir, file)
	if err := os.WriteFile(path, data, 0o600); err != nil { //nolint:gosec // G703: path under the test's temp dir
		tb.Fatal(err)
	}
	ls := LoadedSnapshot{Mapper: base.Mapper, CSR: base.CSR, Labels: base.Labels}
	c := &streamedComponent{fsys: osBackend{}, path: path, name: file, size: int64(len(data)), crc: crc}
	if file == PropertiesFile {
		ls.streamed.properties = c
	} else {
		ls.streamed.edgeHandles = c
	}
	return ls
}

// restoreIntoFresh rebuilds the fixture's graph and runs the streamed restore
// of ls into it, through the real appliers.
func restoreIntoFresh(tb testing.TB, ls *LoadedSnapshot) error {
	tb.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	if err := ApplyMapperToGraph(g, ls.Mapper); err != nil {
		tb.Fatal(err)
	}
	if err := ApplyCSRToGraph(g, &ls.CSR); err != nil {
		tb.Fatal(err)
	}
	if err := ApplyLabelsToGraph(g, ls.Labels); err != nil {
		tb.Fatal(err)
	}
	if _, err := snaprestore.RestoreProperties(g, ls, snaprestore.PropertyRestoreOptions{HandlelessEdges: ls.Manifest.Version >= ManifestVersionSlotProps, MintedAbove: maxCSRHandle(&ls.CSR)}); err != nil {
		return err
	}
	_, err := snaprestore.RestoreEdgeHandles(g, ls, snaprestore.EdgeHandleRestoreOptions{})
	return err
}

// FuzzRestoreStreamed feeds arbitrary bytes, as properties.bin or as
// edgehandles.bin, to the streamed restore with a real graph behind it. Twice
// per input: once behind a checksum that matches the bytes, so damage reaches
// the decoders and the lpg appliers, and once behind one that does not. It
// asserts that neither panics, that the matching run returns nil, ErrCorrupted
// or a token refusal of the graph (lpg.ErrTokenTooLong), and that the
// mismatching run always returns ErrCorrupted.
//
// The seed corpus is the fixture's own two files, intact and truncated.
func FuzzRestoreStreamed(f *testing.F) {
	_, dir := streamFixture(f, 20)
	base, err := LoadSnapshotFull(dir)
	if err != nil {
		f.Fatal(err)
	}
	props, err := os.ReadFile(filepath.Join(dir, PropertiesFile)) //nolint:gosec // G304: path under the fixture's temp dir
	if err != nil {
		f.Fatal(err)
	}
	eh, err := os.ReadFile(filepath.Join(dir, EdgeHandlesFile)) //nolint:gosec // G304: path under the fixture's temp dir
	if err != nil {
		f.Fatal(err)
	}
	f.Add(false, props)
	f.Add(true, eh)
	f.Add(false, props[:len(props)/2])
	f.Add(true, eh[:len(eh)/2])
	f.Add(false, props[:16])
	f.Add(true, eh[:24])

	f.Fuzz(func(t *testing.T, edgeHandles bool, data []byte) {
		file := PropertiesFile
		if edgeHandles {
			file = EdgeHandlesFile
		}
		crc := crc32.Checksum(data, castagnoli)
		work := t.TempDir()

		ls := streamedFromBytes(t, &base, work, file, data, crc)
		if err := restoreIntoFresh(t, &ls); err != nil &&
			!errors.Is(err, ErrCorrupted) && !errors.Is(err, lpg.ErrTokenTooLong) {
			t.Fatalf("checksum-valid %s: error %v, want nil, ErrCorrupted or lpg.ErrTokenTooLong", file, err)
		}

		ls = streamedFromBytes(t, &base, work, file, data, crc+1)
		if err := restoreIntoFresh(t, &ls); !errors.Is(err, ErrCorrupted) {
			t.Fatalf("checksum-mismatching %s: error %v, want ErrCorrupted", file, err)
		}
	})
}

// TestRestoreStreamed_DecodeErrorBehindValidChecksum pins the case a checksum
// cannot catch: bytes that hash to the manifest's CRC32C but do not decode. A
// properties.bin whose first node record names a key index past the key table,
// and an edgehandles.bin whose first record names a label index past the label
// table, both with a matching checksum, must fail with ErrCorrupted wrapping the
// component's typed sentinel, not panic and not succeed.
func TestRestoreStreamed_DecodeErrorBehindValidChecksum(t *testing.T) {
	t.Parallel()
	_, dir := streamFixture(t, 20)
	base, err := LoadSnapshotFull(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{PropertiesFile, EdgeHandlesFile} {
		t.Run(file, func(t *testing.T) {
			t.Parallel()
			data, err := os.ReadFile(filepath.Join(dir, file)) //nolint:gosec // G304: path under t.TempDir
			if err != nil {
				t.Fatal(err)
			}
			if file == EdgeHandlesFile {
				// The index lies inside a zstd payload: patch the row payload of
				// the same records (laid out as version 1 for the offset walk)
				// and recompress it as version 2.
				rb, err := ReadEdgeHandles(bytes.NewReader(data))
				if err != nil {
					t.Fatal(err)
				}
				v1 := ehRowFileV1(t, rb)
				off := firstRecordIndexOffset(t, file, v1)
				v1[off], v1[off+1], v1[off+2], v1[off+3] = 0xff, 0xff, 0xff, 0x7f
				data = ehZstdFile(edgeHandlesFormatVersionZstd, uint64(len(v1)-8), zstdStream(t, v1[8:]))
			} else {
				off := firstRecordIndexOffset(t, file, data)
				data[off], data[off+1], data[off+2], data[off+3] = 0xff, 0xff, 0xff, 0x7f
			}
			ls := streamedFromBytes(t, &base, t.TempDir(), file, data, crc32.Checksum(data, castagnoli))
			err = restoreIntoFresh(t, &ls)
			if !errors.Is(err, ErrCorrupted) || !errors.Is(err, componentSentinel(file)) {
				t.Fatalf("error = %v, want ErrCorrupted wrapping %v", err, componentSentinel(file))
			}
		})
	}
}

// firstRecordIndexOffset returns the offset of the first record's table index
// in a valid component: the key index of the first node record of
// properties.bin, or the first label index — else the first property key index
// — of the first record of edgehandles.bin, given in its uncompressed version-1
// form.
func firstRecordIndexOffset(t *testing.T, file string, data []byte) int {
	t.Helper()
	skipTable := func(off int) int {
		n := int(leUint64(data[off:]))
		off += 8
		for range n {
			off += 4 + int(leUint32(data[off:]))
		}
		return off
	}
	if file == PropertiesFile {
		off := skipTable(8) // magic + version, key table
		return off + 8 + 8  // node count, NodeID
	}
	off := skipTable(8)  // magic + version, label table
	off = skipTable(off) // key table
	off += 8             // record count
	off += 8 + 8 + 8     // src, dst, handle
	if leUint32(data[off:]) != 0 {
		return off + 4 // label count
	}
	// A record without a label: since rmp #3137 a relationship's properties are
	// its slot's cells, so a Go-API relationship written per pair has a record
	// of properties only. Its first property's key index is the table index.
	off += 4 // label count (0)
	if leUint32(data[off:]) == 0 {
		t.Fatal("fixture's first edge-handle record carries neither a label nor a property")
	}
	return off + 4 // property count
}

func leUint32(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}

func leUint64(b []byte) uint64 {
	return uint64(leUint32(b)) | uint64(leUint32(b[4:]))<<32
}
