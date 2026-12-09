package cypher_test

// edgehandles_columns_store_test.go — edgehandles.bin format versions 3 to 5,
// the column-encoded relationship records (rmp #3153; version 4, rmp #2048, adds
// PropPoint; version 5, rmp #3305, streams them), end to end through store.Open
// and Cypher: a store restored from a version-5 snapshot, from the same snapshot
// rewritten in the version-4 and version-3 layout, and from the same snapshot
// rewritten in the row layout of version 2 (the layout every earlier release
// wrote), reads back through Cypher exactly what the live store held before the
// checkpoint, for three relationship shapes.
//
// Layer: short.

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
)

// ehShape is one relationship shape of the #3138 fixtures: the properties each
// relationship carries, generated from its index.
type ehShape struct {
	name  string
	rels  int
	props func(i int) map[string]any
}

var ehShapes = []ehShape{
	{name: "gograph", rels: 600, props: func(i int) map[string]any {
		return map[string]any{
			"confidence":       []string{"EXTRACTED", "INFERRED"}[i%2],
			"confidence_score": []float64{1, 0.9, 0.8, 0.5}[i%4],
			"gen":              int64(i % 2),
			"payload":          fmt.Sprintf(`{"from":"n%d","to":"m%d","detail":%q}`, i/20, i, strings.Repeat("x", i%40)),
			"relation":         []string{"calls", "imports", "defines", "uses", "contains"}[i%5],
			"source_file":      fmt.Sprintf("pkg/file_%03d.go", i/6),
			"source_location":  fmt.Sprintf("L%d", i%97),
			"weight":           1.0,
			"flag":             i%3 == 0,
		}
	}},
	{name: "audit", rels: 1500, props: func(i int) map[string]any {
		return map[string]any{"seq": int64(i)}
	}},
	{name: "social", rels: 1500, props: func(i int) map[string]any {
		return map[string]any{
			"since":  int64(1_600_000_000 + i*37),
			"kind":   []string{"friend", "follows", "blocks", "likes"}[i%4],
			"weight": float64(i%100) / 7,
		}
	}},
}

// ehWriteShape creates the shape's relationships through Cypher: sources of 20
// relationships each, and every tenth relationship parallel to the previous one.
func ehWriteShape(t *testing.T, s tsfStore, sh ehShape) {
	t.Helper()
	rows := make([]any, 0, sh.rels)
	for i := range sh.rels {
		dst := i
		if i%10 == 9 {
			dst = i - 1 // a parallel relationship between the same two nodes
		}
		rows = append(rows, map[string]any{"s": int64(i / 20), "d": int64(dst), "p": sh.props(i)})
	}
	ctx := context.Background()
	for _, q := range []string{
		`UNWIND $rows AS r MERGE (:Src {id: r.s})`,
		`UNWIND $rows AS r MERGE (:Dst {id: r.d})`,
		`UNWIND $rows AS r MATCH (a:Src {id: r.s}), (b:Dst {id: r.d}) CREATE (a)-[x:REL]->(b) SET x = r.p`,
	} {
		res, err := s.eng.RunInTxAny(ctx, q, map[string]any{"rows": rows})
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if err := res.Close(); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// ehDump returns every relationship as one line, its endpoints, type and
// properties (keys sorted), the lines sorted.
func ehDump(t *testing.T, s tsfStore) []string {
	t.Helper()
	res, err := s.eng.RunAny(context.Background(),
		`MATCH (a)-[r]->(b) UNWIND keys(r) AS k RETURN a.id, b.id, type(r), elementId(r), k, r[k]`, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Close() }() // read-only
	byRel := map[string][]string{}
	for res.Next() {
		rel := fmt.Sprintf("%v>%v:%v#%v", res.ValueAt(0), res.ValueAt(1), res.ValueAt(2), res.ValueAt(3))
		byRel[rel] = append(byRel[rel], fmt.Sprintf("%v=%#v", res.ValueAt(4), res.ValueAt(5)))
	}
	if err := res.Err(); err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(byRel))
	for rel, props := range byRel {
		sort.Strings(props)
		out = append(out, rel+" {"+strings.Join(props, ", ")+"}")
	}
	sort.Strings(out)
	return out
}

// TestEdgeHandlesV3_CypherRestoreEquivalence restores each shape from its
// version-3 snapshot and from that snapshot rewritten as version 2, and requires
// Cypher to read back, both times, the relationships the live store held.
func TestEdgeHandlesV3_CypherRestoreEquivalence(t *testing.T) {
	t.Parallel()
	for _, sh := range ehShapes {
		t.Run(sh.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			s := tsfOpen(t, dir)
			ehWriteShape(t, s, sh)
			live := ehDump(t, s)
			if len(live) != sh.rels {
				t.Fatalf("the live store holds %d relationships with properties, want %d", len(live), sh.rels)
			}
			s.checkpoint(t, dir)
			s.close(t)
			// Version 5 (rmp #3305) is the version-4 column layout, streamed.
			if v := fileVersion(t, dir, snapshot.EdgeHandlesFile); v != 5 {
				t.Fatalf("edgehandles.bin is version %d, want 5", v)
			}

			for _, layout := range []string{"v5", "v4", "v3", "v2"} {
				switch layout {
				case "v4":
					rewriteEdgeHandlesColumnar(t, dir, 4)
				case "v3":
					setFileVersion(t, dir, snapshot.EdgeHandlesFile, 3)
				case "v2":
					rewriteEdgeHandlesAsV2(t, dir)
				}
				s = tsfOpen(t, dir)
				if ops := s.o.Recovery().WALOps; ops != 0 {
					s.close(t)
					t.Fatalf("%s: recovery replayed %d WAL ops; the relationships must come from the snapshot", layout, ops)
				}
				got := ehDump(t, s)
				s.close(t)
				if !slices.Equal(got, live) {
					t.Fatalf("%s: restored relationships differ from the live store (%d vs %d lines); first restored %q, first live %q",
						layout, len(got), len(live), first(got), first(live))
				}
			}
		})
	}
}

