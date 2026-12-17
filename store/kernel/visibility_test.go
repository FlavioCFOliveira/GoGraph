package kernel_test

// visibility_test.go — storage cursors opened at (snapshot, txid, cid) return
// exactly the versions that reader sees (sprint 382 task 3474, proving tasks
// 3425 "Implement record visibility", 3431 "Implement storage cursor API" and
// 3453 "Implement cursor-based expand").
//
// # The oracle
//
// The statement-stability contract of the live-topology path (cypher/exec
// live_adjacency.go; gap analysis §13.7) is: a cursor opened at instant i of a
// write transaction returns exactly what a whole-graph read of the
// transaction's own view at instant i returns, whatever the statement writes
// afterwards, while seeing every write of the statements before it. The oracle
// here is that whole-graph state, kept as a Go model of the graph and cloned
// at every statement boundary (the Init instant): the cursors of the statement
// snapshot must render the clone after the statement's writes, the cursors of
// the transaction's own snapshot (every own write) must render the current
// model, and a concurrent reader must render the committed base. Every record
// kind is rendered — node existence, labels and properties, relationship
// records, properties and weights, both adjacency directions of inline groups
// and dense sub-trees, ExpandInto, the token indexes and the count store.

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

type (
	pGraph = paged.Graph[string, int64]
	pTx    = paged.Tx[string, int64]
)

var (
	mLabels = []string{"A", "B", "C"}
	mTypes  = []string{"T", "U", "D"}
	mKeys   = []string{"p", "q"}
)

// hubRels is the number of D relationships of the hub in the base: above the
// dense threshold of any type (at most 255), so the hub's D group is a dense
// sub-tree while every other group stays inline.
const hubRels = 300

