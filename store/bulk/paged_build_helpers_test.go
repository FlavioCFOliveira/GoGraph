package bulk_test

// Helpers of the paged bulk builder tests (sprint 382 task 3501).
//
// The oracle of a bulk build is the same graph written through the
// transactional stack of the paged engine (paged.Tx over store.OpenPaged):
// both stores are opened and rendered canonically — tokens, schema, node and
// relationship records, adjacency in traversal order, the dense placement of
// every node's groups, token-index scans, property-index tree keys, user
// keys, counters, id high-waters and free ids — and the renderings must be
// equal.

import (
	"context"
	"encoding/hex"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// gNode is one node of a test graph. id is the preserved id (PreserveIDs).
type gNode struct {
	key    string
	labels []string
	props  []paged.Property
	id     uint64
}

// gRel is one relationship of a test graph: endpoints are node indexes.
type gRel struct {
	typ      string
	props    []paged.Property
	src, dst int
	w        int64
	id       uint64
}

// gGraph is a test graph with its schema.
type gGraph struct {
	nodes       []gNode
	rels        []gRel
	indexes     []bulk.IndexDef
	constraints []bulk.ConstraintDef
}

// weightKit converts a test weight into W and its codec.
type weightKit[W any] struct {
	codec txn.WeightCodec[W]
	of    func(int64) W
}

// pagedTestOptions returns the engine options of the tests' opens: a small
// page cache and no background checkpoint.
func pagedTestOptions() *paged.Options {
	return &paged.Options{
		PageCacheBytes:     8 << 20,
		CheckpointInterval: 1000 * time.Hour,
		CheckpointWALBytes: 1 << 40,
		Streams:            4,
	}
}

// openStore opens the paged store in dir.
func openStore[W any](ctx context.Context, dir string, k weightKit[W]) (*store.Opened[string, W], error) {
	return store.OpenPagedCtx(ctx, dir, store.Options[string, W]{
		Codec: txn.NewStringCodec(), WeightCodec: k.codec,
	}, pagedTestOptions())
}

// mustOpen opens dir and registers its close.
func mustOpen[W any](t *testing.T, dir string, k weightKit[W]) *store.Opened[string, W] {
	t.Helper()
	o, err := openStore(t.Context(), dir, k)
	if err != nil {
		t.Fatalf("open paged store %s: %v", dir, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = o.CloseCtx(ctx) // idempotent; a test that closes earlier reports its error
	})
	return o
}

// mustClose closes o and fails the test on error.
func mustClose[W any](t *testing.T, o *store.Opened[string, W]) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatalf("close paged store: %v", err)
	}
}

// weightEncoding returns the store weight encoding of k.
func weightEncoding[W any](t *testing.T, k weightKit[W]) pagefile.WeightEncoding {
	t.Helper()
	var enc record.WeightEncoder[W]
	if k.codec != nil {
		enc = k.codec
	}
	w, err := record.DetectWeightEncoding[W](enc, record.WeightCopyDefault)
	if err != nil {
		t.Fatalf("weight encoding: %v", err)
	}
	return w
}

// bulkProps converts paged properties.
func bulkProps(ps []paged.Property) []bulk.Property {
	out := make([]bulk.Property, len(ps))
	for i, p := range ps {
		out[i] = bulk.Property{Key: p.Key, Value: p.Value}
	}
	return out
}

// nodeID returns the id of node i: its preserved id or i+1.
func (g *gGraph) nodeID(i int, preserve bool) uint64 {
	if preserve {
		return g.nodes[i].id
	}
	return uint64(i) + 1
}

