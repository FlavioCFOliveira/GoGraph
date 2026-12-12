package snapshot

// stream_components_test.go — the record-at-a-time component readers exposed
// through internal/snapstream (rmp #3463, tested by rmp #3500).
//
// Every reader is pinned to its whole-component counterpart (readVerifiedCSR,
// readVerifiedMapperBytes, readVerifiedLabels, readVerifiedTombstones) on the
// same bytes: on generated snapshots of every layout (dense, codec and absent
// weights; string and codec mappers; per-slot and per-pair labels; legacy
// handle-less CSR), on hand-built edge cases, and on every single-byte
// mutation and every truncation of a written component. A damaged component
// must end its stream in ErrCorrupted, never io.EOF, with the checksum
// mismatch reported first.
//
// Layer: short.

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgrestore"
	"github.com/FlavioCFOliveira/GoGraph/internal/snapstream"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// ---- in-memory filesystem seam ---------------------------------------------

// scMemFS is an in-memory [fileSystem] for the streaming readers. It counts
// the read handles still open, so a test can require every reader to release
// what it opened, and with noSeek it hands out handles without io.Seeker, the
// reader's discard path. It is safe for concurrent use.
type scMemFS struct {
	mu     sync.Mutex
	files  map[string][]byte
	noSeek bool
	open   atomic.Int64
}

func newSCMemFS() *scMemFS { return &scMemFS{files: map[string][]byte{}} }

// clone returns an independent copy of m.
func (m *scMemFS) clone() *scMemFS {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := &scMemFS{files: make(map[string][]byte, len(m.files)), noSeek: m.noSeek}
	for k, v := range m.files {
		c.files[k] = slices.Clone(v)
	}
	return c
}

func (m *scMemFS) get(path string) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.files[filepath.Clean(path)]
}

func (m *scMemFS) put(path string, b []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[filepath.Clean(path)] = b
}

func (m *scMemFS) MkdirAll(string, fs.FileMode) error { return nil }

func (m *scMemFS) Create(path string) (File, error) {
	return &scMemWriteFile{fs: m, path: path}, nil
}

func (m *scMemFS) OpenComponent(path string) (ReadFile, error) { return m.Open(path) }

func (m *scMemFS) Open(path string) (ReadFile, error) {
	b := m.get(path)
	if b == nil {
		if _, ok := m.files[filepath.Clean(path)]; !ok {
			return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
		}
	}
	m.open.Add(1)
	f := &scMemReadFile{Reader: bytes.NewReader(b), fs: m, size: int64(len(b))}
	if m.noSeek {
		return scNoSeekFile{f: f}, nil
	}
	return f, nil
}

func (m *scMemFS) Rename(oldPath, newPath string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[filepath.Clean(newPath)] = m.files[filepath.Clean(oldPath)]
	delete(m.files, filepath.Clean(oldPath))
	return nil
}

func (m *scMemFS) Remove(path string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.files, filepath.Clean(path))
	return nil
}

func (m *scMemFS) RemoveAll(path string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := filepath.Clean(path)
	for k := range m.files {
		if k == p || strings.HasPrefix(k, p+string(filepath.Separator)) {
			delete(m.files, k)
		}
	}
	return nil
}

func (m *scMemFS) Stat(path string) (fs.FileInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.files[filepath.Clean(path)]
	if !ok {
		return nil, &fs.PathError{Op: "stat", Path: path, Err: fs.ErrNotExist}
	}
	return scFileInfo{name: filepath.Base(path), size: int64(len(b))}, nil
}

func (m *scMemFS) DirSync(string) error { return nil }

func (m *scMemFS) ParentDirSync(string) error { return nil }

var _ fileSystem = (*scMemFS)(nil)

type scFileInfo struct {
	name string
	size int64
}

func (i scFileInfo) Name() string       { return i.name }
func (i scFileInfo) Size() int64        { return i.size }
func (i scFileInfo) Mode() fs.FileMode  { return 0o600 }
func (i scFileInfo) ModTime() time.Time { return time.Time{} }
func (i scFileInfo) IsDir() bool        { return false }
func (i scFileInfo) Sys() any           { return nil }

type scMemReadFile struct {
	*bytes.Reader
	fs     *scMemFS
	size   int64
	closed bool
}

func (f *scMemReadFile) Close() error {
	if f.closed {
		return errors.New("scMemFS: double close")
	}
	f.closed = true
	f.fs.open.Add(-1)
	return nil
}

func (f *scMemReadFile) Stat() (fs.FileInfo, error) { return scFileInfo{size: f.size}, nil }

// scNoSeekFile hides io.Seeker.
type scNoSeekFile struct{ f *scMemReadFile }

func (n scNoSeekFile) Read(p []byte) (int, error) { return n.f.Read(p) }
func (n scNoSeekFile) Close() error               { return n.f.Close() }
func (n scNoSeekFile) Stat() (fs.FileInfo, error) { return n.f.Stat() }

type scMemWriteFile struct {
	fs   *scMemFS
	path string
	buf  bytes.Buffer
}

func (w *scMemWriteFile) Write(p []byte) (int, error) { return w.buf.Write(p) }
func (w *scMemWriteFile) Sync() error                 { return nil }
func (w *scMemWriteFile) Close() error {
	w.fs.put(w.path, slices.Clone(w.buf.Bytes()))
	return nil
}
func (w *scMemWriteFile) Stat() (fs.FileInfo, error) {
	return scFileInfo{size: int64(w.buf.Len())}, nil
}

// ---- fixtures ----------------------------------------------------------------

const scDir = "snap"

// scLoadDir copies the files of the snapshot directory dir into a fresh
// scMemFS under scDir.
func scLoadDir(t testing.TB, dir string) *scMemFS {
	t.Helper()
	m := newSCMemFS()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name())) //nolint:gosec // G304: a fixture file under the test's temp dir
		if err != nil {
			t.Fatal(err)
		}
		m.put(filepath.Join(scDir, e.Name()), b)
	}
	return m
}

