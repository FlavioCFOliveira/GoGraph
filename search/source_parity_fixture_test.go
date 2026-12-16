package search_test

// source_parity_fixture_test.go — the stores and reference CSRs of the
// cursor-versus-CSR parity tests (sprint 382 task 3485).
//
// A fixture loads an internal/shapegen shape into a paged store, augmented
// with what the paged engine treats specially: several relationship types,
// self-loops, parallel relationships, relationships deleted in a later
// transaction, and (for the star shapes) a node whose adjacency of one type
// exceeds the dense threshold T(t) (record.Threshold: 255 entries of 16 bytes,
// 170 of 24). It keeps a model of the live relationships and builds from that
// model, never from the store, the reference CSRs the store is compared with:
//
//   - kernel order: each node's arcs in the order store/kernel's traversal
//     cursor documents (type token ascending, OUT then LOOP for out-arcs, LOOP
//     then IN for in-arcs, neighbour id, relationship id). A *csr.CSR entry
//     point over it must return exactly what the *Source entry point returns
//     over a CursorSource, tie-breaks and visit order included;
//   - CSR order: runs ordered by (destination, relationship id), the
//     invariant of graph/csr/storecsr. storecsr.Build must reproduce it array
//     for array, and the order-independent results (reach, depths, distances,
//     costs, components) must agree with the kernel-order results.

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"

	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// fixedInt64Codec is an 8-byte little-endian int64 weight codec. It declares
// a fixed width, so a store created with it copies weights into adjacency
// entries (D18), which no production codec does: the varint
// txn.NewInt64WeightCodec keeps them in the relationship record only.
type fixedInt64Codec struct{}

func (fixedInt64Codec) Encode(buf []byte, w int64) ([]byte, error) {
	return binary.LittleEndian.AppendUint64(buf, uint64(w)), nil
}

func (fixedInt64Codec) Decode(buf []byte) (int64, []byte, error) {
	if len(buf) < 8 {
		return 0, nil, errors.New("fixedInt64Codec: short buffer")
	}
	return int64(binary.LittleEndian.Uint64(buf)), buf[8:], nil
}

func (fixedInt64Codec) FixedWidth() int { return 8 }

var _ record.FixedWidther = fixedInt64Codec{}

// parityTB is what the fixture and the parity checks need of a test: a
// *testing.T or a *rapid.T.
type parityTB interface {
	rapid.TB
	Cleanup(func())
}

// weightMode selects where the store keeps relationship weights.
type weightMode struct {
	name  string
	codec txn.WeightCodec[int64]
	copy  record.WeightCopy
}

// weightModes are the two D18 weight paths a CursorSource reads.
var weightModes = []weightMode{
	{name: "record", codec: txn.NewInt64WeightCodec(), copy: record.WeightCopyOff},
	{name: "copy", codec: fixedInt64Codec{}, copy: record.WeightCopyOn},
}

// paritySpec describes one fixture.
type paritySpec struct {
	name  string
	shape shapegen.Shape[int, int64]
	seed  uint64
	// types is the number of relationship types (1..3).
	types int
	// loops adds a self-loop to every loops-th node (0: none).
	loops int
	// parallel duplicates every parallel-th relationship (0: none).
	parallel int
	// deletes deletes every deletes-th relationship in a second
	// transaction (0: none).
	deletes int
	// minW and maxW bound the drawn weights (inclusive).
	minW, maxW int64
	// dense is the out- or in-degree of one type some node must exceed for
	// the fixture to prove the dense path (0: no requirement).
	dense int
	// n and edges replace shape when shape is nil: n nodes and the arcs
	// between their indexes (property-based tests draw them).
	n     int
	edges [][2]int
}