func first(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return lines[0]
}

// rewriteEdgeHandlesAsV2 rewrites the edgehandles.bin of the snapshot under dir
// in the row layout of format version 2 (the layout every release before rmp
// #3153 wrote, in one zstd frame), holding the same records, and re-stamps its
// manifest entry. It encodes the scalar kinds these fixtures use.
func rewriteEdgeHandlesAsV2(t *testing.T, dir string) {
	t.Helper()
	path := findFile(t, dir, snapshot.EdgeHandlesFile)
	if path == "" {
		t.Fatalf("no %s under %s", snapshot.EdgeHandlesFile, dir)
	}
	data, err := os.ReadFile(path) //nolint:gosec // test-owned path
	if err != nil {
		t.Fatal(err)
	}
	rb, err := snapshot.ReadEdgeHandles(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	table := func(names map[string]struct{}) ([]string, map[string]uint32) {
		out := make([]string, 0, len(names))
		for n := range names {
			out = append(out, n)
		}
		sort.Strings(out)
		idx := make(map[string]uint32, len(out))
		for i, n := range out {
			idx[n] = uint32(i)
		}
		return out, idx
	}
	labelSet, keySet := map[string]struct{}{}, map[string]struct{}{}
	for _, r := range rb.Records {
		for _, l := range r.Labels {
			labelSet[l] = struct{}{}
		}
		for k := range r.Properties {
			keySet[k] = struct{}{}
		}
	}
	labels, labelIdx := table(labelSet)
	keys, keyIdx := table(keySet)
	le32 := binary.LittleEndian.AppendUint32
	le64 := binary.LittleEndian.AppendUint64
	var p []byte
	for _, tab := range [][]string{labels, keys} {
		p = le64(p, uint64(len(tab)))
		for _, n := range tab {
			p = le32(p, uint32(len(n)))
			p = append(p, n...)
		}
	}
	p = le64(p, uint64(len(rb.Records)))
	for _, r := range rb.Records {
		p = le64(le64(le64(p, r.Src), r.Dst), r.Handle)
		ls := slices.Sorted(slices.Values(r.Labels))
		p = le32(p, uint32(len(ls)))
		for _, l := range ls {
			p = le32(p, labelIdx[l])
		}
		ks := make([]string, 0, len(r.Properties))
		for k := range r.Properties {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		p = le32(p, uint32(len(ks)))
		for _, k := range ks {
			v := r.Properties[k]
			var raw []byte
			switch v.Kind() {
			case lpg.PropString:
				s, _ := v.String()
				raw = []byte(s)
			case lpg.PropInt64:
				i, _ := v.Int64()
				raw = le64(nil, uint64(i))
			case lpg.PropFloat64:
				f, _ := v.Float64()
				raw = le64(nil, math.Float64bits(f))
			case lpg.PropBool:
				b, _ := v.Bool()
				raw = []byte{0}
				if b {
					raw[0] = 1
				}
			default:
				t.Fatalf("rewriteEdgeHandlesAsV2: kind %d not supported by this fixture writer", v.Kind())
			}
			p = le32(p, keyIdx[k])
			p = append(p, byte(v.Kind()))
			p = le32(p, uint32(len(raw)))
			p = append(p, raw...)
		}
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	frame := enc.EncodeAll(p, nil)
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	out := le32(le32(nil, binary.LittleEndian.Uint32(data[0:4])), 2)
	out = le64(out, uint64(len(p)))
	out = append(out, frame...)
	if err := os.WriteFile(path, out, 0o600); err != nil { //nolint:gosec // G703: a test-owned path under t.TempDir()
		t.Fatal(err)
	}
	mPath := filepath.Join(filepath.Dir(path), "manifest.json")
	m, err := snapshot.ReadManifestFile(mPath)
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	for i := range m.Files {
		if m.Files[i].Name == snapshot.EdgeHandlesFile {
			m.Files[i].CRC32C = crc32.Checksum(out, crc32.MakeTable(crc32.Castagnoli))
			m.Files[i].Size = int64(len(out))
		}
	}
	f, err := os.OpenFile(mPath, os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // test-owned path
	if err != nil {
		t.Fatal(err)
	}
	if err := snapshot.WriteManifest(f, m); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// rewriteEdgeHandlesColumnar rewrites the version-5 edgehandles.bin of the
// snapshot under dir in the column layout of versions 3 and 4 — the same row
// groups behind a declared payload length, with the record count leading the
// payload and no end marker — stamped with version, and re-stamps its manifest
// entry (rmp #3305).
func rewriteEdgeHandlesColumnar(t *testing.T, dir string, version uint32) {
	t.Helper()
	path := findFile(t, dir, snapshot.EdgeHandlesFile)
	if path == "" {
		t.Fatalf("no %s under %s", snapshot.EdgeHandlesFile, dir)
	}
	data, err := os.ReadFile(path) //nolint:gosec // test-owned path
	if err != nil {
		t.Fatal(err)
	}
	if v := binary.LittleEndian.Uint32(data[4:8]); v != 5 {
		t.Fatalf("edgehandles.bin is version %d, want 5", v)
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	p5, err := dec.DecodeAll(data[8:], nil)
	dec.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(p5) < 9 || p5[len(p5)-9] != 0 {
		t.Fatal("version-5 payload does not end with the end marker and count")
	}
	p := append(append([]byte(nil), p5[len(p5)-8:]...), p5[:len(p5)-9]...)
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	frame := enc.EncodeAll(p, nil)
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	out := binary.LittleEndian.AppendUint32(nil, binary.LittleEndian.Uint32(data[0:4]))
	out = binary.LittleEndian.AppendUint32(out, version)
	out = binary.LittleEndian.AppendUint64(out, uint64(len(p)))
	out = append(out, frame...)
	if err := os.WriteFile(path, out, 0o600); err != nil { //nolint:gosec // G703: a test-owned path under t.TempDir()
		t.Fatal(err)
	}
	mPath := filepath.Join(filepath.Dir(path), "manifest.json")
	m, err := snapshot.ReadManifestFile(mPath)
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	for i := range m.Files {
		if m.Files[i].Name == snapshot.EdgeHandlesFile {
			m.Files[i].CRC32C = crc32.Checksum(out, crc32.MakeTable(crc32.Castagnoli))
			m.Files[i].Size = int64(len(out))
		}
	}
	f, err := os.OpenFile(mPath, os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // test-owned path
	if err != nil {
		t.Fatal(err)
	}
	if err := snapshot.WriteManifest(f, m); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}