// scManifest reads the manifest of the scMemFS snapshot.
func scManifest(t testing.TB, m *scMemFS) Manifest {
	t.Helper()
	man, err := readManifestFileWith(m, filepath.Join(scDir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	return man
}

// scWriteManifest replaces the manifest of the scMemFS snapshot.
func scWriteManifest(t testing.TB, m *scMemFS, man *Manifest) {
	t.Helper()
	var buf bytes.Buffer
	if err := WriteManifest(&buf, *man); err != nil {
		t.Fatal(err)
	}
	m.put(filepath.Join(scDir, "manifest.json"), buf.Bytes())
}

// scSetComponent replaces component name with data. With consistent the
// manifest entry's size and CRC32C are rewritten to describe data (a
// CRC-valid file); otherwise the manifest still describes the old bytes.
func scSetComponent(t testing.TB, m *scMemFS, name string, data []byte, consistent bool) {
	t.Helper()
	m.put(filepath.Join(scDir, name), data)
	if !consistent {
		return
	}
	man := scManifest(t, m)
	e := findEntry(man.Files, name)
	if e == nil {
		man.Files = append(man.Files, FileEntry{Name: name})
		e = &man.Files[len(man.Files)-1]
	}
	e.Size = int64(len(data))
	e.CRC32C = crc32.Checksum(data, castagnoli)
	scWriteManifest(t, m, &man)
}

// scRawSnapshot returns an scMemFS holding a snapshot whose components are the
// given bytes, with a current-version manifest describing them.
func scRawSnapshot(t testing.TB, comps map[string][]byte) *scMemFS {
	t.Helper()
	m := newSCMemFS()
	man := Manifest{Version: ManifestVersion}
	names := slices.Sorted(func(yield func(string) bool) {
		for k := range comps {
			if !yield(k) {
				return
			}
		}
	})
	for _, name := range names {
		data := comps[name]
		m.put(filepath.Join(scDir, name), data)
		man.Files = append(man.Files, FileEntry{Name: name, Size: int64(len(data)), CRC32C: crc32.Checksum(data, castagnoli)})
	}
	scWriteManifest(t, m, &man)
	return m
}

func scName(i int) string { return fmt.Sprintf("n%02d", i) }

// scGraphFixture writes a full snapshot of a string-keyed float64 graph that
// carries every component the streaming readers cover: node labels (one and
// two per node), per-pair and per-handle relationship types on parallel edges,
// node and edge properties, removed nodes (tombstones.bin), a constraint and an
// index definition.
func scGraphFixture(t testing.TB) string {
	t.Helper()
	const nodes = 40
	g := lpg.New[string, float64](adjlist.Config{})
	for i := range nodes {
		if err := g.AddNode(scName(i)); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeLabel(scName(i), "Person"); err != nil {
			t.Fatal(err)
		}
		if i%3 == 0 {
			if err := g.SetNodeLabel(scName(i), "Admin"); err != nil {
				t.Fatal(err)
			}
		}
		if err := g.SetNodeProperty(scName(i), "name", lpg.StringValue(scName(i))); err != nil {
			t.Fatal(err)
		}
	}
	for i := range nodes {
		src, dst := scName(i), scName((i+1)%nodes)
		if err := g.AddEdge(src, dst, float64(i)+0.5); err != nil {
			t.Fatal(err)
		}
		if err := g.SetEdgeLabel(src, dst, "KNOWS"); err != nil {
			t.Fatal(err)
		}
		if err := g.SetEdgeProperty(src, dst, "since", lpg.Int64Value(int64(2000+i))); err != nil {
			t.Fatal(err)
		}
		far := scName((i + 5) % nodes)
		for p := range 2 {
			h, err := g.AddEdgeH(src, far, float64(p))
			if err != nil {
				t.Fatal(err)
			}
			if err := g.SetEdgeLabelByHandle(src, far, h, fmt.Sprintf("T%d", p)); err != nil {
				t.Fatal(err)
			}
			if err := g.SetEdgePropertyByHandle(src, far, h, "p", lpg.StringValue(fmt.Sprintf("v%d", p))); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, i := range []int{7, 13, 31} {
		if err := g.RemoveNode(scName(i)); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(t.TempDir(), "snap")
	cons := []ConstraintSpec{{Kind: 0, Label: "Person", Property: "name", Name: "uniq_name"}}
	idx := []IndexDefSpec{{Kind: 0, Label: "Person", Property: "name", Name: "idx_name"}}
	if err := WriteSnapshotFullWithConstraintsAndIndexDefs(dir, csr.BuildFromAdjList(g.AdjList()), g, cons, idx); err != nil {
		t.Fatalf("WriteSnapshotFullWithConstraintsAndIndexDefs: %v", err)
	}
	return dir
}

// scWeightlessCodecFixture writes a weightless int64-keyed graph with a codec
// mapper (mapper.bin version 2, csr.bin without weights).
func scWeightlessCodecFixture(t testing.TB) string {
	t.Helper()
	g := lpg.New[int64, float64](adjlist.Config{Weightless: true})
	for i := range int64(30) {
		if err := g.AddEdge(i*1_000_003, ((i+1)%30)*1_000_003, 0); err != nil {
			t.Fatal(err)
		}
		if i%4 == 0 {
			if err := g.AddEdge(i*1_000_003, i*1_000_003, 0); err != nil { // self-loop
				t.Fatal(err)
			}
		}
	}
	dir := filepath.Join(t.TempDir(), "snap")
	if err := WriteSnapshotFullWithMapperCodec(dir, csr.BuildFromAdjList(g.AdjList()), g, txn.NewInt64Codec()); err != nil {
		t.Fatalf("WriteSnapshotFullWithMapperCodec: %v", err)
	}
	return dir
}

// scCodecWeightFixture writes a graph whose weights are codec-encoded
// (variable-width varints).
func scCodecWeightFixture(t testing.TB) string {
	t.Helper()
	g := lpg.New[string, latency](adjlist.Config{})
	for i := range 25 {
		w := latency(time.Duration(i*i*i) * time.Millisecond) // 1- to 5-byte varints
		if err := g.AddEdge(scName(i), scName((i+3)%25), w); err != nil {
			t.Fatal(err)
		}
		if _, err := g.AddEdgeH(scName(i), scName((i+3)%25), w+1); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(t.TempDir(), "snap")
	if err := WriteSnapshotFullWithWeightCodecCtx(context.Background(), dir, csr.BuildFromAdjList(g.AdjList()), g, latencyCodec{}); err != nil {
		t.Fatalf("WriteSnapshotFullWithWeightCodecCtx: %v", err)
	}
	return dir
}

// scFloat32Fixture writes a graph with dense 4-byte weights.
func scFloat32Fixture(t testing.TB) string {
	t.Helper()
	g := lpg.New[string, float32](adjlist.Config{})
	for i := range 20 {
		if err := g.AddEdge(scName(i), scName((i*7)%20), float32(i)/4); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(t.TempDir(), "snap")
	if err := WriteSnapshotFull(dir, csr.BuildFromAdjList(g.AdjList()), g); err != nil {
		t.Fatalf("WriteSnapshotFull: %v", err)
	}
	return dir
}

// scStripHandles returns csr.bin without its trailing handle block: the
// layout of a snapshot written before every slot carried a stable handle.
func scStripHandles(t testing.TB, b []byte) []byte {
	t.Helper()
	nE := binary.LittleEndian.Uint64(b[8:16])
	cut := len(b) - 1 - 8*int(nE)
	if cut < csrHeaderSize || b[cut] != 1 {
		t.Fatalf("csr.bin carries no handle block to strip")
	}
	return slices.Clone(b[:cut])
}

// scLegacy turns the snapshot in m into a legacy undirected one: csr.bin
// without its handle column and a version-4 manifest, without integrity
// trailer, declaring "directed": false and "multigraph": false.
func scLegacy(t testing.TB, m *scMemFS) {
	t.Helper()
	scSetComponent(t, m, CSRFile, scStripHandles(t, m.get(filepath.Join(scDir, CSRFile))), true)
	man := scManifest(t, m)
	man.Version = 4
	man.Integrity = ""
	raw, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	obj["graph_config"] = map[string]any{"directed": false, "multigraph": false}
	raw, err = json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	m.put(filepath.Join(scDir, "manifest.json"), append(raw, '\n'))
}

// scLabelsV1 encodes rb in the labels.bin version-1 layout (per-pair edge
// records without a slot ordinal).
func scLabelsV1(rb *LabelsReadback) []byte {
	var b bytes.Buffer
	w := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	w(labelsMagic)
	w(uint32(1))
	w(uint64(len(rb.Strings)))
	for _, s := range rb.Strings {
		w(uint32(len(s)))
		b.WriteString(s)
	}
	w(uint64(len(rb.NodeLabels)))
	for _, nl := range rb.NodeLabels {
		w(nl.NodeID)
		w(nl.StringIdx)
	}
	w(uint64(len(rb.EdgeLabels)))
	for _, el := range rb.EdgeLabels {
		w(el.Src)
		w(el.Dst)
		w(el.StringIdx)
	}
	return b.Bytes()
}

// scRawCSR encodes a csr.bin by hand. weights is nil for a weightless file;
// wsize is the dense width, or weightSizeCodec for the offsets+payload layout.
// handles is nil for a file without the handle block.
func scRawCSR(verts, edges []uint64, wsize uint8, weights [][]byte, handles []uint64) []byte {
	var b bytes.Buffer
	w := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	w(uint64(len(verts)))
	w(uint64(len(edges)))
	if weights != nil {
		b.WriteByte(1)
		b.WriteByte(wsize)
	} else {
		b.WriteByte(0)
		b.WriteByte(0)
	}
	w(verts)
	w(edges)
	switch {
	case weights != nil && wsize == weightSizeCodec:
		off := uint64(0)
		w(off)
		for _, x := range weights {
			off += uint64(len(x))
			w(off)
		}
		for _, x := range weights {
			b.Write(x)
		}
	case weights != nil:
		for _, x := range weights {
			b.Write(x)
		}
	}
	if handles != nil {
		b.WriteByte(1)
		w(handles)
	}
	return b.Bytes()
}

// scRawMapper encodes a mapper.bin by hand.
func scRawMapper(version uint16, ids []uint64, keys [][]byte) []byte {
	var b bytes.Buffer
	w := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	w(mapperMagic)
	w(version)
	w(uint64(len(ids)))
	for i, id := range ids {
		w(id)
		w(uint32(len(keys[i])))
		b.Write(keys[i])
	}
	return b.Bytes()
}

// scTinyCSR is a valid two-node csr.bin, for snapshots whose component under
// test is not csr.bin.
func scTinyCSR() []byte {
	return scRawCSR([]uint64{0, 1, 1}, []uint64{1}, 0, nil, []uint64{1})
}

// ---- stream and whole collection --------------------------------------------

// scMaxReads bounds a read loop, so a reader that never ends fails the test
// instead of hanging it.
const scMaxReads = 1 << 22

func scOpen(t testing.TB, m *scMemFS) snapstream.Source {
	t.Helper()
	src, err := snapstream.OpenFS(m, scDir)
	if err != nil {
		t.Fatalf("OpenFS: %v", err)
	}
	return src
}

// scCSRStream reads every edge of csr.bin through batches of the given size.
func scCSRStream(src snapstream.Source, batch int) (snapstream.CSRInfo, []snapstream.CSREdge, error) {
	r, err := src.CSR()
	if err != nil {
		return snapstream.CSRInfo{}, nil, err
	}
	defer func() { _ = r.Close() }()
	buf := make([]snapstream.CSREdge, batch)
	var out []snapstream.CSREdge
	for range scMaxReads {
		n, err := r.Read(buf)
		for _, e := range buf[:n] {
			e.Weight = bytes.Clone(e.Weight)
			out = append(out, e)
		}
		if err != nil {
			if n != 0 {
				return r.Info(), out, fmt.Errorf("Read returned %d records with error %w", n, err)
			}
			if errors.Is(err, io.EOF) {
				if _, again := r.Read(buf); !errors.Is(again, io.EOF) {
					return r.Info(), out, fmt.Errorf("Read after EOF returned %w", again)
				}
				return r.Info(), out, nil
			}
			return r.Info(), out, err
		}
		if n == 0 {
			return r.Info(), out, errors.New("Read returned 0 records without an error")
		}
	}
	return r.Info(), out, errors.New("CSR stream did not end")
}

// scCSRWhole derives the records the CSR stream must return from the whole
// reader's readback. ok is false when the readback's vertex offsets are not
// mutually consistent: the whole reader leaves that to ApplyCSRToGraph, the
// stream rejects it.
func scCSRWhole(rb *CSRReadback) (out []snapstream.CSREdge, ok bool) {
	nV := len(rb.Vertices)
	for i := 0; i+1 < nV; i++ {
		if rb.Vertices[i] > rb.Vertices[i+1] {
			return nil, false
		}
	}
	if nV > 0 && rb.Vertices[nV-1] > uint64(len(rb.Edges)) {
		return nil, false
	}
	for src := 0; src+1 < nV; src++ {
		for k := rb.Vertices[src]; k < rb.Vertices[src+1]; k++ {
			e := snapstream.CSREdge{Src: graph.NodeID(src), Dst: rb.Edges[k], Slot: k}
			if rb.Handles != nil {
				e.Handle = rb.Handles[k]
			}
			switch {
			case rb.CodecWeights():
				e.Weight = rb.WeightBytes[rb.WeightOffsets[k]:rb.WeightOffsets[k+1]]
			case rb.HasWeights:
				ws := uint64(rb.WeightSize)
				e.Weight = rb.WeightBytes[k*ws : (k+1)*ws]
			}
			out = append(out, e)
		}
	}
	return out, true
}

func scCSREqual(a, b []snapstream.CSREdge) bool {
	return slices.EqualFunc(a, b, func(x, y snapstream.CSREdge) bool {
		return x.Src == y.Src && x.Dst == y.Dst && x.Handle == y.Handle && x.Slot == y.Slot && bytes.Equal(x.Weight, y.Weight)
	})
}

func scMapperStream(src snapstream.Source, batch int) (snapstream.MapperInfo, []snapstream.MapperRecord, error) {
	r, err := src.Mapper()
	if err != nil {
		return snapstream.MapperInfo{}, nil, err
	}
	defer func() { _ = r.Close() }()
	buf := make([]snapstream.MapperRecord, batch)
	var out []snapstream.MapperRecord
	for range scMaxReads {
		n, err := r.Read(buf)
		for _, rec := range buf[:n] {
			rec.Key = bytes.Clone(rec.Key)
			out = append(out, rec)
		}
		if err != nil {
			if n != 0 {
				return r.Info(), out, fmt.Errorf("Read returned %d records with error %w", n, err)
			}
			if errors.Is(err, io.EOF) {
				return r.Info(), out, nil
			}
			return r.Info(), out, err
		}
		if n == 0 {
			return r.Info(), out, errors.New("Read returned 0 records without an error")
		}
	}
	return r.Info(), out, errors.New("mapper stream did not end")
}

func scMapperEqual(rb MapperReadback, recs []snapstream.MapperRecord) bool {
	return slices.EqualFunc(rb.RawPairs, recs, func(p MapperRawPair, r snapstream.MapperRecord) bool {
		return p.ID == r.ID && bytes.Equal(p.Key, r.Key)
	})
}

type scLabels struct {
	info  snapstream.LabelsInfo
	nodes []snapstream.NodeLabel
	edges []snapstream.EdgeLabel
}

// scLabelsStream reads node then edge records; with skipNodes it calls
// ReadEdges first, which must skip the node section.
func scLabelsStream(src snapstream.Source, batch int, skipNodes bool) (scLabels, error) {
	var out scLabels
	r, err := src.Labels()
	if err != nil {
		return out, err
	}
	defer func() { _ = r.Close() }()
	out.info = r.Info()
	if !skipNodes {
		buf := make([]snapstream.NodeLabel, batch)
		done := false
		for range scMaxReads {
			n, err := r.ReadNodes(buf)
			out.nodes = append(out.nodes, buf[:n]...)
			if err != nil {
				if n != 0 {
					return out, fmt.Errorf("ReadNodes returned %d records with error %w", n, err)
				}
				if !errors.Is(err, io.EOF) {
					return out, err
				}
				done = true
				break
			}
			if n == 0 {
				return out, errors.New("ReadNodes returned 0 records without an error")
			}
		}
		if !done {
			return out, errors.New("node-label stream did not end")
		}
	}
	buf := make([]snapstream.EdgeLabel, batch)
	for range scMaxReads {
		n, err := r.ReadEdges(buf)
		out.edges = append(out.edges, buf[:n]...)
		if err != nil {
			if n != 0 {
				return out, fmt.Errorf("ReadEdges returned %d records with error %w", n, err)
			}
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return out, err
		}
		if n == 0 {
			return out, errors.New("ReadEdges returned 0 records without an error")
		}
	}
	return out, errors.New("edge-label stream did not end")
}

// scLabelsEqual compares a stream against the whole readback; nodes is false
// when the stream skipped the node section.
func scLabelsEqual(rb *LabelsReadback, got *scLabels, nodes bool) string {
	if !slices.Equal(rb.Strings, got.info.Strings) {
		return fmt.Sprintf("strings %q, whole %q", got.info.Strings, rb.Strings)
	}
	if got.info.Version != rb.Version || got.info.PerSlot != (rb.Version >= labelsFormatVersionPerSlot) {
		return fmt.Sprintf("info version %d perSlot %v, whole version %d", got.info.Version, got.info.PerSlot, rb.Version)
	}
	if nodes {
		want := make([]snapstream.NodeLabel, 0, len(rb.NodeLabels))
		for _, nl := range rb.NodeLabels {
			want = append(want, snapstream.NodeLabel{ID: graph.NodeID(nl.NodeID), Label: rb.Strings[nl.StringIdx]})
		}
		if !slices.Equal(want, got.nodes) {
			return fmt.Sprintf("node labels %v, whole %v", got.nodes, want)
		}
	}
	want := make([]snapstream.EdgeLabel, 0, len(rb.EdgeLabels))
	for _, el := range rb.EdgeLabels {
		want = append(want, snapstream.EdgeLabel{Src: graph.NodeID(el.Src), Dst: graph.NodeID(el.Dst), Slot: el.Slot, Label: rb.Strings[el.StringIdx]})
	}
	if !slices.Equal(want, got.edges) {
		return fmt.Sprintf("edge labels %v, whole %v", got.edges, want)
	}
	return ""
}

func scTombstonesStream(src snapstream.Source, batch int) (uint64, []graph.NodeID, error) {
	r, err := src.Tombstones()
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = r.Close() }()
	buf := make([]graph.NodeID, batch)
	var out []graph.NodeID
	for range scMaxReads {
		n, err := r.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			if n != 0 {
				return r.Count(), out, fmt.Errorf("Read returned %d records with error %w", n, err)
			}
			if errors.Is(err, io.EOF) {
				return r.Count(), out, nil
			}
			return r.Count(), out, err
		}
		if n == 0 {
			return r.Count(), out, errors.New("Read returned 0 records without an error")
		}
	}
	return r.Count(), out, errors.New("tombstone stream did not end")
}

// scCompare streams component name of the snapshot in m and reads it whole,
// and returns a description of any disagreement: the stream must succeed
// exactly when the whole reader does (CSR: and its offsets are consistent), an
// error must wrap ErrCorrupted, and on success the records must be equal.
// streamErr is the stream's error, for callers that check it further.
func scCompare(t testing.TB, m *scMemFS, name string, batch int) (diff string, streamErr error) {
	t.Helper()
	man := scManifest(t, m)
	e := findEntry(man.Files, name)
	path := filepath.Join(scDir, name)
	src := scOpen(t, m)
	check := func(wholeOK bool, wholeErr, sErr error, equal func() string) string {
		if sErr != nil && !errors.Is(sErr, ErrCorrupted) {
			return fmt.Sprintf("stream error %v does not wrap ErrCorrupted", sErr)
		}
		switch {
		case wholeOK && sErr != nil:
			return fmt.Sprintf("whole reader accepted the file, stream failed: %v", sErr)
		case !wholeOK && sErr == nil:
			return fmt.Sprintf("whole reader failed (%v), stream accepted the file", wholeErr)
		case wholeOK:
			return equal()
		}
		return ""
	}
	switch name {
	case CSRFile:
		rb, wErr := readVerifiedCSR(m, path, e.CRC32C, e.Size)
		info, got, sErr := scCSRStream(src, batch)
		want, consistent := scCSRWhole(&rb)
		d := check(wErr == nil && consistent, wErr, sErr, func() string {
			if info.Edges != uint64(len(rb.Edges)) || info.HasHandles != (rb.Handles != nil) {
				return fmt.Sprintf("info %+v, whole edges %d handles %v", info, len(rb.Edges), rb.Handles != nil)
			}
			if len(rb.Vertices) > 0 && info.Sources != uint64(len(rb.Vertices)-1) {
				return fmt.Sprintf("info sources %d, whole %d", info.Sources, len(rb.Vertices)-1)
			}
			if !scCSREqual(want, got) {
				return fmt.Sprintf("records differ:\nstream %v\nwhole  %v", got, want)
			}
			return ""
		})
		return d, sErr
	case MapperFile:
		rb, wErr := readVerifiedMapperBytes(m, path, e.CRC32C, e.Size)
		info, got, sErr := scMapperStream(src, batch)
		d := check(wErr == nil, wErr, sErr, func() string {
			if info.Pairs != uint64(len(rb.RawPairs)) {
				return fmt.Sprintf("info pairs %d, whole %d", info.Pairs, len(rb.RawPairs))
			}
			if !scMapperEqual(rb, got) {
				return "records differ"
			}
			return ""
		})
		return d, sErr
	case LabelsFile:
		rb, wErr := readVerifiedLabels(m, path, e.CRC32C, e.Size)
		got, sErr := scLabelsStream(src, batch, false)
		d := check(wErr == nil, wErr, sErr, func() string { return scLabelsEqual(&rb, &got, true) })
		return d, sErr
	case TombstonesFile:
		rb, wErr := readVerifiedTombstones(m, path, e.CRC32C)
		count, got, sErr := scTombstonesStream(src, batch)
		d := check(wErr == nil, wErr, sErr, func() string {
			if count != uint64(len(rb.IDs)) || !slices.Equal(rb.IDs, got) {
				return fmt.Sprintf("count %d ids %v, whole %v", count, got, rb.IDs)
			}
			return ""
		})
		return d, sErr
	}
	t.Fatalf("scCompare: unknown component %q", name)
	return "", nil
}

// ---- parity ------------------------------------------------------------------

// scFixtures returns every generated and hand-built snapshot the parity tests
// run over, keyed by layout.
func scFixtures(t *testing.T) map[string]*scMemFS {
	t.Helper()
	full := scLoadDir(t, scGraphFixture(t))
	legacy := full.clone()
	scLegacy(t, legacy)
	labelsV1 := full.clone()
	rb, err := readVerifiedLabels(full, filepath.Join(scDir, LabelsFile), findEntry(scManifest(t, full).Files, LabelsFile).CRC32C, 0)
	if err != nil {
		t.Fatal(err)
	}
	scSetComponent(t, labelsV1, LabelsFile, scLabelsV1(&rb), true)

	return map[string]*scMemFS{
		"full-dense8-handles":      full,
		"weightless-codec-mapper":  scLoadDir(t, scWeightlessCodecFixture(t)),
		"codec-weights":            scLoadDir(t, scCodecWeightFixture(t)),
		"dense4":                   scLoadDir(t, scFloat32Fixture(t)),
		"legacy-undirected":        legacy,
		"labels-v1":                labelsV1,
		"csr-offset-gaps":          scGapsFixture(t),
		"csr-codec-gaps-nohandles": scCodecGapsFixture(t),
		"csr-empty":                scRawSnapshot(t, map[string][]byte{CSRFile: scRawCSR(nil, nil, 0, nil, nil)}),
		"csr-one-offset": scRawSnapshot(t, map[string][]byte{
			CSRFile: scRawCSR([]uint64{0}, []uint64{3}, 2, [][]byte{{1, 2}}, []uint64{5}),
		}),
		"csr-codec-zero-edges": scRawSnapshot(t, map[string][]byte{
			CSRFile: scRawCSR([]uint64{0, 0}, nil, weightSizeCodec, [][]byte{}, nil),
		}),
	}
}

// scGapsFixture is a hand-built csr.bin whose slots 0-1 precede the first
// source and 7-8 follow the last: neither reader returns them.
func scGapsFixture(t testing.TB) *scMemFS {
	t.Helper()
	w8 := func(v uint64) []byte { return binary.LittleEndian.AppendUint64(nil, v) }
	return scRawSnapshot(t, map[string][]byte{
		CSRFile: scRawCSR([]uint64{2, 4, 4, 7}, []uint64{9, 9, 1, 2, 0, 0, 2, 9, 9}, 8,
			[][]byte{w8(10), w8(11), w8(12), w8(13), w8(14), w8(15), w8(16), w8(17), w8(18)},
			[]uint64{90, 91, 92, 93, 94, 95, 96, 97, 98}),
	})
}

// scCodecGapsFixture is a hand-built codec-weight csr.bin without handles whose
// first slot and last three slots lie outside every source's range, so the
// codec offsets of unreturned slots are validated by the end-of-stream check.
func scCodecGapsFixture(t testing.TB) *scMemFS {
	t.Helper()
	return scRawSnapshot(t, map[string][]byte{
		CSRFile: scRawCSR([]uint64{1, 2, 3}, []uint64{0, 1, 0, 1, 1, 0}, weightSizeCodec,
			[][]byte{{1}, {}, {2, 3, 4}, {5}, {6, 7}, {8}}, nil),
	})
}

// TestStreamComponents_ParityWithWholeReaders pins every streaming reader to
// its whole-component reader on every fixture layout, for batch sizes that
// split records across calls, on a seekable and a non-seekable backend, and
// requires every handle to be released.
func TestStreamComponents_ParityWithWholeReaders(t *testing.T) {
	t.Parallel()
	fixtures := scFixtures(t)
	// Every component the generated fixtures must carry, so a writer change
	// that drops one cannot turn this test vacuous.
	for name, comps := range map[string][]string{
		"full-dense8-handles":     {CSRFile, MapperFile, LabelsFile, TombstonesFile},
		"weightless-codec-mapper": {CSRFile, MapperFile},
		"codec-weights":           {CSRFile, MapperFile},
	} {
		src := scOpen(t, fixtures[name])
		for _, c := range comps {
			if !src.Has(c) {
				t.Fatalf("fixture %s carries no %s", name, c)
			}
		}
	}
	for name, base := range fixtures {
		for _, noSeek := range []bool{false, true} {
			for _, batch := range []int{1, 3, 4096} {
				t.Run(fmt.Sprintf("%s/noseek=%v/batch=%d", name, noSeek, batch), func(t *testing.T) {
					t.Parallel()
					m := base.clone()
					m.noSeek = noSeek
					src := scOpen(t, m)
					for _, comp := range []string{CSRFile, MapperFile, LabelsFile, TombstonesFile} {
						if !src.Has(comp) {
							continue
						}
						if d, err := scCompare(t, m, comp, batch); d != "" || err != nil {
							t.Errorf("%s: %s (stream error %v)", comp, d, err)
						}
					}
					if n := m.open.Load(); n != 0 {
						t.Errorf("%d file handles left open", n)
					}
				})
			}
		}
	}
}

// TestStreamComponents_InfoAndLayouts pins the header information each reader
// reports for the layouts of the generated fixtures.
func TestStreamComponents_InfoAndLayouts(t *testing.T) {
	t.Parallel()
	fx := scFixtures(t)
	cases := []struct {
		fixture       string
		layout        snapstream.WeightLayout
		width         uint8
		handles       bool
		mapperVersion uint16
	}{
		{"full-dense8-handles", snapstream.WeightsDense, 8, true, mapperFormatVersionString},
		{"weightless-codec-mapper", snapstream.WeightsNone, 0, true, mapperFormatVersionCodec},
		{"codec-weights", snapstream.WeightsCodec, 0, true, mapperFormatVersionString},
		{"dense4", snapstream.WeightsDense, 4, true, mapperFormatVersionString},
		{"legacy-undirected", snapstream.WeightsDense, 8, false, mapperFormatVersionString},
	}
	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			t.Parallel()
			src := scOpen(t, fx[tc.fixture])
			info, recs, err := scCSRStream(src, 64)
			if err != nil {
				t.Fatal(err)
			}
			if info.Layout != tc.layout || info.WeightWidth != tc.width || info.HasHandles != tc.handles {
				t.Errorf("info = %+v, want layout %d width %d handles %v", info, tc.layout, tc.width, tc.handles)
			}
			if len(recs) == 0 {
				t.Fatal("fixture CSR streamed no edge")
			}
			for _, e := range recs {
				if !tc.handles && e.Handle != 0 {
					t.Fatalf("handle-less CSR yielded handle %d", e.Handle)
				}
				if tc.handles && e.Handle == 0 {
					t.Fatalf("CSR with handles yielded handle 0 at slot %d", e.Slot)
				}
				if tc.layout == snapstream.WeightsNone && len(e.Weight) != 0 {
					t.Fatalf("weightless CSR yielded weight %x", e.Weight)
				}
				if tc.layout == snapstream.WeightsDense && len(e.Weight) != int(tc.width) {
					t.Fatalf("dense weight of %d bytes, want %d", len(e.Weight), tc.width)
				}
			}
			mi, _, err := scMapperStream(src, 64)
			if err != nil {
				t.Fatal(err)
			}
			if mi.Version != tc.mapperVersion {
				t.Errorf("mapper version %d, want %d", mi.Version, tc.mapperVersion)
			}
		})
	}
	t.Run("codec-weights-decode", func(t *testing.T) {
		t.Parallel()
		_, recs, err := scCSRStream(scOpen(t, fx["codec-weights"]), 5)
		if err != nil {
			t.Fatal(err)
		}
		widths := map[int]bool{}
		for _, e := range recs {
			if _, rest, err := (latencyCodec{}).Decode(e.Weight); err != nil || len(rest) != 0 {
				t.Fatalf("slot %d weight %x does not decode as one varint: %v", e.Slot, e.Weight, err)
			}
			widths[len(e.Weight)] = true
		}
		if len(widths) < 2 {
			t.Fatalf("codec fixture weights all %v bytes wide: the variable-width path is not exercised", widths)
		}
	})
}

// TestStreamComponents_LegacyShape pins that the stream reports the legacy
// undirected shape and leaves the mirror handles unreconstructed (Handle 0),
// where the materialising loader assigns them.
func TestStreamComponents_LegacyShape(t *testing.T) {
	t.Parallel()
	fx := scFixtures(t)
	for name, want := range map[string][2]bool{
		"legacy-undirected":   {true, true},
		"full-dense8-handles": {false, false},
	} {
		und, simple := scOpen(t, fx[name]).LegacyShape()
		if und != want[0] || simple != want[1] {
			t.Errorf("%s: LegacyShape = (%v, %v), want (%v, %v)", name, und, simple, want[0], want[1])
		}
	}
	ls, err := LoadSnapshotFullFS(fx["legacy-undirected"], scDir)
	if err != nil {
		t.Fatal(err)
	}
	if !ls.Legacy.Undirected || ls.CSR.Handles == nil {
		t.Fatalf("materialising loader: legacy %+v, handles assigned %v", ls.Legacy, ls.CSR.Handles != nil)
	}
	if v := scOpen(t, fx["legacy-undirected"]).ManifestVersion(); v != 4 {
		t.Errorf("ManifestVersion = %d, want 4", v)
	}
}

// TestStreamComponents_SourceSmallComponents pins NodeIDs, IndexDefs,
// Constraints, Manifest and the properties / edge-handle streaming exposed by
// the Source to the materialising loader, and the property record count to the
// records the sink received (rmp #3463 FINDING: a migration compares them).
func TestStreamComponents_SourceSmallComponents(t *testing.T) {
	t.Parallel()
	m := scLoadDir(t, scGraphFixture(t))
	ls, err := LoadSnapshotFullFS(m, scDir)
	if err != nil {
		t.Fatal(err)
	}
	src := scOpen(t, m)

	if man, ok := src.Manifest().(Manifest); !ok || man.Version != ls.Manifest.Version || len(man.Files) != len(ls.Manifest.Files) {
		t.Errorf("Manifest() = %T %+v", src.Manifest(), src.Manifest())
	}
	if src.ManifestVersion() != ManifestVersion {
		t.Errorf("ManifestVersion = %d", src.ManifestVersion())
	}
	ids, err := src.NodeIDs()
	if err != nil || ids == nil || ls.Mapper.Next == nil || *ids != *ls.Mapper.Next {
		t.Errorf("NodeIDs = %v, %v; loader %v", ids, err, ls.Mapper.Next)
	}
	defs, err := src.IndexDefs()
	if got, ok := defs.(IndexDefsReadback); err != nil || !ok || !slices.Equal(got.Specs, ls.IndexDefs.Specs) || len(got.Specs) != 1 {
		t.Errorf("IndexDefs = %+v, %v; loader %+v", defs, err, ls.IndexDefs)
	}
	cons, err := src.Constraints()
	if got, ok := cons.(ConstraintsReadback); err != nil || !ok || !slices.Equal(got.Specs, ls.Constraints.Specs) || len(got.Specs) != 1 {
		t.Errorf("Constraints = %+v, %v; loader %+v", cons, err, ls.Constraints)
	}

	sink := &scPropertySink{}
	n, err := src.StreamProperties(sink)
	if err != nil {
		t.Fatal(err)
	}
	want := len(ls.Properties.NodeProperties) + len(ls.Properties.EdgeProperties)
	if n != want || sink.records != n || sink.flushes != 1 || n == 0 {
		t.Errorf("StreamProperties = %d (sink got %d, %d flushes), loader holds %d records", n, sink.records, sink.flushes, want)
	}
	if n2, err := src.StreamProperties(nil); err != nil || n2 != n {
		t.Errorf("StreamProperties(nil) = %d, %v; want %d", n2, err, n)
	}
	hs := &scEdgeHandleSink{}
	if err := src.StreamEdgeHandles(hs); err != nil {
		t.Fatal(err)
	}
	if hs.records != len(ls.EdgeHandles.Records) || hs.records == 0 || hs.flushes != 1 {
		t.Errorf("StreamEdgeHandles fed %d records (%d flushes), loader holds %d", hs.records, hs.flushes, len(ls.EdgeHandles.Records))
	}
	if err := src.StreamEdgeHandles(nil); err != nil {
		t.Errorf("StreamEdgeHandles(nil) = %v", err)
	}

	// A damaged properties.bin / edgehandles.bin fails with ErrCorrupted.
	for _, name := range []string{PropertiesFile, EdgeHandlesFile} {
		bad := m.clone()
		b := slices.Clone(bad.get(filepath.Join(scDir, name)))
		b[len(b)/2] ^= 0xFF
		scSetComponent(t, bad, name, b, false)
		s := scOpen(t, bad)
		var err error
		if name == PropertiesFile {
			_, err = s.StreamProperties(&scPropertySink{})
		} else {
			err = s.StreamEdgeHandles(&scEdgeHandleSink{})
		}
		if !errors.Is(err, ErrCorrupted) {
			t.Errorf("%s damaged: err = %v, want ErrCorrupted", name, err)
		}
	}
	if n := m.open.Load(); n != 0 {
		t.Errorf("%d file handles left open", n)
	}
}

type scPropertySink struct{ records, flushes int }

func (s *scPropertySink) NodeProperty(graph.NodeID, string, lpg.PropertyValue) error {
	s.records++
	return nil
}
func (s *scPropertySink) EdgeProperty(graph.NodeID, graph.NodeID, string, lpg.PropertyValue) {
	s.records++
}
func (s *scPropertySink) Flush() { s.flushes++ }

type scEdgeHandleSink struct{ records, flushes int }

func (s *scEdgeHandleSink) EdgeHandle(graph.NodeID, graph.NodeID, uint64, []string, []lpgrestore.EdgeHandleProperty[lpg.PropertyValue]) error {
	s.records++
	return nil
}
func (s *scEdgeHandleSink) Flush() error { s.flushes++; return nil }

// TestStreamComponents_Registration pins that importing store/snapshot
// registers the opener (the blank-import contract of rmp #3463: the migration
// tool links this package and calls snapstream.Open) and that the overflow-slot
// marker snapstream declares is snapshot's.
func TestStreamComponents_Registration(t *testing.T) {
	t.Parallel()
	dir := scGraphFixture(t)
	src, err := snapstream.Open(dir)
	if err != nil {
		t.Fatalf("snapstream.Open on the OS backend: %v", err)
	}
	if !src.Has(CSRFile) {
		t.Fatal("opened source lists no csr.bin")
	}
	if _, _, err := scCSRStream(src, 16); err != nil {
		t.Fatalf("OS-backend CSR stream: %v", err)
	}
	if snapstream.EdgeLabelSlotOverflow != EdgeLabelSlotOverflow {
		t.Errorf("snapstream.EdgeLabelSlotOverflow = %#x, snapshot's %#x", snapstream.EdgeLabelSlotOverflow, EdgeLabelSlotOverflow)
	}
	defer func() {
		if r := recover(); r == nil {
			t.Error("a second registration did not panic")
		}
	}()
	snapstream.Register(func(any, string) (snapstream.Source, error) { return nil, nil })
}

// TestStreamComponents_AbsentComponents pins the empty-component contract: a
// component absent from the manifest streams io.EOF at once, and csr.bin's
// absence fails the open with ErrCorrupted.
func TestStreamComponents_AbsentComponents(t *testing.T) {
	t.Parallel()
	m := scRawSnapshot(t, map[string][]byte{CSRFile: scTinyCSR()})
	src := scOpen(t, m)
	if _, recs, err := scMapperStream(src, 4); err != nil || len(recs) != 0 {
		t.Errorf("absent mapper: %v, %v", recs, err)
	}
	if got, err := scLabelsStream(src, 4, false); err != nil || len(got.nodes)+len(got.edges) != 0 {
		t.Errorf("absent labels: %+v, %v", got, err)
	}
	if _, ids, err := scTombstonesStream(src, 4); err != nil || len(ids) != 0 {
		t.Errorf("absent tombstones: %v, %v", ids, err)
	}
	if ids, err := src.NodeIDs(); ids != nil || err != nil {
		t.Errorf("absent nodeids: %v, %v", ids, err)
	}
	if d, err := src.IndexDefs(); err != nil || len(d.(IndexDefsReadback).Specs) != 0 {
		t.Errorf("absent indexdefs: %v, %v", d, err)
	}
	if c, err := src.Constraints(); err != nil || len(c.(ConstraintsReadback).Specs) != 0 {
		t.Errorf("absent constraints: %v, %v", c, err)
	}
	if n, err := src.StreamProperties(&scPropertySink{}); n != 0 || err != nil {
		t.Errorf("absent properties: %d, %v", n, err)
	}
	if err := src.StreamEdgeHandles(nil); err != nil {
		t.Errorf("absent edge handles: %v", err)
	}

	noCSR := scRawSnapshot(t, map[string][]byte{TombstonesFile: mustTombstones(t, nil)})
	if _, err := snapstream.OpenFS(noCSR, scDir); !errors.Is(err, ErrCorrupted) {
		t.Errorf("snapshot without csr.bin: err = %v, want ErrCorrupted", err)
	}
	// A component listed in the manifest but missing on disk is an open error.
	gone := m.clone()
	_ = gone.Remove(filepath.Join(scDir, CSRFile))
	if _, err := scOpen(t, gone).CSR(); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing csr.bin: err = %v, want fs.ErrNotExist", err)
	}
	if n := m.open.Load() + gone.open.Load(); n != 0 {
		t.Errorf("%d file handles left open", n)
	}
}

func mustTombstones(t testing.TB, ids []graph.NodeID) []byte {
	t.Helper()
	var b bytes.Buffer
	if _, _, err := WriteTombstonesFrom(&b, ids); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// TestStreamComponents_ArenaBatchCap pins the per-batch arena bound: once the
// variable-length bytes of a batch pass streamArenaCap the batch ends early,
// at least one record is always returned, and the returned bytes stay intact
// across the arena's growth.
func TestStreamComponents_ArenaBatchCap(t *testing.T) {
	t.Parallel()
	big := func(seed byte) []byte {
		b := make([]byte, 600<<10)
		for i := range b {
			b[i] = seed + byte(i%251)
		}
		return b
	}
	keys := [][]byte{big(1), big(2), big(3), []byte("k")}
	weights := [][]byte{big(4), big(5), {9}, big(6)}
	m := scRawSnapshot(t, map[string][]byte{
		CSRFile:    scRawCSR([]uint64{0, 4}, []uint64{0, 0, 0, 0}, weightSizeCodec, weights, []uint64{1, 2, 3, 4}),
		MapperFile: scRawMapper(mapperFormatVersionCodec, []uint64{0, 1, 2, 3}, keys),
	})
	src := scOpen(t, m)

	mr, err := src.Mapper()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mr.Close() }()
	recs := make([]snapstream.MapperRecord, 16)
	var sizes []int
	var got [][]byte
	for {
		n, err := mr.Read(recs)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, n)
		for _, r := range recs[:n] {
			got = append(got, bytes.Clone(r.Key))
		}
	}
	if !slices.Equal(sizes, []int{2, 2}) || !slices.EqualFunc(got, keys, bytes.Equal) {
		t.Errorf("mapper batches %v; keys intact %v", sizes, slices.EqualFunc(got, keys, bytes.Equal))
	}

	cr, err := src.CSR()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cr.Close() }()
	edges := make([]snapstream.CSREdge, 16)
	sizes, got = nil, nil
	for {
		n, err := cr.Read(edges)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, n)
		for _, e := range edges[:n] {
			got = append(got, bytes.Clone(e.Weight))
		}
	}
	if !slices.Equal(sizes, []int{2, 2}) || !slices.EqualFunc(got, weights, bytes.Equal) {
		t.Errorf("csr batches %v; weights intact %v", sizes, slices.EqualFunc(got, weights, bytes.Equal))
	}
}