// paritySpecs are the shapes every parity test runs over.
func paritySpecs() []paritySpec {
	return []paritySpec{
		{name: "erdos-renyi", shape: shapegen.ErdosRenyiNM(40, 160, 7), seed: 1, types: 3, loops: 7, parallel: 5, deletes: 6, minW: 0, maxW: 9},
		{name: "grid", shape: shapegen.Grid(6, 6, false), seed: 2, types: 2, loops: 5, parallel: 4, deletes: 9, minW: 1, maxW: 5},
		{name: "barabasi-albert", shape: shapegen.BarabasiAlbert(50, 3, 11), seed: 3, types: 3, loops: 11, parallel: 7, deletes: 5, minW: 0, maxW: 4},
		{name: "cycle", shape: shapegen.Cycle(20, true), seed: 4, types: 1, loops: 3, parallel: 2, deletes: 0, minW: 1, maxW: 3},
		{name: "parallel-digon", shape: shapegen.ParallelDigon(6), seed: 5, types: 2, loops: 0, parallel: 1, deletes: 4, minW: 0, maxW: 6},
		{name: "self-loops", shape: shapegen.UniversalSelfLoops(8, true), seed: 6, types: 2, loops: 1, parallel: 3, deletes: 5, minW: 0, maxW: 3},
		{name: "star-out-dense", shape: shapegen.Star(400, true), seed: 7, types: 1, loops: 50, parallel: 9, deletes: 8, minW: 1, maxW: 9, dense: 300},
		{name: "star-in-dense", shape: shapegen.Star(400, false), seed: 8, types: 1, loops: 0, parallel: 13, deletes: 7, minW: 1, maxW: 9, dense: 300},
		{name: "grid-symmetric", shape: shapegen.Grid(5, 5, true), seed: 10, types: 1, loops: 4, minW: 1, maxW: 1},
		{name: "path", shape: shapegen.Path(25), seed: 9, types: 2, loops: 0, parallel: 6, deletes: 0, minW: 0, maxW: 2},
	}
}

// signedSpecs are the fixtures with negative weights (Bellman-Ford): an
// acyclic one and one with a negative cycle.
func signedSpecs() []paritySpec {
	return []paritySpec{
		{name: "dag-signed", shape: shapegen.TransitiveTournament(14), seed: 21, types: 2, parallel: 4, deletes: 6, minW: -4, maxW: 9},
		{name: "negative-cycle", shape: shapegen.Cycle(9, true), seed: 22, types: 1, parallel: 3, minW: -3, maxW: -1},
	}
}

// parityArc is one live relationship of the model; from and to are store
// node ids.
type parityArc struct {
	from, to graph.NodeID
	typ      uint32 // relationship type token id
	w        int64
	rel      uint64
}

// parityFixture is a loaded store, its pinned snapshot and the model of its
// live relationships.
type parityFixture struct {
	spec    paritySpec
	g       *paged.Graph[int, int64]
	snap    mvcc.Snapshot
	kernel  *kernel.Kernel
	nodes   []graph.NodeID // store ids, ascending
	maxID   graph.NodeID   // largest store id + 1
	arcs    []parityArc    // live relationships
	typeIDs []uint32       // token id of each type index
}