// bulkInput returns the bulk input of g.
func bulkInput[W any](g *gGraph, k weightKit[W], preserve bool) *bulk.Input {
	codec := txn.NewStringCodec()
	return &bulk.Input{
		Nodes: func(yield func(*bulk.Node, error) bool) {
			for i := range g.nodes {
				n := &g.nodes[i]
				key, err := codec.Encode(nil, n.key)
				if err != nil {
					yield(nil, err)
					return
				}
				if !yield(&bulk.Node{Key: key, Labels: n.labels, Props: bulkProps(n.props), ID: n.id}, nil) {
					return
				}
			}
		},
		Rels: func(yield func(*bulk.Rel, error) bool) {
			for i := range g.rels {
				r := &g.rels[i]
				var w []byte
				if k.codec != nil {
					var err error
					if w, err = k.codec.Encode(nil, k.of(r.w)); err != nil {
						yield(nil, err)
						return
					}
				}
				rel := &bulk.Rel{Type: r.typ, Weight: w, Props: bulkProps(r.props), ID: r.id,
					Src: g.nodeID(r.src, preserve), Dst: g.nodeID(r.dst, preserve)}
				if !yield(rel, nil) {
					return
				}
			}
		},
		Indexes:     g.indexes,
		Constraints: g.constraints,
	}
}

// schemaEntity maps an index entity to its schema entity.
func schemaEntity(e index.Entity) record.SchemaEntity {
	if e == index.EntityRel {
		return record.SchemaRelationships
	}
	return record.SchemaNodes
}

// indexEntity returns the entity kind of an index kind.
func indexEntity(k bulk.IndexKind) record.SchemaEntity {
	switch k {
	case bulk.IndexRelHash, bulk.IndexRelRange, bulk.IndexRelLookup:
		return record.SchemaRelationships
	}
	return record.SchemaNodes
}