// TestStreamComponents_CloseAndStickyErrors pins the reader lifecycle: Read
// after Close fails without panicking, Close is idempotent, an error is
// returned again by every later Read, and a zero-length batch reads nothing.
func TestStreamComponents_CloseAndStickyErrors(t *testing.T) {
	t.Parallel()
	m := scLoadDir(t, scGraphFixture(t))
	src := scOpen(t, m)

	cr, err := src.CSR()
	if err != nil {
		t.Fatal(err)
	}
	if n, err := cr.Read(nil); n != 0 || err != nil {
		t.Errorf("CSR Read(nil) = %d, %v", n, err)
	}
	if err := cr.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cr.Close(); err != nil {
		t.Errorf("second Close = %v", err)
	}
	if _, err := cr.Read(make([]snapstream.CSREdge, 4)); err == nil || errors.Is(err, io.EOF) {
		t.Errorf("CSR Read after Close = %v, want a non-EOF error", err)
	}

	mr, err := src.Mapper()
	if err != nil {
		t.Fatal(err)
	}
	_ = mr.Close()
	if _, err := mr.Read(make([]snapstream.MapperRecord, 4)); err == nil || errors.Is(err, io.EOF) {
		t.Errorf("mapper Read after Close = %v", err)
	}
	lr, err := src.Labels()
	if err != nil {
		t.Fatal(err)
	}
	_ = lr.Close()
	if _, err := lr.ReadEdges(make([]snapstream.EdgeLabel, 4)); err == nil || errors.Is(err, io.EOF) {
		t.Errorf("labels ReadEdges after Close = %v", err)
	}
	tr, err := src.Tombstones()
	if err != nil {
		t.Fatal(err)
	}
	_ = tr.Close()
	if _, err := tr.Read(make([]graph.NodeID, 4)); err == nil || errors.Is(err, io.EOF) {
		t.Errorf("tombstones Read after Close = %v", err)
	}

	// Sticky corruption: a damaged tombstone id region fails every later Read.
	bad := m.clone()
	b := slices.Clone(bad.get(filepath.Join(scDir, TombstonesFile)))
	b[len(b)-1] ^= 0xFF
	scSetComponent(t, bad, TombstonesFile, b, false)
	tr, err = scOpen(t, bad).Tombstones()
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]graph.NodeID, 1)
	var first error
	for range 64 {
		if _, err := tr.Read(buf); err != nil {
			first = err
			break
		}
	}
	if !errors.Is(first, ErrCorrupted) {
		t.Fatalf("damaged tombstones ended with %v", first)
	}
	if _, again := tr.Read(buf); !errors.Is(again, first) {
		t.Errorf("Read after failure = %v, want the same error %v", again, first)
	}
	_ = tr.Close()
	if n := m.open.Load() + bad.open.Load(); n != 0 {
		t.Errorf("%d file handles left open", n)
	}
}

