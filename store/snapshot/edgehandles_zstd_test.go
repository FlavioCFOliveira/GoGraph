package snapshot

// edgehandles_zstd_test.go — edgehandles.bin format version 2, the record
// payload in one zstd frame (rmp #3138): both loaders restore it to the graph
// the uncompressed version-1 file restores, version 1 stays readable, and a
// truncated, damaged or bomb-shaped frame yields a typed error with bounded
// memory, never a panic.
//
// Layer: short.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// ehFixture returns the edgehandles.bin a stream fixture of the given size
// wrote, the fixture's materialised load, and its directory.
func ehFixture(t *testing.T, nodes int) (data []byte, base LoadedSnapshot, dir string) {
	t.Helper()
	_, dir = streamFixture(t, nodes)
	base, err := LoadSnapshotFull(dir)
	if err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(filepath.Join(dir, EdgeHandlesFile)) //nolint:gosec // G304: path under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	return data, base, dir
}

// ehPayload decompresses a version-2 edgehandles.bin and returns its payload,
// checking the header's declared length against it.
func ehPayload(t *testing.T, file []byte) []byte {
	t.Helper()
	if len(file) < 16 || binary.LittleEndian.Uint32(file[4:8]) != edgeHandlesFormatVersion {
		t.Fatalf("not a version-%d edgehandles.bin", edgeHandlesFormatVersion)
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	payload, err := dec.DecodeAll(file[16:], nil)
	if err != nil {
		t.Fatal(err)
	}
	if declared := binary.LittleEndian.Uint64(file[8:16]); declared != uint64(len(payload)) {
		t.Fatalf("declared payload length %d, decoded %d", declared, len(payload))
	}
	return payload
}

// ehV1 returns payload as a version-1 file: the bytes the writer produced
// before rmp #3138.
func ehV1(payload []byte) []byte {
	out := binary.LittleEndian.AppendUint32(nil, edgeHandlesMagic)
	out = binary.LittleEndian.AppendUint32(out, edgeHandlesFormatVersionPlain)
	return append(out, payload...)
}

// ehV2 returns a version-2 file declaring declared bytes whose zstd stream
// holds frame (already compressed).
func ehV2(declared uint64, frame []byte) []byte {
	out := binary.LittleEndian.AppendUint32(nil, edgeHandlesMagic)
	out = binary.LittleEndian.AppendUint32(out, edgeHandlesFormatVersion)
	out = binary.LittleEndian.AppendUint64(out, declared)
	return append(out, frame...)
}

// zstdStream compresses data as a streamed frame with no content size, so the
// header's declared length is the only length a reader is told.
func zstdStream(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// restoreBytes runs the streamed restore of data as edgehandles.bin over the
// base fixture behind a matching checksum, and returns the re-serialised
// labels, properties and edge handles of the graph it rebuilds.
func restoreBytes(t *testing.T, base *LoadedSnapshot, data []byte) ([3][]byte, error) {
	t.Helper()
	ls := streamedFromBytes(t, base, t.TempDir(), EdgeHandlesFile, data, crc32.Checksum(data, castagnoli))
	ls.Properties, ls.Manifest = base.Properties, base.Manifest
	g, err := restoreFrom(t, &ls)
	if err != nil {
		return [3][]byte{}, err
	}
	return serialised(t, g), nil
}

// TestEdgeHandles_V2FormatAndPreChangeEquivalence pins the version-2 layout and
// its equivalence to the version-1 file it replaced: the header declares the
// decompressed payload length, the file is smaller than the payload, the
// payload is byte for byte the version-1 body, and both loaders rebuild from
// the version-2 file the graph the version-1 file (the pre-change bytes)
// rebuilds, byte-identical when re-serialised.
func TestEdgeHandles_V2FormatAndPreChangeEquivalence(t *testing.T) {
	t.Parallel()
	data, base, dir := ehFixture(t, 300)
	if got := binary.LittleEndian.Uint32(data[0:4]); got != edgeHandlesMagic {
		t.Fatalf("magic %#x", got)
	}
	payload := ehPayload(t, data)
	if len(data) >= len(payload) {
		t.Fatalf("version-2 file %d B is not smaller than its %d B payload", len(data), len(payload))
	}
	v1 := ehV1(payload)

	// Materialising reader: identical records from both versions.
	rb2, err := ReadEdgeHandles(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("ReadEdgeHandles(v2): %v", err)
	}
	rb1, err := ReadEdgeHandles(bytes.NewReader(v1))
	if err != nil {
		t.Fatalf("ReadEdgeHandles(v1): %v", err)
	}
	if len(rb2.Records) == 0 || len(rb1.Records) != len(rb2.Records) {
		t.Fatalf("records v1=%d v2=%d", len(rb1.Records), len(rb2.Records))
	}
	for i := range rb2.Records {
		a, b := rb1.Records[i], rb2.Records[i]
		if a.Src != b.Src || a.Dst != b.Dst || a.Handle != b.Handle || strings.Join(a.Labels, ",") != strings.Join(b.Labels, ",") || len(a.Properties) != len(b.Properties) {
			t.Fatalf("record %d differs: v1 %+v, v2 %+v", i, a, b)
		}
		for k, v := range a.Properties {
			ea, erra := encodePropertyValue(v)
			eb, errb := encodePropertyValue(b.Properties[k])
			if erra != nil || errb != nil || v.Kind() != b.Properties[k].Kind() || !bytes.Equal(ea, eb) {
				t.Fatalf("record %d property %s differs: v1 %v, v2 %v", i, k, v, b.Properties[k])
			}
		}
	}

	// Streamed loader: the graph from v2 equals the graph from v1.
	want, err := restoreBytes(t, &base, v1)
	if err != nil {
		t.Fatalf("streamed restore of v1: %v", err)
	}
	got, err := restoreBytes(t, &base, data)
	if err != nil {
		t.Fatalf("streamed restore of v2: %v", err)
	}
	// Materialising loader, through the manifest: the graph equals both.
	full, err := LoadSnapshotFull(dir)
	if err != nil {
		t.Fatal(err)
	}
	gFull, err := restoreFrom(t, &full)
	if err != nil {
		t.Fatalf("materialised restore: %v", err)
	}
	fromFull := serialised(t, gFull)
	for i, name := range []string{"labels", "properties", "edgehandles"} {
		if !bytes.Equal(got[i], want[i]) {
			t.Errorf("streamed %s from v2 differs from v1 (%d vs %d bytes)", name, len(got[i]), len(want[i]))
		}
		if !bytes.Equal(fromFull[i], want[i]) {
			t.Errorf("materialised %s from v2 differs from v1 (%d vs %d bytes)", name, len(fromFull[i]), len(want[i]))
		}
	}
}

// ehCorrupt asserts that data fails both readers with the typed sentinel: the
// materialising reader with ErrEdgeHandlesCorrupted, and the streamed restore,
// behind a matching checksum so the damage reaches the decoder, with
// ErrCorrupted wrapping ErrEdgeHandlesCorrupted.
func ehCorrupt(t *testing.T, base *LoadedSnapshot, data []byte, wantMsg string) {
	t.Helper()
	_, err := ReadEdgeHandles(bytes.NewReader(data))
	if !errors.Is(err, ErrEdgeHandlesCorrupted) {
		t.Fatalf("ReadEdgeHandles error = %v, want ErrEdgeHandlesCorrupted", err)
	}
	if wantMsg != "" && !strings.Contains(err.Error(), wantMsg) {
		t.Fatalf("ReadEdgeHandles error = %v, want it to mention %q", err, wantMsg)
	}
	_, err = restoreBytes(t, base, data)
	if !errors.Is(err, ErrCorrupted) || !errors.Is(err, ErrEdgeHandlesCorrupted) {
		t.Fatalf("streamed restore error = %v, want ErrCorrupted wrapping ErrEdgeHandlesCorrupted", err)
	}
}

// TestEdgeHandles_V2TruncatedOrDamaged cuts and damages a version-2 file at
// several places — the header, the declared length, the frame header, the
// middle of the frame, and its content checksum — and requires a typed error
// from both readers every time.
func TestEdgeHandles_V2TruncatedOrDamaged(t *testing.T) {
	t.Parallel()
	data, base, _ := ehFixture(t, 120)
	for _, cut := range []int{6, 12, 16, 20, len(data) / 2, len(data) - 4, len(data) - 1} {
		ehCorrupt(t, &base, data[:cut], "")
	}
	for _, off := range []int{17, len(data) / 2, len(data) - 2} {
		damaged := bytes.Clone(data)
		damaged[off] ^= 0xa5
		ehCorrupt(t, &base, damaged, "")
	}
	// Bytes after the frame are not a frame.
	ehCorrupt(t, &base, append(bytes.Clone(data), 0xde, 0xad, 0xbe, 0xef), "zstd stream end")
}

// TestEdgeHandles_V2DeclaredLengthEnforced pins the declared payload length: a
// length above the 1 TiB ceiling, a length longer than the payload, a length
// shorter than it, and a record count the declared length cannot hold are all
// refused with ErrEdgeHandlesCorrupted.
func TestEdgeHandles_V2DeclaredLengthEnforced(t *testing.T) {
	t.Parallel()
	data, base, _ := ehFixture(t, 60)
	payload := ehPayload(t, data)
	frame := zstdStream(t, payload)
	n := uint64(len(payload))

	ehCorrupt(t, &base, ehV2(edgeHandlesMaxPayload+1, frame), "implausible payload length")
	ehCorrupt(t, &base, ehV2(n+64, frame), "")
	ehCorrupt(t, &base, ehV2(n-1, frame), "")
	// A payload of empty tables declaring one record in 24 bytes.
	tiny := make([]byte, 24)
	binary.LittleEndian.PutUint64(tiny[16:], 1)
	ehCorrupt(t, &base, ehV2(24, zstdStream(t, tiny)), "exceeds what the")
	// The exact length is accepted.
	if _, err := ReadEdgeHandles(bytes.NewReader(ehV2(n, frame))); err != nil {
		t.Fatalf("exact declared length refused: %v", err)
	}
}

// TestEdgeHandles_V2DecompressionBombRejected compresses a valid payload
// followed by 64 MiB of zeros, declaring only the valid payload's length, and
// requires both readers to refuse it as exceeding its declared length while
// allocating far less than the decompressed size. A single-segment frame whose
// content size exceeds the 4 MiB decoder bound is refused the same way.
// Not parallel: it measures the allocation of the read.
func TestEdgeHandles_V2DecompressionBombRejected(t *testing.T) {
	data, base, _ := ehFixture(t, 60)
	payload := ehPayload(t, data)
	const zeros = 64 << 20
	bombPayload := append(bytes.Clone(payload), make([]byte, zeros)...)
	bomb := ehV2(uint64(len(payload)), zstdStream(t, bombPayload))
	if len(bomb) > zeros/100 {
		t.Fatalf("bomb file is %d B; the fixture must be highly compressible", len(bomb))
	}

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err := ReadEdgeHandles(bytes.NewReader(bomb))
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrEdgeHandlesCorrupted) || !strings.Contains(err.Error(), "exceeds its declared length") {
		t.Fatalf("ReadEdgeHandles(bomb) error = %v, want ErrEdgeHandlesCorrupted for a payload exceeding its declared length", err)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > zeros/4 {
		t.Fatalf("reading the bomb allocated %d B, want well under its %d B of decompressed zeros", alloc, zeros)
	}
	ehCorrupt(t, &base, bomb, "")

	// EncodeAll writes a single-segment frame whose window is its content
	// size: 8 MiB here, twice the decoder's bound.
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithSingleSegment(true))
	if err != nil {
		t.Fatal(err)
	}
	big := append(bytes.Clone(payload), make([]byte, 8<<20)...)
	single := ehV2(uint64(len(big)), enc.EncodeAll(big, nil))
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	ehCorrupt(t, &base, single, "")
}

// TestEdgeHandles_V1StillReadable pins the decision of rmp #3138 to keep
// reading version 1: a version-1 file restores through both readers, and its
// trailing bytes are left to the manifest checksum as before.
func TestEdgeHandles_V1StillReadable(t *testing.T) {
	t.Parallel()
	data, base, _ := ehFixture(t, 60)
	v1 := ehV1(ehPayload(t, data))
	if _, err := ReadEdgeHandles(bytes.NewReader(v1)); err != nil {
		t.Fatalf("ReadEdgeHandles(v1): %v", err)
	}
	if _, err := restoreBytes(t, &base, v1); err != nil {
		t.Fatalf("streamed restore of v1: %v", err)
	}
	// An unknown version is still refused.
	v4 := bytes.Clone(v1)
	binary.LittleEndian.PutUint32(v4[4:8], edgeHandlesFormatVersion+1)
	ehCorrupt(t, &base, v4, fmt.Sprintf("unsupported version %d", edgeHandlesFormatVersion+1))
}

// FuzzReadEdgeHandles feeds arbitrary bytes to the materialising reader. It
// must never panic and must return nil or ErrEdgeHandlesCorrupted. The seeds
// are a valid version-2 file, its version-1 form, and truncations of both.
func FuzzReadEdgeHandles(f *testing.F) {
	_, dir := streamFixture(f, 8)
	data, err := os.ReadFile(filepath.Join(dir, EdgeHandlesFile)) //nolint:gosec // G304: path under the fixture's temp dir
	if err != nil {
		f.Fatal(err)
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		f.Fatal(err)
	}
	payload, err := dec.DecodeAll(data[16:], nil)
	dec.Close()
	if err != nil {
		f.Fatal(err)
	}
	v1 := ehV1(payload)
	f.Add(data)
	f.Add(data[:len(data)/2])
	f.Add(data[:16])
	f.Add(v1)
	f.Add(v1[:len(v1)/2])
	f.Fuzz(func(t *testing.T, b []byte) {
		if _, err := ReadEdgeHandles(bytes.NewReader(b)); err != nil && !errors.Is(err, ErrEdgeHandlesCorrupted) {
			t.Fatalf("error %v, want nil or ErrEdgeHandlesCorrupted", err)
		}
	})
}