// newParityFixture loads spec into a fresh in-memory paged store (its files
// live under TMPDIR, the RAM drive in the task's runs) in weight mode wm, and
// pins a read snapshot; both are released with t.
func newParityFixture(t parityTB, spec *paritySpec, wm weightMode) *parityFixture {
	t.Helper()
	ctx := context.Background()
	n, edgeList := spec.n, spec.edges
	if spec.shape != nil {
		sg, err := spec.shape.Build(shapeCfg())
		if err != nil {
			t.Fatalf("%s: shape: %v", spec.name, err)
		}
		n, edgeList = shapeEdges(t, spec.name, sg)
	}
	bySrc := make([][]int, n)
	for _, e := range edgeList {
		bySrc[e[0]] = append(bySrc[e[0]], e[1])
	}
	type rawArc struct {
		from, to int
		typ      int
		w        int64
	}
	r := rand.New(rand.NewPCG(spec.seed, 0x3485)) //nolint:gosec // deterministic test RNG: fixtures must be reproducible
	draw := func() int64 { return spec.minW + r.Int64N(spec.maxW-spec.minW+1) }
	var raw []rawArc
	for u := range n {
		for _, v := range bySrc[u] {
			raw = append(raw, rawArc{from: u, to: v, typ: r.IntN(spec.types), w: draw()})
			if spec.parallel > 0 && len(raw)%spec.parallel == 0 {
				raw = append(raw, rawArc{from: u, to: v, typ: r.IntN(spec.types), w: draw()})
			}
		}
		if spec.loops > 0 && u%spec.loops == 0 {
			w := draw()
			if w < 0 && spec.name != "negative-cycle" {
				w = -w // a negative self-loop is a negative cycle
			}
			raw = append(raw, rawArc{from: u, to: u, typ: r.IntN(spec.types), w: w})
		}
	}

	g, err := paged.OpenInMemory(ctx, paged.Config[int, int64]{Codec: txn.NewIntCodec(), WeightCodec: wm.codec},
		&paged.Options{PageCacheBytes: 4 << 20, WeightCopy: wm.copy})
	if err != nil {
		t.Fatalf("%s: OpenInMemory: %v", spec.name, err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("%s: Close: %v", spec.name, err)
		}
	})
	ids := make([]uint64, n)
	rels := make([]uint64, len(raw))
	err = g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		for u := range ids {
			tx.NextStatement()
			id, err := tx.CreateNode(ctx, nil, nil)
			if err != nil {
				return err
			}
			ids[u] = id
		}
		for i, a := range raw {
			tx.NextStatement() // one write of a record per statement (FINDING on task 3503)
			id, err := tx.CreateRel(ctx, ids[a.from], ids[a.to], typeName(a.typ), a.w, nil)
			if err != nil {
				return err
			}
			rels[i] = id
		}
		return nil
	})
	if err != nil {
		t.Fatalf("%s: load: %v", spec.name, err)
	}
	deleted := make([]bool, len(raw))
	if spec.deletes > 0 {
		err = g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			for i := range raw {
				deleted[i] = i%spec.deletes == spec.deletes-1
				if !deleted[i] {
					continue
				}
				tx.NextStatement()
				if err := tx.DeleteRel(ctx, rels[i]); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("%s: delete: %v", spec.name, err)
		}
	}

	f := &parityFixture{spec: *spec, g: g, kernel: g.Kernel()}
	if got, want := f.kernel.WeightCopy(), wm.copy == record.WeightCopyOn; got != want {
		t.Fatalf("%s/%s: kernel WeightCopy = %t, want %t", spec.name, wm.name, got, want)
	}
	for k := range spec.types {
		// Kernel cursors and storecsr filters take record token ids;
		// Graph.TokenIDs answers lpg ids (token id − 1).
		id, ok, err := g.Tokens().Lookup(ctx, record.TokenRelType, typeName(k))
		if err != nil {
			t.Fatalf("%s: RelType: %v", spec.name, err)
		}
		if !ok {
			// No relationship was given type k: an id no token holds, so a
			// filter on it selects nothing in the store and in the model.
			id = math.MaxUint32 - uint32(k)
		}
		f.typeIDs = append(f.typeIDs, id)
	}
	for _, id := range ids {
		f.nodes = append(f.nodes, graph.NodeID(id))
		f.maxID = max(f.maxID, graph.NodeID(id)+1)
	}
	slices.Sort(f.nodes)
	for i, a := range raw {
		if deleted[i] {
			continue
		}
		f.arcs = append(f.arcs, parityArc{
			from: graph.NodeID(ids[a.from]), to: graph.NodeID(ids[a.to]),
			typ: f.typeIDs[a.typ], w: a.w, rel: rels[i],
		})
	}
	if spec.dense > 0 && !f.hasDegreeAbove(spec.dense) {
		t.Fatalf("%s: no node has more than %d relationships of one type", spec.name, spec.dense)
	}
	s := g.BeginRead()
	t.Cleanup(func() { g.EndRead(s) })
	v, ok := g.PagedView(s).(*paged.ReadView[int, int64])
	if !ok {
		t.Fatalf("%s: PagedView is %T", spec.name, g.PagedView(s))
	}
	f.snap = v.PagedSnapshot()
	return f
}

func typeName(k int) string { return "T" + strconv.Itoa(k) }

// shapeCfg is the adjlist configuration shapes are built with; generators
// that fix directedness or multigraph mode override it.
func shapeCfg() adjlist.Config { return adjlist.Config{} }