// TestStreamComponents_LabelsSkipNodes pins that ReadEdges called first skips
// the node section and still verifies the checksum.
func TestStreamComponents_LabelsSkipNodes(t *testing.T) {
	t.Parallel()
	m := scLoadDir(t, scGraphFixture(t))
	e := findEntry(scManifest(t, m).Files, LabelsFile)
	rb, err := readVerifiedLabels(m, filepath.Join(scDir, LabelsFile), e.CRC32C, e.Size)
	if err != nil {
		t.Fatal(err)
	}
	got, err := scLabelsStream(scOpen(t, m), 5, true)
	if err != nil {
		t.Fatal(err)
	}
	if d := scLabelsEqual(&rb, &got, false); d != "" || len(got.edges) == 0 {
		t.Fatalf("%s (edges %d)", d, len(got.edges))
	}
	// A damaged node record is found by the skip.
	bad := m.clone()
	b := slices.Clone(bad.get(filepath.Join(scDir, LabelsFile)))
	nodeSection := len(b) - 8 - len(rb.EdgeLabels)*24 - 1 // last byte of the node section
	b[nodeSection] ^= 0x01
	scSetComponent(t, bad, LabelsFile, b, false)
	if _, err := scLabelsStream(scOpen(t, bad), 5, true); !errors.Is(err, ErrCorrupted) {
		t.Errorf("damaged node record skipped by ReadEdges: err = %v", err)
	}
}

