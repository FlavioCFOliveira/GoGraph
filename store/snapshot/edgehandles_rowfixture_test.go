package snapshot

// edgehandles_rowfixture_test.go — the row-layout writer of edgehandles.bin
// format versions 1 and 2, kept as a test fixture builder after rmp #3153 made
// the production writer emit the column-encoded version 3: the readers still
// accept versions 1 and 2, and these helpers build such files from records.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"sort"
	"testing"
)

// writeEdgeHandleRecord serialises one record and returns the byte count. A
// non-nil arena receives the encoded values (the caller resets it between
// records); nil encodes each value into a fresh slice.
// scratch must be a caller-owned buffer of at least 28 bytes, reused across
// records so each fixed-width field group is packed with PutUintNN and emitted
// in one Write — byte-identical to the per-field binary.Write it replaces, but
// without that path's per-field reflection/boxing and per-record allocation.
func writeEdgeHandleRecord(w io.Writer, scratch []byte, r *edgeHandleRaw, labelIdx, keyIdx map[string]uint32, arena *propValueArena) (int64, error) {
	total := int64(0)
	// Fixed prefix: src(8) | dst(8) | handle(8) | labelCount(4) = 28 bytes.
	binary.LittleEndian.PutUint64(scratch[0:8], r.src)
	binary.LittleEndian.PutUint64(scratch[8:16], r.dst)
	binary.LittleEndian.PutUint64(scratch[16:24], r.handle)
	if err := checkSnapshotPerRecordCount("edge handle label count", len(r.labels)); err != nil {
		return 0, err
	}
	binary.LittleEndian.PutUint32(scratch[24:28], uint32(len(r.labels)))
	if _, err := w.Write(scratch[:28]); err != nil {
		return 0, err
	}
	total += 28
	for _, name := range r.labels {
		si, ok := labelIdx[name]
		if !ok {
			return 0, fmt.Errorf("snapshot: edge handle label %q not in table", name)
		}
		binary.LittleEndian.PutUint32(scratch[0:4], si)
		if _, err := w.Write(scratch[:4]); err != nil {
			return 0, err
		}
		total += 4
	}
	if err := checkSnapshotPerRecordCount("edge handle property count", len(r.propKeys)); err != nil {
		return 0, err
	}
	binary.LittleEndian.PutUint32(scratch[0:4], uint32(len(r.propKeys)))
	if _, err := w.Write(scratch[:4]); err != nil {
		return 0, err
	}
	total += 4
	for j, key := range r.propKeys {
		ki, ok := keyIdx[key]
		if !ok {
			return 0, fmt.Errorf("snapshot: edge handle property key %q not in table", key)
		}
		var valBytes []byte
		var verr error
		if arena != nil {
			valBytes, verr = encodePropertyValueInto(arena, r.propVals[j])
		} else {
			valBytes, verr = encodePropertyValue(r.propVals[j])
		}
		if verr != nil {
			return 0, verr
		}
		// Per-property header: keyIdx(4) | kind(1) | valLen(4) = 9 bytes.
		binary.LittleEndian.PutUint32(scratch[0:4], ki)
		scratch[4] = byte(r.propVals[j].Kind())
		if err := checkSnapshotValueLen("edge handle property value", len(valBytes)); err != nil {
			return 0, err
		}
		binary.LittleEndian.PutUint32(scratch[5:9], uint32(len(valBytes)))
		if _, err := w.Write(scratch[:9]); err != nil {
			return 0, err
		}
		if _, err := w.Write(valBytes); err != nil {
			return 0, err
		}
		total += 4 + 1 + 4 + int64(len(valBytes))
	}
	return total, nil
}

// writeEdgeHandleStrTable emits a length-prefixed string table and returns the
// byte count. It is the exact dual of [readEdgeHandleStrTable] and is a
// package-level function, rather than the closure it was, so the guard it
// applies is reachable from a test without reconstructing the format by hand
// (rmp #2743).
func writeEdgeHandleStrTable(w io.Writer, names []string) (int64, error) {
	if err := binary.Write(w, binary.LittleEndian, uint64(len(names))); err != nil {
		return 0, err
	}
	total := int64(8)
	for _, n := range names {
		if err := checkSnapshotStringLen("edge handle string-table entry", len(n)); err != nil {
			return total, err
		}
		if err := binary.Write(w, binary.LittleEndian, uint32(len(n))); err != nil {
			return total, err
		}
		if _, err := w.Write([]byte(n)); err != nil {
			return total, err
		}
		total += 4 + int64(len(n))
	}
	return total, nil
}

// ehRowPayload returns the version-1/2 row payload (label table, key table,
// count, records) holding the records of rb, in order, each record's labels and
// keys sorted, as the writer before rmp #3153 laid them out.
func ehRowPayload(t testing.TB, rb EdgeHandlesReadback) []byte {
	t.Helper()
	labelSet, keySet := map[string]struct{}{}, map[string]struct{}{}
	for _, r := range rb.Records {
		for _, l := range r.Labels {
			labelSet[l] = struct{}{}
		}
		for k := range r.Properties {
			keySet[k] = struct{}{}
		}
	}
	table := func(set map[string]struct{}) ([]string, map[string]uint32) {
		names := make([]string, 0, len(set))
		for n := range set {
			names = append(names, n)
		}
		sort.Strings(names)
		idx := make(map[string]uint32, len(names))
		for i, n := range names {
			idx[n] = uint32(i)
		}
		return names, idx
	}
	labels, labelIdx := table(labelSet)
	keys, keyIdx := table(keySet)
	var buf bytes.Buffer
	if _, err := writeEdgeHandleStrTable(&buf, labels); err != nil {
		t.Fatal(err)
	}
	if _, err := writeEdgeHandleStrTable(&buf, keys); err != nil {
		t.Fatal(err)
	}
	_ = binary.Write(&buf, binary.LittleEndian, uint64(len(rb.Records)))
	scratch := make([]byte, 28)
	for _, r := range rb.Records {
		raw := edgeHandleRaw{src: r.Src, dst: r.Dst, handle: r.Handle, labels: append([]string(nil), r.Labels...)}
		sort.Strings(raw.labels)
		for k := range r.Properties {
			raw.propKeys = append(raw.propKeys, k)
		}
		sort.Strings(raw.propKeys)
		for _, k := range raw.propKeys {
			raw.propVals = append(raw.propVals, r.Properties[k])
		}
		if _, err := writeEdgeHandleRecord(&buf, scratch, &raw, labelIdx, keyIdx, nil); err != nil {
			t.Fatal(err)
		}
	}
	return buf.Bytes()
}

// ehRowFileV1 returns rb as a version-1 file: the row payload uncompressed.
func ehRowFileV1(t testing.TB, rb EdgeHandlesReadback) []byte {
	t.Helper()
	return ehV1(ehRowPayload(t, rb))
}

// ehRowFileV2 returns rb as a version-2 file: the row payload in one zstd frame.
func ehRowFileV2(t *testing.T, rb EdgeHandlesReadback) []byte {
	t.Helper()
	payload := ehRowPayload(t, rb)
	out := binary.LittleEndian.AppendUint32(nil, edgeHandlesMagic)
	out = binary.LittleEndian.AppendUint32(out, edgeHandlesFormatVersionZstd)
	out = binary.LittleEndian.AppendUint64(out, uint64(len(payload)))
	return append(out, zstdStream(t, payload)...)
}