// hasDegreeAbove reports whether some node has more than d live
// relationships of one type in one direction.
func (f *parityFixture) hasDegreeAbove(d int) bool {
	type key struct {
		node graph.NodeID
		typ  uint32
		in   bool
	}
	deg := make(map[key]int)
	for _, a := range f.arcs {
		deg[key{a.from, a.typ, false}]++
		deg[key{a.to, a.typ, true}]++
	}
	for _, n := range deg {
		if n > d {
			return true
		}
	}
	return false
}

// types returns the token ids of the type indexes sel (nil: every type).
func (f *parityFixture) types(sel []int) []uint32 {
	if sel == nil {
		return nil
	}
	out := make([]uint32, 0, len(sel))
	for _, k := range sel {
		out = append(out, f.typeIDs[k])
	}
	return out
}

// selected returns the live arcs whose type is in types (nil: all).
func (f *parityFixture) selected(types []uint32) []parityArc {
	if types == nil {
		return f.arcs
	}
	var out []parityArc
	for _, a := range f.arcs {
		if slices.Contains(types, a.typ) {
			out = append(out, a)
		}
	}
	return out
}

// decoder returns the weight decoder of the fixture's store.
func (f *parityFixture) decoder() storecsr.WeightDecoder[int64] {
	codec := f.g.WeightCodec()
	return func(b []byte) (int64, error) {
		w, _, err := codec.Decode(b)
		return w, err
	}
}

// storeSource returns the storecsr source of the fixture (weights decoded
// when weighted).
func (f *parityFixture) storeSource(weighted bool) storecsr.Source[int64] {
	src := storecsr.Source[int64]{Kernel: f.kernel, Snapshot: f.snap}
	if weighted {
		src.Decode = f.decoder()
	}
	return src
}