// TestStreamComponents_ConcurrentSource pins the Source's concurrency contract:
// readers opened from one Source by several goroutines stream independently.
func TestStreamComponents_ConcurrentSource(t *testing.T) {
	t.Parallel()
	m := scLoadDir(t, scGraphFixture(t))
	src := scOpen(t, m)
	_, want, err := scCSRStream(src, 7)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := range 8 {
		wg.Go(func() {
			_, got, err := scCSRStream(src, 1+g)
			if err == nil && !scCSREqual(got, want) {
				err = errors.New("records differ")
			}
			if err == nil {
				_, _, err = scMapperStream(src, 1+g)
			}
			if err == nil {
				_, err = scLabelsStream(src, 1+g, g%2 == 0)
			}
			if err == nil {
				_, _, err = scTombstonesStream(src, 1+g)
			}
			if err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// ---- corruption --------------------------------------------------------------

// scCorruptionFixtures returns, per component, the snapshots whose component
// is damaged byte by byte.
func scCorruptionFixtures(t *testing.T) map[string]*scMemFS {
	t.Helper()
	return map[string]*scMemFS{
		"full":     scLoadDir(t, scGraphFixture(t)),
		"codec":    scLoadDir(t, scCodecWeightFixture(t)),
		"nocodecw": scLoadDir(t, scWeightlessCodecFixture(t)),
		"gaps":     scGapsFixture(t),
		"codecgap": scCodecGapsFixture(t),
	}
}

// TestStreamComponents_FlippedByteIsCorrupted flips every byte of every
// component, one at a time, behind the manifest's unchanged checksum. Each
// stream must end in ErrCorrupted, never io.EOF, and a failure surfaced by a
// Read (after the open) must report the checksum mismatch first.
func TestStreamComponents_FlippedByteIsCorrupted(t *testing.T) {
	t.Parallel()
	for fname, base := range scCorruptionFixtures(t) {
		src := scOpen(t, base)
		for _, comp := range []string{CSRFile, MapperFile, LabelsFile, TombstonesFile} {
			if !src.Has(comp) {
				continue
			}
			t.Run(fname+"/"+comp, func(t *testing.T) {
				t.Parallel()
				orig := base.get(filepath.Join(scDir, comp))
				for i := range orig {
					m := base.clone()
					b := slices.Clone(orig)
					b[i] ^= 0xFF
					scSetComponent(t, m, comp, b, false)
					openErr, readErr := scStreamOutcome(t, m, comp)
					switch {
					case openErr != nil:
						if !errors.Is(openErr, ErrCorrupted) {
							t.Fatalf("byte %d: open error %v does not wrap ErrCorrupted", i, openErr)
						}
						if !strings.Contains(openErr.Error(), "crc32c=") {
							t.Fatalf("byte %d: open error %v does not report the checksum mismatch", i, openErr)
						}
					case readErr == nil:
						t.Fatalf("byte %d of %d flipped: stream ended in io.EOF", i, len(orig))
					case !errors.Is(readErr, ErrCorrupted):
						t.Fatalf("byte %d: read error %v does not wrap ErrCorrupted", i, readErr)
					case !strings.Contains(readErr.Error(), "crc32c="):
						t.Fatalf("byte %d: read error %v does not report the checksum mismatch first", i, readErr)
					}
					if n := m.open.Load(); n != 0 {
						t.Fatalf("byte %d: %d file handles left open", i, n)
					}
				}
			})
		}
	}
}

// TestStreamComponents_CSROpenFailureReportsChecksumFirst is the regression
// test of rmp #3500 NOTE 5084 (coordinator decision: option b). A byte flipped
// in the csr.bin header region fails the open, and that failure must report
// the checksum mismatch first, as every Read failure does. With a manifest
// rewritten to match the damaged bytes, the same open fails on the decode
// error alone.
func TestStreamComponents_CSROpenFailureReportsChecksumFirst(t *testing.T) {
	t.Parallel()
	base := scLoadDir(t, scGraphFixture(t))
	orig := base.get(filepath.Join(scDir, CSRFile))
	nE := binary.LittleEndian.Uint64(orig[8:16])
	cases := []struct {
		name string
		off  int
		want string
	}{
		{"vertex count", 7, "implausible vertex/edge count"},
		{"edge count", 15, "implausible vertex/edge count"},
		{"weight width", 17, "unknown CSR weight width"},
		{"handle-block flag", len(orig) - 1 - 8*int(nE), "bad handle-block flag"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, consistent := range []bool{false, true} {
				m := base.clone()
				b := slices.Clone(orig)
				b[tc.off] ^= 0x5A
				scSetComponent(t, m, CSRFile, b, consistent)
				_, err := scOpen(t, m).CSR()
				if !errors.Is(err, ErrCorrupted) || !errors.Is(err, ErrCSRCorrupted) || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("consistent=%v: open error %v, want ErrCorrupted and ErrCSRCorrupted naming %q", consistent, err, tc.want)
				}
				if got := strings.Contains(err.Error(), "crc32c="); got == consistent {
					t.Fatalf("consistent=%v: checksum mismatch reported = %v: %v", consistent, got, err)
				}
				if !consistent && strings.Index(err.Error(), "crc32c=") > strings.Index(err.Error(), tc.want) {
					t.Fatalf("checksum mismatch not reported first: %v", err)
				}
				if n := m.open.Load(); n != 0 {
					t.Fatalf("%d file handles left open", n)
				}
			}
		})
	}
}

// scStreamOutcome opens and drains component comp, separating an open error
// from the error that ended the stream (nil for io.EOF).
func scStreamOutcome(t testing.TB, m *scMemFS, comp string) (openErr, readErr error) {
	t.Helper()
	src := scOpen(t, m)
	var r interface{ Close() error }
	var drain func() error
	switch comp {
	case CSRFile:
		cr, err := src.CSR()
		if err != nil {
			return err, nil
		}
		buf := make([]snapstream.CSREdge, 3)
		r, drain = cr, func() error { _, err := cr.Read(buf); return err }
	case MapperFile:
		mr, err := src.Mapper()
		if err != nil {
			return err, nil
		}
		buf := make([]snapstream.MapperRecord, 3)
		r, drain = mr, func() error { _, err := mr.Read(buf); return err }
	case LabelsFile:
		lr, err := src.Labels()
		if err != nil {
			return err, nil
		}
		nb, eb := make([]snapstream.NodeLabel, 3), make([]snapstream.EdgeLabel, 3)
		nodesDone := false
		r, drain = lr, func() error {
			if !nodesDone {
				_, err := lr.ReadNodes(nb)
				if errors.Is(err, io.EOF) {
					nodesDone = true
					return nil
				}
				return err
			}
			_, err := lr.ReadEdges(eb)
			return err
		}
	case TombstonesFile:
		tr, err := src.Tombstones()
		if err != nil {
			return err, nil
		}
		buf := make([]graph.NodeID, 3)
		r, drain = tr, func() error { _, err := tr.Read(buf); return err }
	}
	defer func() { _ = r.Close() }()
	for range scMaxReads {
		if err := drain(); err != nil {
			if errors.Is(err, io.EOF) {
				return nil, nil
			}
			return nil, err
		}
	}
	t.Fatalf("%s stream did not end", comp)
	return nil, nil
}

// TestStreamComponents_TruncatedIsCorrupted truncates every component at every
// length behind the manifest's unchanged size and checksum: the stream must
// fail with ErrCorrupted.
func TestStreamComponents_TruncatedIsCorrupted(t *testing.T) {
	t.Parallel()
	for fname, base := range scCorruptionFixtures(t) {
		src := scOpen(t, base)
		for _, comp := range []string{CSRFile, MapperFile, LabelsFile, TombstonesFile} {
			if !src.Has(comp) {
				continue
			}
			t.Run(fname+"/"+comp, func(t *testing.T) {
				t.Parallel()
				orig := base.get(filepath.Join(scDir, comp))
				for l := range len(orig) {
					m := base.clone()
					scSetComponent(t, m, comp, slices.Clone(orig[:l]), false)
					openErr, readErr := scStreamOutcome(t, m, comp)
					err := openErr
					if err == nil {
						err = readErr
					}
					if !errors.Is(err, ErrCorrupted) {
						t.Fatalf("truncated to %d of %d bytes: err = %v, want ErrCorrupted", l, len(orig), err)
					}
				}
			})
		}
	}
}

// TestStreamComponents_CRCValidMutationParity is the structural differential:
// every single-byte mutation and every truncation of every component, behind a
// manifest rewritten to match it (so the decoder, not the checksum, decides),
// must be accepted by the stream exactly when the whole reader accepts it, with
// equal records.
func TestStreamComponents_CRCValidMutationParity(t *testing.T) {
	t.Parallel()
	for fname, base := range scCorruptionFixtures(t) {
		src := scOpen(t, base)
		for _, comp := range []string{CSRFile, MapperFile, LabelsFile, TombstonesFile} {
			if !src.Has(comp) {
				continue
			}
			t.Run(fname+"/"+comp, func(t *testing.T) {
				t.Parallel()
				orig := base.get(filepath.Join(scDir, comp))
				try := func(desc string, b []byte) {
					m := base.clone()
					scSetComponent(t, m, comp, b, true)
					if d, _ := scCompare(t, m, comp, 4); d != "" {
						t.Fatalf("%s: %s", desc, d)
					}
				}
				for i := range orig {
					for _, mask := range []byte{0x01, 0x80, 0xFF} {
						b := slices.Clone(orig)
						b[i] ^= mask
						try(fmt.Sprintf("byte %d ^ %#x", i, mask), b)
					}
				}
				for l := range len(orig) {
					try(fmt.Sprintf("truncated to %d", l), slices.Clone(orig[:l]))
				}
				try("trailing byte", append(slices.Clone(orig), 0))
			})
		}
	}
}

// TestStreamComponents_HostileCountsDoNotAllocate pins that a declared count or
// length far beyond the file is rejected before any allocation sized by it.
//
// Not parallel: allocation is measured process-wide, so the test runs before
// the package's parallel tests are released.
func TestStreamComponents_HostileCountsDoNotAllocate(t *testing.T) {
	u64 := func(b []byte, v uint64) []byte { return binary.LittleEndian.AppendUint64(b, v) }
	u32 := func(b []byte, v uint32) []byte { return binary.LittleEndian.AppendUint32(b, v) }
	csrHdr := func(nV, nE uint64, hasW, ws byte) []byte {
		return append(u64(u64(nil, nV), nE), hasW, ws)
	}
	mapperHdr := u64(binary.LittleEndian.AppendUint16(u32(nil, mapperMagic), mapperFormatVersionCodec), 1)
	cases := map[string]map[string][]byte{
		"csr-vertices":    {CSRFile: csrHdr(1<<34, 0, 0, 0)},
		"csr-edges":       {CSRFile: csrHdr(2, 1<<34, 0, 0)},
		"csr-codec-total": {CSRFile: u64(u64(u64(u64(u64(csrHdr(2, 1, 1, weightSizeCodec), 0), 1), 0), 0), 1<<40)},
		"mapper-pairs": {CSRFile: scTinyCSR(),
			MapperFile: u64(binary.LittleEndian.AppendUint16(u32(nil, mapperMagic), mapperFormatVersionCodec), 1<<40)},
		"mapper-keylen": {CSRFile: scTinyCSR(), MapperFile: u32(u64(slices.Clone(mapperHdr), 0), 1<<30)},
		"labels-strings": {CSRFile: scTinyCSR(),
			LabelsFile: u64(u32(u32(nil, labelsMagic), labelsFormatVersion), 1<<30)},
		"labels-strlen": {CSRFile: scTinyCSR(),
			LabelsFile: u32(u64(u32(u32(nil, labelsMagic), labelsFormatVersion), 1), 1<<20)},
		"tombstones-count": {CSRFile: scTinyCSR(),
			TombstonesFile: u64(u32(u32(nil, tombstonesMagic), tombstonesFormatVersion), 1<<40)},
	}
	for name, comps := range cases {
		t.Run(name, func(t *testing.T) {
			m := scRawSnapshot(t, comps)
			var comp string
			for c := range comps {
				if c != CSRFile || len(comps) == 1 {
					comp = c
				}
			}
			var before, after runtimeMem
			before.read()
			openErr, readErr := scStreamOutcome(t, m, comp)
			after.read()
			err := openErr
			if err == nil {
				err = readErr
			}
			if !errors.Is(err, ErrCorrupted) {
				t.Fatalf("hostile %s accepted: %v", name, err)
			}
			if d := after.total - before.total; d > 1<<20 {
				t.Errorf("hostile %s allocated %d bytes", name, d)
			}
		})
	}
}