func openGraph(t testing.TB) *pGraph {
	t.Helper()
	g, err := paged.OpenInMemory[string, int64](t.Context(), paged.Config[string, int64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec(),
	}, &paged.Options{
		PageCacheBytes: 4 << 20, Streams: 16,
		CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40,
	})
	if err != nil {
		t.Fatalf("paged.OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := g.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return g
}

// ---- the model -------------------------------------------------------------

type mNode struct {
	labels map[string]bool
	props  map[string]int64
}

type mRel struct {
	src, dst uint64
	typ      string
	w        int64
	props    map[string]int64
}

type model struct {
	nodes map[uint64]*mNode
	rels  map[uint64]*mRel
}

func newModel() *model { return &model{nodes: map[uint64]*mNode{}, rels: map[uint64]*mRel{}} }

func (m *model) clone() *model {
	c := newModel()
	for id, n := range m.nodes {
		c.nodes[id] = &mNode{labels: maps.Clone(n.labels), props: maps.Clone(n.props)}
	}
	for id, r := range m.rels {
		cr := *r
		cr.props = maps.Clone(r.props)
		c.rels[id] = &cr
	}
	return c
}

func fmtProps(p map[string]int64) string {
	ks := slices.Sorted(maps.Keys(p))
	parts := make([]string, len(ks))
	for i, k := range ks {
		parts[i] = fmt.Sprintf("%s=%d", k, p[k])
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// tokenIDs resolves the model's names to token ids (for the documented
// traversal order) and back.
type tokenIDs struct {
	typeID map[string]uint32
	name   map[record.TokenKind]map[uint32]string
}

func loadTokens(t *testing.T, g *pGraph) *tokenIDs {
	t.Helper()
	ctx := t.Context()
	ti := &tokenIDs{typeID: map[string]uint32{}, name: map[record.TokenKind]map[uint32]string{}}
	add := func(kind record.TokenKind, names []string) {
		ti.name[kind] = map[uint32]string{}
		for _, n := range names {
			id, ok, err := g.Tokens().Lookup(ctx, kind, n)
			if err != nil || !ok {
				t.Fatalf("token %q: %v (found %v)", n, err, ok)
			}
			ti.name[kind][id] = n
			if kind == record.TokenRelType {
				ti.typeID[n] = id
			}
		}
	}
	add(record.TokenLabel, mLabels)
	add(record.TokenRelType, mTypes)
	add(record.TokenPropKey, mKeys)
	return ti
}

// render is the oracle: the lines observe must produce for m.
func (m *model) render(ti *tokenIDs, universe []uint64) []string {
	var out []string
	for _, id := range slices.Sorted(maps.Keys(m.nodes)) {
		n := m.nodes[id]
		out = append(out, fmt.Sprintf("N %d %v %s", id, slices.Sorted(maps.Keys(n.labels)), fmtProps(n.props)))
	}
	for _, id := range slices.Sorted(maps.Keys(m.rels)) {
		r := m.rels[id]
		out = append(out, fmt.Sprintf("R %d %d->%d :%s w=%d %s", id, r.src, r.dst, r.typ, r.w, fmtProps(r.props)))
	}
	type ent struct {
		typ        uint32
		seg        int
		other, rel uint64
		line       string
	}
	for _, n := range universe {
		for _, dir := range []record.Direction{record.Outgoing, record.Incoming} {
			es := make([]ent, 0, len(m.rels))
			for rid, r := range m.rels {
				var seg int
				var other uint64
				var code string
				switch {
				case r.src == n && r.dst == n:
					seg, other, code = 1, n, "loop"
					if dir == record.Incoming {
						seg = 0
					}
				case dir == record.Outgoing && r.src == n:
					seg, other, code = 0, r.dst, "out"
				case dir == record.Incoming && r.dst == n:
					seg, other, code = 1, r.src, "in"
				default:
					continue
				}
				es = append(es, ent{ti.typeID[r.typ], seg, other, rid,
					fmt.Sprintf("X %d %d :%s %s %d %d", n, dir, r.typ, code, other, rid)})
			}
			slices.SortFunc(es, func(a, b ent) int {
				if c := compareU(uint64(a.typ), uint64(b.typ)); c != 0 {
					return c
				}
				if a.seg != b.seg {
					return a.seg - b.seg
				}
				if c := compareU(a.other, b.other); c != 0 {
					return c
				}
				return compareU(a.rel, b.rel)
			})
			for _, e := range es {
				out = append(out, e.line)
			}
		}
	}
	for _, l := range mLabels {
		for _, id := range slices.Sorted(maps.Keys(m.nodes)) {
			if m.nodes[id].labels[l] {
				out = append(out, fmt.Sprintf("L %s %d", l, id))
			}
		}
	}
	for _, ty := range mTypes {
		for _, id := range slices.Sorted(maps.Keys(m.rels)) {
			if m.rels[id].typ == ty {
				out = append(out, fmt.Sprintf("Y %s %d", ty, id))
			}
		}
	}
	return out
}

func compareU(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// observe reads everything the kernel's cursors return at snap, in the
// format of render, cross-checking the by-id positioning calls (Single,
// InitNode, InitRel, InitInto) against the scans.
func observe(t *testing.T, g *pGraph, ti *tokenIDs, snap mvcc.Snapshot, universe []uint64) []string {
	t.Helper()
	ctx := t.Context()
	k := g.Kernel()
	pc := k.PropertyCursor()
	defer pc.Close()
	props := func() map[string]int64 {
		p := map[string]int64{}
		for pc.Next() {
			v, ok := pc.Int64()
			if !ok {
				t.Fatalf("property %d is not an inline int64", pc.Key())
			}
			p[ti.name[record.TokenPropKey][pc.Key()]] = v
		}
		if err := pc.Err(); err != nil {
			t.Fatalf("property cursor: %v", err)
		}
		return p
	}
	var out []string
	nodes := map[uint64]bool{}
	nc := k.NodeCursor()
	defer nc.Close()
	nc.Scan(ctx, snap, 0, 0)
	for nc.Next() {
		ls, err := nc.Labels(nil)
		if err != nil {
			t.Fatalf("labels of %d: %v", nc.ID(), err)
		}
		names := make([]string, len(ls))
		for i, l := range ls {
			names[i] = ti.name[record.TokenLabel][l]
		}
		slices.Sort(names)
		if err := nc.Properties(pc); err != nil {
			t.Fatalf("properties of %d: %v", nc.ID(), err)
		}
		nodes[nc.ID()] = true
		out = append(out, fmt.Sprintf("N %d %v %s", nc.ID(), names, fmtProps(props())))
	}
	if err := nc.Err(); err != nil {
		t.Fatalf("node scan: %v", err)
	}
	for _, id := range universe {
		ok, err := nc.Single(ctx, snap, id)
		if err != nil {
			t.Fatalf("Single(%d): %v", id, err)
		}
		eok, err := nc.Exists(ctx, snap, id)
		if err != nil {
			t.Fatalf("Exists(%d): %v", id, err)
		}
		if eok != nodes[id] {
			t.Fatalf("node %d: Exists %v, scan %v", id, eok, nodes[id])
		}
		pok, err := pc.InitNode(ctx, snap, id)
		if err != nil {
			t.Fatalf("InitNode(%d): %v", id, err)
		}
		if ok != nodes[id] || pok != nodes[id] {
			t.Fatalf("node %d: Single %v InitNode %v, scan %v", id, ok, pok, nodes[id])
		}
	}
	wc := txn.NewInt64WeightCodec()
	rc := k.RelCursor()
	defer rc.Close()
	rc.Scan(ctx, snap, 0, 0)
	var relIDs []uint64
	for rc.Next() {
		w, _, err := wc.Decode(rc.Weight())
		if err != nil {
			t.Fatalf("weight of %d: %v", rc.ID(), err)
		}
		if err := rc.Properties(pc); err != nil {
			t.Fatalf("properties of rel %d: %v", rc.ID(), err)
		}
		relIDs = append(relIDs, rc.ID())
		out = append(out, fmt.Sprintf("R %d %d->%d :%s w=%d %s", rc.ID(), rc.Source(), rc.Target(),
			ti.name[record.TokenRelType][rc.Type()], w, fmtProps(props())))
	}
	if err := rc.Err(); err != nil {
		t.Fatalf("rel scan: %v", err)
	}
	for _, id := range relIDs {
		if ok, err := rc.Single(ctx, snap, id); err != nil || !ok {
			t.Fatalf("RelCursor.Single(%d) = %v, %v; the scan returned it", id, ok, err)
		}
		if ok, err := pc.InitRel(ctx, snap, id); err != nil || !ok {
			t.Fatalf("InitRel(%d) = %v, %v; the scan returned it", id, ok, err)
		}
	}
	tc := k.RelTraversalCursor()
	defer tc.Close()
	into := k.RelTraversalCursor()
	defer into.Close()
	for _, n := range universe {
		for _, dir := range []record.Direction{record.Outgoing, record.Incoming} {
			tc.Init(ctx, snap, n, dir, nil)
			for tc.Next() {
				code := map[record.Dir]string{record.DirOut: "out", record.DirIn: "in", record.DirLoop: "loop"}[tc.Dir()]
				out = append(out, fmt.Sprintf("X %d %d :%s %s %d %d", n, dir, ti.name[record.TokenRelType][tc.Type()], code, tc.Other(), tc.RelID()))
				if !intoHas(ctx, into, snap, n, dir, tc.Other(), tc.RelID()) {
					t.Fatalf("ExpandInto(%d, %d, %d) misses rel %d that ExpandAll returns", n, dir, tc.Other(), tc.RelID())
				}
			}
			if err := tc.Err(); err != nil {
				t.Fatalf("traversal of %d: %v", n, err)
			}
		}
	}
	lc := k.LabelScanCursor()
	defer lc.Close()
	for _, l := range mLabels {
		id, _, _ := g.Tokens().Lookup(ctx, record.TokenLabel, l)
		lc.InitLabel(ctx, snap, id, 0, 0)
		for lc.Next() {
			out = append(out, fmt.Sprintf("L %s %d", l, lc.ID()))
		}
		if err := lc.Err(); err != nil {
			t.Fatalf("label scan %s: %v", l, err)
		}
	}
	for _, ty := range mTypes {
		lc.InitRelType(ctx, snap, ti.typeID[ty], 0, 0)
		for lc.Next() {
			out = append(out, fmt.Sprintf("Y %s %d", ty, lc.ID()))
		}
		if err := lc.Err(); err != nil {
			t.Fatalf("type scan %s: %v", ty, err)
		}
	}
	return out
}

func intoHas(ctx context.Context, c interface {
	InitInto(context.Context, mvcc.Snapshot, uint64, record.Direction, []uint32, uint64)
	Next() bool
	RelID() uint64
}, snap mvcc.Snapshot, n uint64, dir record.Direction, other, rel uint64) bool {
	c.InitInto(ctx, snap, n, dir, nil, other)
	for c.Next() {
		if c.RelID() == rel {
			return true
		}
	}
	return false
}

// same fails the test when the observed lines differ from the oracle's.
func same(t *testing.T, what string, want, got []string) {
	t.Helper()
	if slices.Equal(want, got) {
		return
	}
	var b strings.Builder
	wi := map[string]int{}
	for _, l := range want {
		wi[l]++
	}
	for _, l := range got {
		wi[l]--
	}
	n := 0
	for _, l := range slices.Sorted(maps.Keys(wi)) {
		if c := wi[l]; c != 0 && n < 20 {
			fmt.Fprintf(&b, "  %+d %s\n", c, l)
			n++
		}
	}
	if n == 0 {
		b.WriteString("  same lines, different order\n")
	}
	t.Fatalf("%s: cursors differ from the oracle (+ missing, - extra):\n%s", what, b.String())
}

// checkCount asserts the count store's node total at snap (plus own) equals
// want.
func checkCount(t *testing.T, g *pGraph, snap mvcc.Snapshot, own *count.TxDeltas, want int, what string) {
	t.Helper()
	n, ok, err := g.Kernel().Counts(snap, own).Nodes(t.Context(), count.AnyLabel)
	if err != nil || !ok {
		t.Fatalf("%s: count: %v (exact %v)", what, err, ok)
	}
	if n != int64(want) {
		t.Fatalf("%s: node count %d, want %d", what, n, want)
	}
}

// ---- the workload ----------------------------------------------------------

type driver struct {
	t   *testing.T
	tx  *pTx
	m   *model
	r   *rand.Rand
	all map[uint64]bool // every node id ever created
	hub uint64
}

func (d *driver) pickNode(exceptHub bool) (uint64, bool) {
	ids := slices.Sorted(maps.Keys(d.m.nodes))
	if exceptHub {
		ids = slices.DeleteFunc(ids, func(id uint64) bool { return id == d.hub })
	}
	if len(ids) == 0 {
		return 0, false
	}
	return ids[d.r.IntN(len(ids))], true
}

func (d *driver) pickRel() (uint64, bool) {
	ids := slices.Sorted(maps.Keys(d.m.rels))
	if len(ids) == 0 {
		return 0, false
	}
	return ids[d.r.IntN(len(ids))], true
}

func (d *driver) must(err error, what string) {
	d.t.Helper()
	if err != nil {
		d.t.Fatalf("%s: %v", what, err)
	}
}

func (d *driver) createNode() {
	ctx := d.t.Context()
	n := &mNode{labels: map[string]bool{}, props: map[string]int64{}}
	var labels []string
	var props []paged.Property
	for _, l := range mLabels {
		if d.r.IntN(2) == 0 {
			labels = append(labels, l)
			n.labels[l] = true
		}
	}
	for _, k := range mKeys {
		if d.r.IntN(2) == 0 {
			v := d.r.Int64N(1000)
			props = append(props, paged.Property{Key: k, Value: value.Int64Value(v)})
			n.props[k] = v
		}
	}
	id, err := d.tx.CreateNode(ctx, labels, props)
	d.must(err, "CreateNode")
	d.m.nodes[id] = n
	d.all[id] = true
}

func (d *driver) createRel(typ string, src, dst uint64) {
	w := d.r.Int64N(100)
	props := map[string]int64{}
	var pp []paged.Property
	if d.r.IntN(2) == 0 {
		props["p"] = d.r.Int64N(1000)
		pp = append(pp, paged.Property{Key: "p", Value: value.Int64Value(props["p"])})
	}
	id, err := d.tx.CreateRel(d.t.Context(), src, dst, typ, w, pp)
	d.must(err, "CreateRel")
	d.m.rels[id] = &mRel{src: src, dst: dst, typ: typ, w: w, props: props}
}

// step applies one random write to the transaction and the model.
func (d *driver) step() {
	ctx := d.t.Context()
	switch op := d.r.IntN(11); op {
	case 0:
		d.createNode()
	case 1, 2:
		src, ok1 := d.pickNode(false)
		dst, ok2 := d.pickNode(false)
		if !ok1 || !ok2 {
			return
		}
		typ := mTypes[d.r.IntN(len(mTypes))]
		if d.r.IntN(3) == 0 { // the dense group: from or to the hub
			typ, src = "D", d.hub
		}
		d.createRel(typ, src, dst)
	case 3:
		id, ok := d.pickRel()
		if !ok {
			return
		}
		d.must(d.tx.DeleteRel(ctx, id), "DeleteRel")
		delete(d.m.rels, id)
	case 4:
		id, ok := d.pickNode(false)
		if !ok {
			return
		}
		l := mLabels[d.r.IntN(len(mLabels))]
		if d.m.nodes[id].labels[l] {
			ok, err := d.tx.RemoveLabel(ctx, id, l)
			d.must(err, "RemoveLabel")
			if !ok {
				d.t.Fatalf("RemoveLabel(%d, %s) reported absent", id, l)
			}
			delete(d.m.nodes[id].labels, l)
		} else {
			ok, err := d.tx.AddLabel(ctx, id, l)
			d.must(err, "AddLabel")
			if !ok {
				d.t.Fatalf("AddLabel(%d, %s) reported present", id, l)
			}
			d.m.nodes[id].labels[l] = true
		}
	case 5:
		id, ok := d.pickNode(false)
		if !ok {
			return
		}
		k, v := mKeys[d.r.IntN(len(mKeys))], d.r.Int64N(1000)
		d.must(d.tx.SetNodeProperty(ctx, id, k, value.Int64Value(v)), "SetNodeProperty")
		d.m.nodes[id].props[k] = v
	case 6:
		id, ok := d.pickNode(false)
		if !ok {
			return
		}
		k := mKeys[d.r.IntN(len(mKeys))]
		had, err := d.tx.RemoveNodeProperty(ctx, id, k)
		d.must(err, "RemoveNodeProperty")
		if _, want := d.m.nodes[id].props[k]; had != want {
			d.t.Fatalf("RemoveNodeProperty(%d, %s) = %v, model %v", id, k, had, want)
		}
		delete(d.m.nodes[id].props, k)
	case 7:
		id, ok := d.pickRel()
		if !ok {
			return
		}
		v := d.r.Int64N(1000)
		d.must(d.tx.SetRelProperty(ctx, id, "q", value.Int64Value(v)), "SetRelProperty")
		d.m.rels[id].props["q"] = v
	case 8:
		id, ok := d.pickRel()
		if !ok {
			return
		}
		w := d.r.Int64N(100)
		d.must(d.tx.SetRelWeight(ctx, id, w), "SetRelWeight")
		d.m.rels[id].w = w
	case 9:
		id, ok := d.pickRel()
		if !ok {
			return
		}
		had, err := d.tx.RemoveRelProperty(ctx, id, "p")
		d.must(err, "RemoveRelProperty")
		if _, want := d.m.rels[id].props["p"]; had != want {
			d.t.Fatalf("RemoveRelProperty(%d) = %v, model %v", id, had, want)
		}
		delete(d.m.rels[id].props, "p")
	case 10:
		if len(d.m.nodes) < 6 {
			return
		}
		id, _ := d.pickNode(true)
		d.must(d.tx.DetachDeleteNode(ctx, id), "DetachDeleteNode")
		for rid, r := range d.m.rels {
			if r.src == id || r.dst == id {
				delete(d.m.rels, rid)
			}
		}
		delete(d.m.nodes, id)
	}
}

// seedBase commits the base graph: ten nodes, the hub with its dense D group,
// every token in use, and a few random writes.
func seedBase(t *testing.T, g *pGraph, r *rand.Rand) (*model, map[uint64]bool, uint64) {
	t.Helper()
	ctx := t.Context()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	d := &driver{t: t, tx: tx, m: newModel(), r: r, all: map[uint64]bool{}}
	for range 10 {
		d.createNode()
	}
	hub, err := tx.CreateNode(ctx, []string{"A", "B", "C"}, []paged.Property{{Key: "p", Value: value.Int64Value(1)}, {Key: "q", Value: value.Int64Value(2)}})
	d.must(err, "hub")
	d.m.nodes[hub] = &mNode{labels: map[string]bool{"A": true, "B": true, "C": true}, props: map[string]int64{"p": 1, "q": 2}}
	d.all[hub], d.hub = true, hub
	ids := slices.Sorted(maps.Keys(d.m.nodes))
	for i := range hubRels {
		d.createRel("D", hub, ids[i%10])
	}
	d.createRel("T", ids[0], ids[1])
	d.createRel("U", ids[1], ids[1])
	for range 20 {
		d.step()
	}
	d.must(tx.Commit(ctx), "base commit")
	return d.m, d.all, hub
}

// TestCursors_StatementVisibilityMatchesOracle is the cid-equivalence test:
// per seed, a write transaction runs four statements of random writes while
// a reader that began before it stays open; after every statement the
// statement snapshot taken at its Init instant, the transaction's own
// snapshot and the reader are compared with the oracle (see the file
// comment), and a traversal of the hub's dense group opened at Init and
// drained after the statement's writes returns the Init-instant entries.
// Half the seeds commit, half roll back; afterwards a new reader sees the
// final or the base state and the old reader still sees the base.
func TestCursors_StatementVisibilityMatchesOracle(t *testing.T) {
	t.Parallel()
	for seed := range uint64(4) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			g := openGraph(t)
			ctx := t.Context()
			r := rand.New(rand.NewPCG(seed, 3474)) //nolint:gosec // G404: a seeded, reproducible workload, not a secret
			base, all, hub := seedBase(t, g, r)
			ti := loadTokens(t, g)
			universe := func() []uint64 { return slices.Sorted(maps.Keys(all)) }
			dc := g.Components().Dense.SeekAll(ctx, hub, record.Outgoing)
			dense := dc.Next()
			dc.Close()
			if !dense {
				t.Fatalf("the hub's D group is not dense (err %v): the dense sub-tree path is not exercised", dc.Err())
			}

			reader, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reader.Rollback(context.Background()) }() // read-only
			rSnap := reader.Snapshot()
			same(t, "reader before the writer", base.render(ti, universe()), observe(t, g, ti, rSnap, universe()))

			w, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			wEnded := false
			defer func() {
				if !wEnded {
					_ = w.Rollback(context.Background()) // a failed test: release the writer so Close does not wait
				}
			}()
			d := &driver{t: t, tx: w, m: base.clone(), r: r, all: all, hub: hub}
			tc := g.Kernel().RelTraversalCursor()
			defer tc.Close()
			for st := range 4 {
				init := d.m.clone()
				vSnap := w.View().PagedSnapshot()
				if vSnap.CID != w.CID() {
					t.Fatalf("statement snapshot cid %d, transaction cid %d", vSnap.CID, w.CID())
				}
				same(t, fmt.Sprintf("statement %d at Init", st), init.render(ti, universe()), observe(t, g, ti, vSnap, universe()))
				// Open the hub's outgoing traversal at Init, read part of it,
				// write, then drain it (Halloween protection).
				tc.Init(ctx, vSnap, hub, record.Outgoing, nil)
				var hubRun []string
				for range 5 {
					if tc.Next() {
						hubRun = append(hubRun, fmt.Sprintf("%d:%d", tc.Other(), tc.RelID()))
					}
				}
				for range 6 + r.IntN(6) {
					d.step()
				}
				for tc.Next() {
					hubRun = append(hubRun, fmt.Sprintf("%d:%d", tc.Other(), tc.RelID()))
				}
				if err := tc.Err(); err != nil {
					t.Fatalf("hub traversal: %v", err)
				}
				var wantRun []string
				for _, l := range init.render(ti, []uint64{hub}) {
					var n, other, rel uint64
					var dir int
					var typ, code string
					if _, err := fmt.Sscanf(l, "X %d %d :%s %s %d %d", &n, &dir, &typ, &code, &other, &rel); err == nil && dir == int(record.Outgoing) {
						wantRun = append(wantRun, fmt.Sprintf("%d:%d", other, rel))
					}
				}
				if !slices.Equal(wantRun, hubRun) {
					t.Fatalf("statement %d: hub traversal opened at Init returned %d entries, want %d (the Init-instant run)", st, len(hubRun), len(wantRun))
				}
				same(t, fmt.Sprintf("statement %d snapshot after its writes", st), init.render(ti, universe()), observe(t, g, ti, vSnap, universe()))
				same(t, fmt.Sprintf("statement %d own snapshot", st), d.m.render(ti, universe()), observe(t, g, ti, w.Snapshot(), universe()))
				checkCount(t, g, w.Snapshot(), w.CountDeltas(), len(d.m.nodes), "own snapshot")
				same(t, fmt.Sprintf("reader during statement %d", st), base.render(ti, universe()), observe(t, g, ti, rSnap, universe()))
				checkCount(t, g, rSnap, nil, len(base.nodes), "reader")
				w.NextStatement()
			}
			final := d.m
			wEnded = true
			if seed%2 == 0 {
				if err := w.Commit(ctx); err != nil {
					t.Fatalf("commit: %v", err)
				}
			} else {
				if err := w.Rollback(ctx); err != nil {
					t.Fatalf("rollback: %v", err)
				}
				final = base
			}
			after, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = after.Rollback(context.Background()) }() // read-only
			same(t, "new reader after the writer ended", final.render(ti, universe()), observe(t, g, ti, after.Snapshot(), universe()))
			checkCount(t, g, after.Snapshot(), nil, len(final.nodes), "new reader")
			same(t, "old reader after the writer ended", base.render(ti, universe()), observe(t, g, ti, rSnap, universe()))
		})
	}
}
