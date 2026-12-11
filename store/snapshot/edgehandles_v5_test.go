package snapshot

// edgehandles_v5_test.go — edgehandles.bin format version 5 (rmp #3305): the
// streamed layout the writer emits, the version-4 files it replaces still
// loading to the same graph (the migration of an older store), and a damaged
// version-5 stream refused with a typed error.
//
// Layer: short.

import (
	"bytes"
	"encoding/binary"
	"sort"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// ehV5 returns a version-5 file whose zstd stream holds payload.
func ehV5(t testing.TB, payload []byte) []byte {
	t.Helper()
	out := binary.LittleEndian.AppendUint32(nil, edgeHandlesMagic)
	out = binary.LittleEndian.AppendUint32(out, edgeHandlesFormatVersion)
	return append(out, zstdStream(t, payload)...)
}

// TestEdgeHandles_V5LayoutAndV4Migration pins the version-5 layout — an 8-byte
// header and one zstd frame, the groups closed by the end marker and the
// count — and requires a version-4 file of the same records to
// load to the same records and, through the streamed restore, to the same graph:
// loading an older store migrates it.
func TestEdgeHandles_V5LayoutAndV4Migration(t *testing.T) {
	t.Parallel()
	data, base, _ := ehFixture(t, 300)
	if v := binary.LittleEndian.Uint32(data[4:8]); v != 5 {
		t.Fatalf("writer emitted version %d, want 5", v)
	}
	// No declared payload length: the zstd frame starts right after the
	// version (its magic is 0xFD2FB528).
	if m := binary.LittleEndian.Uint32(data[8:12]); m != 0xFD2FB528 {
		t.Fatalf("bytes 8..12 = %#x, want the zstd frame magic", m)
	}
	rb5, err := ReadEdgeHandles(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("ReadEdgeHandles(v5): %v", err)
	}
	if len(rb5.Records) == 0 {
		t.Fatal("the fixture wrote no edge handle record")
	}

	// The same records as a version-4 file, written by the pre-#3305 writer.
	var body chunkSink
	gw := newEhGroupWriter()
	for i := range rb5.Records {
		r := ehRawOf(&rb5.Records[i])
		if err := gw.add(&r, &body); err != nil {
			t.Fatal(err)
		}
	}
	if err := gw.flush(&body); err != nil {
		t.Fatal(err)
	}
	var v4 bytes.Buffer
	if _, _, err := writeEdgeHandlesFileV4(&v4, uint64(len(rb5.Records)), &body); err != nil {
		t.Fatal(err)
	}
	rb4, err := ReadEdgeHandles(bytes.NewReader(v4.Bytes()))
	if err != nil {
		t.Fatalf("ReadEdgeHandles(v4): %v", err)
	}
	ehSameRecords(t, "v4", rb4.Records, rb5.Records)

	got5, err := restoreBytes(t, &base, data)
	if err != nil {
		t.Fatalf("streamed restore of v5: %v", err)
	}
	got4, err := restoreBytes(t, &base, v4.Bytes())
	if err != nil {
		t.Fatalf("streamed restore of v4: %v", err)
	}
	for i, name := range []string{"labels", "properties", "edgehandles"} {
		if !bytes.Equal(got4[i], got5[i]) {
			t.Errorf("%s re-serialised from the v4 load differs from the v5 load", name)
		}
	}
	// The next write of the v4 load is version 5.
	if v := binary.LittleEndian.Uint32(got4[2][4:8]); v != edgeHandlesFormatVersion {
		t.Errorf("re-serialising the v4 load writes version %d, want %d", v, edgeHandlesFormatVersion)
	}
}

// ehRawOf returns the writer's form of a read record: labels and keys sorted,
// as the writer emits them.
func ehRawOf(r *EdgeHandleRecord) edgeHandleRaw {
	raw := edgeHandleRaw{src: r.Src, dst: r.Dst, handle: r.Handle, labels: r.Labels}
	for k := range r.Properties {
		raw.propKeys = append(raw.propKeys, k)
	}
	sort.Strings(raw.propKeys)
	for _, k := range raw.propKeys {
		raw.propVals = append(raw.propVals, r.Properties[k])
	}
	return raw
}

// TestEdgeHandles_V5Damaged requires a typed error from both readers for a
// version-5 stream without its end marker, with a count that disagrees with
// its groups, with bytes after the count, with a truncated count, and cut short.
func TestEdgeHandles_V5Damaged(t *testing.T) {
	t.Parallel()
	data, base, _ := ehFixture(t, 120)
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	p, err := dec.DecodeAll(data[8:], nil)
	if err != nil {
		t.Fatal(err)
	}
	groups, count := p[:len(p)-9], binary.LittleEndian.Uint64(p[len(p)-8:])
	tail := func(marker byte, c uint64) []byte {
		b := append([]byte(nil), groups...)
		b = append(b, marker)
		return binary.LittleEndian.AppendUint64(b, c)
	}
	if _, err := ReadEdgeHandles(bytes.NewReader(ehV5(t, tail(0, count)))); err != nil {
		t.Fatalf("the re-framed intact payload is refused: %v", err)
	}
	ehCorrupt(t, &base, ehV5(t, groups), "end marker")
	ehCorrupt(t, &base, ehV5(t, tail(0, count+1)), "after the end marker")
	ehCorrupt(t, &base, ehV5(t, tail(0, count-1)), "after the end marker")
	ehCorrupt(t, &base, ehV5(t, append(tail(0, count), 0)), "past the record count")
	ehCorrupt(t, &base, ehV5(t, tail(0, count)[:len(p)-3]), "")
	for _, cut := range []int{6, 8, 12, len(data) / 2, len(data) - 4, len(data) - 1} {
		ehCorrupt(t, &base, data[:cut], "")
	}
}

// TestEhStreamWriter_DoesNotBufferTheBody: the version-5 writer hands each
// group to the file as it is written, so bytes reach the destination before
// the last group exists (the F3 follow-up of rmp #3305: the offline publish no
// longer holds edgehandles.bin's body).
func TestEhStreamWriter_DoesNotBufferTheBody(t *testing.T) {
	t.Parallel()
	var dst bytes.Buffer
	sw := &ehStreamWriter{w: &dst}
	defer sw.release()
	gw := newEhGroupWriter()
	raws := ehMixedRaws(ehGroupMaxRecords + 10)
	var seen int
	for i := range raws {
		if err := gw.add(&raws[i], sw); err != nil {
			t.Fatal(err)
		}
		if i == ehGroupMaxRecords+5 {
			seen = dst.Len()
		}
	}
	if err := gw.flush(sw); err != nil {
		t.Fatal(err)
	}
	if seen == 0 {
		t.Fatal("no byte reached the destination before the last group: the body is buffered")
	}
	if _, _, err := sw.finish(uint64(len(raws))); err != nil {
		t.Fatal(err)
	}
	rb, err := ReadEdgeHandles(bytes.NewReader(dst.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	ehSameRecords(t, "streamed", rb.Records, ehRecordsOf(raws))
}