// buildTransactional writes g into a new paged store in dir through the
// transactional stack, schema first, in the order the bulk builder interns
// tokens, and closes the store.
func buildTransactional[W any](t *testing.T, dir string, g *gGraph, k weightKit[W]) {
	t.Helper()
	ctx := t.Context()
	o := mustOpen(t, dir, k)
	pg := o.Paged()
	for _, d := range g.indexes {
		if _, err := pg.CreateIndex(ctx, paged.IndexSpec{Name: d.Name, Token: d.Token, PropKey: d.PropKey,
			Entity: indexEntity(d.Kind), Kind: uint8(d.Kind)}); err != nil {
			t.Fatalf("create index %q: %v", d.Name, err)
		}
	}
	for _, d := range g.constraints {
		if _, err := pg.CreateConstraint(ctx, paged.ConstraintSpec{Name: d.Name, Token: d.Token, PropKey: d.PropKey,
			TypeText: d.TypeText, Entity: schemaEntity(d.Entity), Kind: d.Kind}); err != nil {
			t.Fatalf("create constraint %q: %v", d.Name, err)
		}
	}
	ids := make([]uint64, len(g.nodes))
	const batch = 128
	for lo := 0; lo < len(g.nodes); lo += batch {
		err := pg.Update(ctx, func(tx *paged.Tx[string, W]) error {
			for i := lo; i < min(lo+batch, len(g.nodes)); i++ {
				n := &g.nodes[i]
				id, created, err := tx.CreateKeyedNode(ctx, n.key, n.labels, n.props)
				if err != nil {
					return fmt.Errorf("node %q: %w", n.key, err)
				}
				if !created {
					return fmt.Errorf("node %q not created", n.key)
				}
				ids[i] = id
			}
			return nil
		})
		if err != nil {
			t.Fatalf("transactional nodes: %v", err)
		}
	}
	for lo := 0; lo < len(g.rels); lo += batch {
		err := pg.Update(ctx, func(tx *paged.Tx[string, W]) error {
			for i := lo; i < min(lo+batch, len(g.rels)); i++ {
				r := &g.rels[i]
				var w W
				if k.of != nil {
					w = k.of(r.w)
				}
				if _, err := tx.CreateRel(ctx, ids[r.src], ids[r.dst], r.typ, w, r.props); err != nil {
					return fmt.Errorf("rel %d: %w", i, err)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("transactional relationships: %v", err)
		}
	}
	mustClose(t, o)
}

// renderValue renders a property value canonically: kind and encoding.
func renderValue(t *testing.T, v lpg.PropertyValue) string {
	t.Helper()
	b, err := record.AppendValue(nil, v)
	if err != nil {
		t.Fatalf("encode value: %v", err)
	}
	return fmt.Sprintf("%d:%s", v.Kind(), hex.EncodeToString(b))
}

// storeView is the canonical rendering of an opened paged store.
type storeView struct {
	tokens     map[record.TokenKind][]string
	schema     []string
	nodes      []string
	rels       []string
	adjacency  []string
	dense      []string
	labelScan  []string
	typeScan   []string
	propTrees  []string
	counts     map[count.Key]int64
	nodeHW     uint64
	relHW      uint64
	order      uint64
	size       uint64
	nodeIDs    []uint64
	relIDs     []uint64
	countsTree map[count.Key][2]uint64
}

// renderStore renders the store o canonically.
func renderStore[W any](t *testing.T, o *store.Opened[string, W]) *storeView {
	t.Helper()
	ctx := t.Context()
	g := o.Paged()
	c := g.Components()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // read-only
	snap := tx.Snapshot()
	k := g.Kernel()
	v := &storeView{tokens: map[record.TokenKind][]string{}, counts: map[count.Key]int64{},
		countsTree: map[count.Key][2]uint64{}}

	for _, kind := range []record.TokenKind{record.TokenLabel, record.TokenRelType, record.TokenPropKey} {
		for id := record.FirstTokenID; ; id++ {
			name, ok, err := c.Tokens.Resolve(ctx, kind, id)
			if err != nil {
				t.Fatalf("resolve %v %d: %v", kind, id, err)
			}
			if !ok {
				break
			}
			v.tokens[kind] = append(v.tokens[kind], name)
		}
	}
	tokenName := func(kind record.TokenKind, id uint32) string {
		names := v.tokens[kind]
		if id < record.FirstTokenID || int(id-record.FirstTokenID) >= len(names) {
			t.Fatalf("token %v %d not resolved", kind, id)
		}
		return names[id-record.FirstTokenID]
	}

	for def, err := range c.Schema.All(ctx) {
		if err != nil {
			t.Fatalf("schema: %v", err)
		}
		v.schema = append(v.schema, fmt.Sprintf("%d %q kind=%d entity=%d sub=%d token=%d prop=%d tree=%d state=%d type=%q",
			def.ID, def.Name, def.Kind, def.Entity, def.SubKind, def.TokenID, def.PropKeyID, def.TreeID, def.State, def.TypeText))
		if def.TreeID != 0 {
			tree, err := c.Directory.Open(ctx, def.TreeID)
			if err != nil {
				t.Fatalf("open tree %d: %v", def.TreeID, err)
			}
			var keys []string
			cur := tree.Seek(ctx, nil, nil)
			for cur.Next() {
				keys = append(keys, hex.EncodeToString(cur.Key()))
			}
			if err := cur.Err(); err != nil {
				t.Fatalf("tree %d: %v", def.TreeID, err)
			}
			cur.Close()
			v.propTrees = append(v.propTrees, fmt.Sprintf("%q %v", def.Name, keys))
		}
	}

	pc := k.PropertyCursor()
	defer pc.Close()
	readProps := func() string {
		var ps []string
		for pc.Next() {
			val, err := pc.Value()
			if err != nil {
				t.Fatalf("property value: %v", err)
			}
			ps = append(ps, tokenName(record.TokenPropKey, pc.Key())+"="+renderValue(t, val))
		}
		if err := pc.Err(); err != nil {
			t.Fatalf("property cursor: %v", err)
		}
		return strings.Join(ps, ",")
	}

	var buf record.NodeBuffer
	nc := k.NodeCursor()
	defer nc.Close()
	rt := k.RelTraversalCursor()
	defer rt.Close()
	nc.Scan(ctx, snap, 0, 0)
	for nc.Next() {
		id := nc.ID()
		v.nodeIDs = append(v.nodeIDs, id)
		lids, err := nc.Labels(nil)
		if err != nil {
			t.Fatalf("labels of node %d: %v", id, err)
		}
		labels := make([]string, len(lids))
		for i, l := range lids {
			labels[i] = tokenName(record.TokenLabel, l)
		}
		if err := nc.Properties(pc); err != nil {
			t.Fatalf("properties of node %d: %v", id, err)
		}
		key, ok, err := tx.NodeKey(ctx, id)
		if err != nil || !ok {
			t.Fatalf("key of node %d: %v (found %v)", id, err, ok)
		}
		back, ok, err := tx.NodeID(ctx, key)
		if err != nil || !ok || back != id {
			t.Fatalf("NodeID(%q) = %d, %v, %v; want %d", key, back, ok, err, id)
		}
		v.nodes = append(v.nodes, fmt.Sprintf("%d key=%q labels=%v props={%s}", id, key, labels, readProps()))

		rt.Init(ctx, snap, id, record.Both, nil)
		var adj []string
		for rt.Next() {
			w, wok := rt.Weight()
			adj = append(adj, fmt.Sprintf("%s/%d/%d/%d/%d/%v", tokenName(record.TokenRelType, rt.Type()), rt.Dir(), rt.Other(), rt.RelID(), w, wok))
		}
		if err := rt.Err(); err != nil {
			t.Fatalf("traversal of node %d: %v", id, err)
		}
		v.adjacency = append(v.adjacency, fmt.Sprintf("%d %v", id, adj))

		rec, err := c.Nodes.Read(ctx, id, &buf)
		if err != nil {
			t.Fatalf("read node %d: %v", id, err)
		}
		body, err := rec.Parse(c.Nodes.EntryBytes())
		if err != nil {
			t.Fatalf("parse node %d: %v", id, err)
		}
		dense := make([]string, 0, body.DenseTypeCount())
		for i := range body.DenseTypeCount() {
			dense = append(dense, tokenName(record.TokenRelType, body.DenseType(i)))
		}
		if body.DenseAll() || len(dense) > 0 || rec.Slot.Header.Flags&record.FlagHasDense != 0 {
			v.dense = append(v.dense, fmt.Sprintf("%d all=%v types=%v flag=%v", id, body.DenseAll(), dense,
				rec.Slot.Header.Flags&record.FlagHasDense != 0))
		}
	}
	if err := nc.Err(); err != nil {
		t.Fatalf("node scan: %v", err)
	}

	rc := k.RelCursor()
	defer rc.Close()
	rc.Scan(ctx, snap, 0, 0)
	for rc.Next() {
		id := rc.ID()
		v.relIDs = append(v.relIDs, id)
		w := hex.EncodeToString(rc.Weight())
		if err := rc.Properties(pc); err != nil {
			t.Fatalf("properties of rel %d: %v", id, err)
		}
		v.rels = append(v.rels, fmt.Sprintf("%d %d-[%s w=%s]->%d props={%s}", id, rc.Source(),
			tokenName(record.TokenRelType, rc.Type()), w, rc.Target(), readProps()))
	}
	if err := rc.Err(); err != nil {
		t.Fatalf("rel scan: %v", err)
	}

	ls := k.LabelScanCursor()
	defer ls.Close()
	for i := range v.tokens[record.TokenLabel] {
		l := uint32(i) + record.FirstTokenID
		ls.InitLabel(ctx, snap, l, 0, 0)
		var ids []uint64
		for ls.Next() {
			ids = append(ids, ls.ID())
		}
		if err := ls.Err(); err != nil {
			t.Fatalf("label scan %d: %v", l, err)
		}
		v.labelScan = append(v.labelScan, fmt.Sprintf("%s %v", tokenName(record.TokenLabel, l), ids))
	}
	for i := range v.tokens[record.TokenRelType] {
		rtID := uint32(i) + record.FirstTokenID
		ls.InitRelType(ctx, snap, rtID, 0, 0)
		var ids []uint64
		for ls.Next() {
			ids = append(ids, ls.ID())
		}
		if err := ls.Err(); err != nil {
			t.Fatalf("type scan %d: %v", rtID, err)
		}
		v.typeScan = append(v.typeScan, fmt.Sprintf("%s %v", tokenName(record.TokenRelType, rtID), ids))
	}

	tree, err := c.Directory.Open(ctx, btree.TreeCounts)
	if err != nil {
		t.Fatalf("open COUNTS: %v", err)
	}
	cur := tree.Seek(ctx, nil, nil)
	for cur.Next() {
		var kb [count.KeyBytes]byte
		copy(kb[:], cur.Key())
		val := cur.Value()
		if len(val) != 16 {
			t.Fatalf("COUNTS value of %d bytes", len(val))
		}
		v.countsTree[count.KeyFromBytes(kb)] = [2]uint64{le64(val), le64(val[8:])}
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("COUNTS: %v", err)
	}
	cur.Close()

	if v.order, err = g.Order(ctx); err != nil {
		t.Fatalf("order: %v", err)
	}
	if v.size, err = g.Size(ctx); err != nil {
		t.Fatalf("size: %v", err)
	}
	v.nodeHW, v.relHW = c.NodeIDs.HighWater(), c.RelIDs.HighWater()
	return v
}

// countsAt reads every key of keys through the kernel's count cursor.
func countsAt[W any](t *testing.T, o *store.Opened[string, W], keys []count.Key) map[count.Key]int64 {
	t.Helper()
	ctx := t.Context()
	g := o.Paged()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // read-only
	cc := g.Kernel().Counts(tx.Snapshot(), nil)
	out := make(map[count.Key]int64, len(keys))
	for _, key := range keys {
		n, ok, err := cc.Count(ctx, key)
		if err != nil {
			t.Fatalf("count %v: %v", key, err)
		}
		if ok && n != 0 {
			out[key] = n
		}
	}
	return out
}

func le64(b []byte) uint64 {
	return uint64(b[0]) | uint64(b[1])<<8 | uint64(b[2])<<16 | uint64(b[3])<<24 |
		uint64(b[4])<<32 | uint64(b[5])<<40 | uint64(b[6])<<48 | uint64(b[7])<<56
}

// diffLines reports the first differences of two renderings.
func diffLines(t *testing.T, what string, want, got []string) {
	t.Helper()
	if slices.Equal(want, got) {
		return
	}
	var b strings.Builder
	n := 0
	for i := 0; i < max(len(want), len(got)) && n < 8; i++ {
		var w, g string
		if i < len(want) {
			w = want[i]
		}
		if i < len(got) {
			g = got[i]
		}
		if w != g {
			fmt.Fprintf(&b, "  [%d]\n    transactional: %.400s\n    bulk:          %.400s\n", i, w, g)
			n++
		}
	}
	t.Errorf("%s differ (%d transactional, %d bulk lines):\n%s", what, len(want), len(got), b.String())
}

// ramDir returns a fresh directory for graph data files: t.TempDir, which
// the test command points at the RAM drive (TMPDIR).
func ramDir(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}

// dirEntries lists the names under dir, recursively, relative to it.
func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != dir {
			rel, rerr := filepath.Rel(dir, p)
			if rerr != nil {
				return rerr
			}
			out = append(out, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return out
}

// longString returns a string of n bytes derived from seed.
func longString(seed, n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('a' + (seed+i*7)%26)
	}
	return string(b)
}

// exampleGraph returns a deterministic graph exercising every part of the
// build for a store whose inline adjacency threshold is threshold: a dense
// hub, groups of exactly threshold and threshold+1 entries, a node whose
// inline groups exceed the record (page-fit guard), self-loops, parallel
// relationships, chained labels, chained property blocks, out-of-line values,
// relationship bodies in dynamic runs, every index kind and every constraint
// kind. Relationships arrive in random order of their endpoints.
func exampleGraph(threshold, random int) *gGraph {
	rng := rand.New(rand.NewPCG(3501, 7)) //nolint:gosec // G404: deterministic test data
	g := &gGraph{}
	const nNodes = 360
	for i := range nNodes {
		n := gNode{key: fmt.Sprintf("k%04d", (i*37)%nNodes)}
		switch {
		case i%2 == 0:
			n.labels = []string{"Person"}
		case i%3 == 0:
			n.labels = []string{"Company", "Org"}
		case i%5 == 0:
			n.labels = nil
		default:
			n.labels = []string{"City"}
		}
		n.props = []paged.Property{{Key: "name", Value: lpg.StringValue(fmt.Sprintf("name-%d", i))}}
		if i%2 == 0 {
			n.props = append(n.props, paged.Property{Key: "age", Value: lpg.Int64Value(int64(i % 90))})
		}
		if i%7 == 0 {
			n.props = append(n.props, paged.Property{Key: "score", Value: lpg.Float64Value(float64(i) / 4)})
		}
		if i%11 == 0 {
			n.props = append(n.props, paged.Property{Key: "flag", Value: lpg.BoolValue(i%22 == 0)})
		}
		g.nodes = append(g.nodes, n)
	}
	// Out-of-line value, chained property block, chained labels.
	g.nodes[9].props = append(g.nodes[9].props, paged.Property{Key: "bio", Value: lpg.StringValue(longString(9, 5000))})
	for j := range 30 {
		g.nodes[15].props = append(g.nodes[15].props, paged.Property{Key: fmt.Sprintf("p%02d", j), Value: lpg.StringValue(longString(j, 90))})
	}
	for j := range record.MaxInlineLabels + 3 {
		g.nodes[21].labels = append(g.nodes[21].labels, fmt.Sprintf("L%03d", j))
	}
	// Packed chains (format 1.1 §10.5, task 3524): a head run with whole
	// pages, a list, and more out-of-line values than record.MaxPackedChains
	// in a chained block.
	g.nodes[17].props = append(g.nodes[17].props,
		paged.Property{Key: "essay", Value: lpg.StringValue(longString(17, 20000))},
		paged.Property{Key: "refs", Value: lpg.ListValue(slices.Repeat([]lpg.PropertyValue{lpg.Int64Value(1 << 40)}, 300))})
	for j := range record.MaxPackedChains + 4 {
		g.nodes[13].props = append(g.nodes[13].props, paged.Property{Key: fmt.Sprintf("big%02d", j), Value: lpg.StringValue(longString(j, 2000))})
	}

	add := func(src, dst int, typ string, w int64, props ...paged.Property) {
		g.rels = append(g.rels, gRel{src: src, dst: dst, typ: typ, w: w, props: props})
	}
	// Dense hub: node 1 has threshold+45 KNOWS out and a few in.
	for j := range threshold + 45 {
		add(1, 40+j%300, "KNOWS", int64(j), paged.Property{Key: "since", Value: lpg.Int64Value(int64(2000 + j%25))})
	}
	// Node 3: exactly threshold KNOWS entries (inline); node 5: one more (dense).
	for j := range threshold {
		add(3, 40+(j*3)%300, "KNOWS", 1)
	}
	for j := range threshold + 1 {
		add(40+(j*5)%300, 5, "KNOWS", 2)
	}
	// Node 7: four groups of threshold entries each, inline by T(t) but too
	// large for one record together (page-fit guard, §8.6: 4 × 4 088 bytes
	// exceed the 16 128-byte record image).
	for j := range threshold {
		add(7, 40+j%300, "LIKES", 3, paged.Property{Key: "since", Value: lpg.Int64Value(int64(j))})
		add(7, 41+j%300, "WORKS_AT", 4)
		add(42+j%300, 7, "VISITS", 4)
		add(7, 7, "OWNS", 4) // self-loops: one entry each
	}
	// Random relationships, self-loops, parallel relationships, big bodies.
	for j := range random {
		src, dst := 20+rng.IntN(nNodes-20), 20+rng.IntN(nNodes-20)
		typ := []string{"KNOWS", "LIKES", "WORKS_AT", "VISITS"}[rng.IntN(4)]
		var props []paged.Property
		if j%3 == 0 {
			props = append(props, paged.Property{Key: "since", Value: lpg.Int64Value(int64(1990 + j%30))})
		}
		add(src, dst, typ, int64(j*13-400), props...)
		if j%50 == 0 {
			add(src, src, typ, 5) // self-loop
			add(src, dst, typ, 6) // parallel
		}
	}
	add(11, 12, "VISITS", 7, paged.Property{Key: "note", Value: lpg.StringValue(longString(11, 3000))})
	add(13, 17, "LIKES", 9, paged.Property{Key: "blob", Value: lpg.BytesValue([]byte(longString(13, 17000)))})
	add(12, 11, "VISITS", 8, paged.Property{Key: "note", Value: lpg.StringValue(longString(12, 700))},
		paged.Property{Key: "since", Value: lpg.Int64Value(1)})
	rng.Shuffle(len(g.rels), func(i, j int) { g.rels[i], g.rels[j] = g.rels[j], g.rels[i] })

	g.indexes = []bulk.IndexDef{
		{Name: "person_age", Token: "Person", PropKey: "age", Kind: bulk.IndexRange},
		{Name: "company_name", Token: "Company", PropKey: "name", Kind: bulk.IndexHash},
		{Name: "knows_since", Token: "KNOWS", PropKey: "since", Kind: bulk.IndexRelRange},
		{Name: "likes_since", Token: "LIKES", PropKey: "since", Kind: bulk.IndexRelHash},
		{Name: "rel_lookup", Kind: bulk.IndexRelLookup},
		{Name: "person_age_bsi", Token: "Person", PropKey: "age", Kind: bulk.IndexBSI},
	}
	g.constraints = []bulk.ConstraintDef{
		{Name: "person_name_unique", Token: "Person", PropKey: "name", Entity: index.EntityNode, Kind: index.ConstraintUnique},
		{Name: "city_name_not_null", Token: "City", PropKey: "name", Entity: index.EntityNode, Kind: index.ConstraintNotNull},
		{Name: "person_age_int", Token: "Person", PropKey: "age", TypeText: "INTEGER", Entity: index.EntityNode, Kind: index.ConstraintPropertyType},
		{Name: "visits_note_unique", Token: "VISITS", PropKey: "note", Entity: index.EntityRel, Kind: index.ConstraintUnique},
	}
	return g
}

// sortedKeys returns the keys of m in a stable order.
func sortedKeys[V any](m map[count.Key]V) []count.Key {
	keys := slices.Collect(maps.Keys(m))
	slices.SortFunc(keys, func(a, b count.Key) int {
		for i := range a {
			if a[i] != b[i] {
				if a[i] < b[i] {
					return -1
				}
				return 1
			}
		}
		return 0
	})
	return keys
}

// assertFree checks that, of the ids in [lo, hi), exactly those in free are
// on the free-id list of kind.
func assertFree[W any](t *testing.T, o *store.Opened[string, W], kind pagefile.IDKind, lo, hi uint64, free map[uint64]bool) {
	t.Helper()
	ctx := t.Context()
	f := o.Paged().Components().FreeIDs
	for id := lo; id < hi; id++ {
		got, err := f.IsFree(ctx, kind, id)
		if err != nil {
			t.Fatalf("IsFree(%v, %d): %v", kind, id, err)
		}
		if got != free[id] {
			t.Errorf("%v id %d free = %v, want %v", kind, id, got, free[id])
		}
	}
}