// cursorSource returns a CursorSource over the fixture's snapshot, closed
// with t.
func (f *parityFixture) cursorSource(t parityTB, weighted bool, types []uint32) *search.CursorSource[int64] {
	t.Helper()
	cfg := search.CursorConfig[int64]{Kernel: f.kernel, Snapshot: f.snap, Types: types}
	if weighted {
		cfg.Decode = f.decoder()
	}
	s, err := search.NewCursorSource(cfg)
	if err != nil {
		t.Fatalf("NewCursorSource: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

// kernelOut returns the live out-arcs of every node in kernel order: type,
// OUT before LOOP, neighbour, relationship id.
func kernelOut(arcs []parityArc) []parityArc {
	out := slices.Clone(arcs)
	slices.SortFunc(out, func(a, b parityArc) int {
		return cmp.Or(cmp.Compare(a.from, b.from), cmp.Compare(a.typ, b.typ),
			cmp.Compare(b2i(a.from == a.to), b2i(b.from == b.to)), cmp.Compare(a.to, b.to), cmp.Compare(a.rel, b.rel))
	})
	return out
}

// kernelIn returns the live in-arcs of every node, reversed (from is the
// node, to the other endpoint), in kernel order: type, LOOP before IN,
// neighbour, relationship id.
func kernelIn(arcs []parityArc) []parityArc {
	out := make([]parityArc, len(arcs))
	for i, a := range arcs {
		out[i] = parityArc{from: a.to, to: a.from, typ: a.typ, w: a.w, rel: a.rel}
	}
	slices.SortFunc(out, func(a, b parityArc) int {
		return cmp.Or(cmp.Compare(a.from, b.from), cmp.Compare(a.typ, b.typ),
			cmp.Compare(b2i(a.from != a.to), b2i(b.from != b.to)), cmp.Compare(a.to, b.to), cmp.Compare(a.rel, b.rel))
	})
	return out
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// csrArrays lays sorted arcs (grouped by from) out as CSR columns over ids
// [0, maxID).
func csrArrays(arcs []parityArc, maxID graph.NodeID, weighted bool) (vertices []uint64, edges []graph.NodeID, weights []int64, handles []uint64) {
	vertices = make([]uint64, maxID+1)
	for _, a := range arcs {
		vertices[a.from+1]++
	}
	for i := 1; i < len(vertices); i++ {
		vertices[i] += vertices[i-1]
	}
	edges = make([]graph.NodeID, len(arcs))
	handles = make([]uint64, len(arcs))
	if weighted && len(arcs) > 0 {
		weights = make([]int64, len(arcs))
	}
	for i, a := range arcs {
		edges[i], handles[i] = a.to, a.rel
		if weights != nil {
			weights[i] = a.w
		}
	}
	return vertices, edges, weights, handles
}

// kernelCSR returns the CSR whose runs are in kernel order, forward (out-arcs)
// and reverse (in-arcs), built from the model only.
func (f *parityFixture) kernelCSR(weighted bool, types []uint32) (fwd, rev *csr.CSR[int64]) {
	arcs := f.selected(types)
	v, e, w, _ := csrArrays(kernelOut(arcs), f.maxID, weighted)
	fwd = csr.FromArrays(v, e, w, uint64(len(f.nodes)), uint64(len(e)))
	v, e, w, _ = csrArrays(kernelIn(arcs), f.maxID, weighted)
	rev = csr.FromArrays(v, e, w, uint64(len(f.nodes)), uint64(len(e)))
	return fwd, rev
}

// canonicalCSR returns the CSR storecsr.Build must produce: runs ordered by
// (destination, relationship id), handles the relationship ids, built from
// the model only and charged to an unbounded account.
func (f *parityFixture) canonicalCSR(t parityTB, weighted bool, types []uint32) *csr.CSR[int64] {
	t.Helper()
	arcs := slices.Clone(f.selected(types))
	slices.SortFunc(arcs, func(a, b parityArc) int {
		return cmp.Or(cmp.Compare(a.from, b.from), cmp.Compare(a.to, b.to), cmp.Compare(a.rel, b.rel))
	})
	v, e, w, h := csrArrays(arcs, f.maxID, weighted)
	res, err := csr.NewReservation(parityAccount(t, 0))
	if err != nil {
		t.Fatal(err)
	}
	c, err := csr.FromRunsBudget(v, e, w, h, uint64(len(f.nodes)), res)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// parityAccount returns a memory account bounded by limit bytes (0:
// unbounded).
func parityAccount(t parityTB, limit int64) *memtrack.Account {
	t.Helper()
	b, err := memtrack.NewBudget(limit, 0)
	if err != nil {
		t.Fatal(err)
	}
	a, err := b.Account("parity")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// probeNodes returns a few deterministic node ids of the fixture: the
// first, the last, the middle and the busiest out-node, deduplicated.
func (f *parityFixture) probeNodes() []graph.NodeID {
	deg := make(map[graph.NodeID]int)
	for _, a := range f.arcs {
		deg[a.from]++
	}
	hub := f.nodes[0]
	for _, n := range f.nodes {
		if deg[n] > deg[hub] {
			hub = n
		}
	}
	out := []graph.NodeID{f.nodes[0], f.nodes[len(f.nodes)/2], f.nodes[len(f.nodes)-1], hub}
	slices.Sort(out)
	return slices.Compact(out)
}

// shapeEdges returns the node count of the shape graph sg and its relationships
// as index pairs, a node's index being its rank in ascending node-id order; it
// closes sg.
func shapeEdges(t parityTB, name string, sg *lpg.Graph[int, int64]) (int, [][2]int) {
	t.Helper()
	ctx := context.Background()
	defer func() {
		if err := sg.Close(); err != nil {
			t.Fatalf("%s: close shape: %v", name, err)
		}
	}()
	v, err := sg.View(ctx)
	if err != nil {
		t.Fatalf("%s: shape view: %v", name, err)
	}
	defer v.Close()
	idx := map[int]int{}
	for _, k := range v.Nodes(ctx) {
		idx[k] = len(idx)
	}
	var edges [][2]int
	for _, k := range v.Nodes(ctx) {
		for d := range v.Neighbours(ctx, k) {
			edges = append(edges, [2]int{idx[k], idx[d]})
		}
	}
	if err := v.Err(); err != nil {
		t.Fatalf("%s: shape read: %v", name, err)
	}
	return len(idx), edges
}
