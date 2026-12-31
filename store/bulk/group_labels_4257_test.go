package bulk_test

// A build stores the nodes of a frequent first label together (rmp #4257).
//
// Layer: short.

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// mixedLabels draws a graph of n nodes whose first labels come in random order: three frequent
// ones, one node without labels in ten, and rare. A third of the nodes carry the label Also
// second. Bodies lie in runs, and some values in packed and in whole chains.
func mixedLabels(env *testfw.Env, n int, rare string) *gGraph {
	r := env.Rand()
	g := &gGraph{}
	for i := range n {
		nd := gNode{key: fmt.Sprintf("k%06d", i), id: uint64(2*i + 1),
			props: []paged.Property{{Key: "i", Value: lpg.Int64Value(int64(i))}, {Key: "s", Value: lpg.StringValue(longString(i, testfw.IntBetween(r, 60, 200)))}}}
		switch d := r.IntN(100); {
		case d < 50:
			nd.labels = []string{"Big"}
		case d < 75:
			nd.labels = []string{"Mid"}
		case d < 89:
			nd.labels = []string{"Low"}
		case d < 90:
			nd.labels = []string{rare}
		}
		if len(nd.labels) > 0 && r.IntN(3) == 0 {
			nd.labels = append(nd.labels, "Also")
		}
		if r.IntN(20) == 0 {
			nd.props = append(nd.props, paged.Property{Key: "long", Value: lpg.StringValue(longString(i, testfw.IntBetween(r, 1000, 20_000)))})
		}
		g.nodes = append(g.nodes, nd)
	}
	for i := range 2 * n {
		g.rels = append(g.rels, gRel{typ: fmt.Sprintf("T%d", r.IntN(3)), src: r.IntN(n), dst: r.IntN(n), w: int64(i), id: uint64(i) + 1})
	}
	g.indexes = []bulk.IndexDef{{Name: "big_i", Token: "Big", PropKey: "i", Kind: bulk.IndexRange}}
	return g
}

// groupingBuild returns the options of a build with a small memory that still groups.
func groupingBuild(w pagefile.WeightEncoding) bulk.BuildOptions {
	return bulk.BuildOptions{Codecs: namesFor(w), Weight: w, MemoryBytes: 8 * bulk.MinBuildPageCacheBytes, PageCacheBytes: bulk.MinBuildPageCacheBytes}
}

// requireSound checks the closed store in dir, content against indexes and counters included.
func requireSound(t *testing.T, dir, when string) {
	t.Helper()
	rep, err := check.Verify(t.Context(), dir, check.VerifyOptions{CrossReferences: true})
	if err != nil || !rep.OK() || rep.StaleIndexEntries != 0 {
		t.Fatalf("%s: the store is not sound: %v\n%.600v", when, err, rep)
	}
}

// requireContent checks that v holds the nodes and relationships of g and nothing else, whatever
// the node ids, and returns the id of each node.
func requireContent(t *testing.T, v *storeView, g *gGraph, k weightKit[float64]) []uint64 {
	t.Helper()
	if len(v.nodes) != len(g.nodes) || len(v.rels) != len(g.rels) {
		t.Fatalf("%d nodes and %d relationships, want %d and %d", len(v.nodes), len(v.rels), len(g.nodes), len(g.rels))
	}
	got := make(map[string]uint64, len(v.nodes)) // a node without its id → id
	for i, l := range v.nodes {
		_, rest, _ := strings.Cut(l, " ")
		got[rest] = v.nodeIDs[i]
	}
	tokenOrder := func(names []string) func(a, b string) int {
		return func(a, b string) int { return slices.Index(names, a) - slices.Index(names, b) }
	}
	ids := make([]uint64, len(g.nodes))
	for i := range g.nodes {
		n := &g.nodes[i]
		labels := slices.Clone(n.labels)
		slices.SortFunc(labels, tokenOrder(v.tokens[record.TokenLabel]))
		props := slices.Clone(n.props)
		byKey := tokenOrder(v.tokens[record.TokenPropKey])
		slices.SortFunc(props, func(a, b paged.Property) int { return byKey(a.Key, b.Key) })
		ps := make([]string, len(props))
		for j, p := range props {
			ps[j] = p.Key + "=" + renderValue(t, p.Value)
		}
		want := fmt.Sprintf("key=%q labels=%v props={%s}", n.key, labels, strings.Join(ps, ","))
		id, ok := got[want]
		if !ok {
			t.Fatalf("node %d is not in the store as %.300s", i, want)
		}
		ids[i] = id
	}
	for i, r := range g.rels {
		w, err := k.codec.Encode(nil, k.of(r.w))
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("%d %d-[%s w=%x]->%d props={}", i+1, ids[r.src], r.typ, w, ids[r.dst]); v.rels[i] != want {
			t.Fatalf("relationship %d is %q, want %q", i, v.rels[i], want)
		}
	}
	return ids
}

// firstLabel returns the first label of node i, or "".
func (g *gGraph) firstLabel(i int) string {
	if len(g.nodes[i].labels) == 0 {
		return ""
	}
	return g.nodes[i].labels[0]
}

// TestBuildGroupsByLabel_4257 loads nodes of several labels in random order. The input comes back
// whole. Every page of node records that lies in a label's range holds that first label only; the
// one exception is group 0, which takes the first page-full of each label. The bodies follow, so
// a scan of a label reads few pages beyond the smallest number.
func TestBuildGroupsByLabel_4257(t *testing.T) {
	env := testfw.Begin(t)
	k := weightKit[float64]{codec: txn.NewFloat64WeightCodec(), of: func(i int64) float64 { return float64(i) }}
	g := mixedLabels(env, 9000, "Rare")
	dir := ramDir(t) + "/store"
	stats, err := bulk.Build(t.Context(), dir, bulkInput(g, k, false), groupingBuild(weightEncoding(t, k)))
	if err != nil {
		t.Fatal(err)
	}
	requireSound(t, dir, "built")
	o := mustOpen(t, dir, k)
	v := renderStore(t, o)
	ids := requireContent(t, v, g, k)

	const labels = 5 // first labels, "" included
	type page struct {
		n     int
		first map[string]bool
	}
	slots, bodies := map[uint64]*page{}, map[uint64]*page{}
	at := func(m map[uint64]*page, pg uint64, label string) {
		p := m[pg]
		if p == nil {
			p = &page{first: map[string]bool{}}
			m[pg] = p
		}
		p.n++
		p.first[label] = true
	}
	nodes := map[string]int{}
	var buf record.NodeBuffer
	for i, id := range ids {
		l := g.firstLabel(i)
		nodes[l]++
		pg, _, _ := record.NodeLocation(id)
		at(slots, pg, l)
		rec, err := o.Paged().Components().Nodes.Read(t.Context(), id, &buf)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Slot.Header.Flags&record.FlagHasDyn != 0 {
			at(bodies, rec.Slot.DynRef.Page(), l)
		}
	}
	mixed := func(m map[uint64]*page) (n int) {
		for _, p := range m {
			if len(p.first) > 1 {
				n++
			}
		}
		return n
	}
	// Group 0 holds at most one page-full of each label, and what came before the second label.
	if n := mixed(slots); n > labels {
		t.Errorf("%d of %d slot pages hold several first labels, want at most %d", n, len(slots), labels)
	}
	scan := func(m map[uint64]*page, l string) (n int) {
		for _, p := range m {
			if p.first[l] {
				n++
			}
		}
		return n
	}
	for l, n := range nodes {
		least := (n + record.NodeSlotsPerPage - 1) / record.NodeSlotsPerPage
		if got := scan(slots, l); got > least+labels+1 {
			t.Errorf("label %q: %d nodes on %d slot pages, want at most %d", l, n, got, least+labels+1)
		}
	}
	// A body page is mixed where one range ends and the next begins, and in group 0.
	total := 0
	for l := range nodes {
		total += scan(bodies, l)
	}
	if len(bodies) < 50 || total > len(bodies)*8/5 {
		t.Errorf("the labels read %d body pages together, of %d: want at most 1.6 times as many", total, len(bodies))
	}

	// The ids of the unfilled ends of ranges are free, and exactly these. New nodes take them first.
	free := map[uint64]bool{}
	for id := uint64(1); id < stats.NodeHighWater; id++ {
		free[id] = true
	}
	for _, id := range ids {
		delete(free, id)
	}
	if len(free) == 0 || v.nodeHW != stats.NodeHighWater {
		t.Fatalf("%d free ids below the high-water %d (opened: %d), want some", len(free), stats.NodeHighWater, v.nodeHW)
	}
	assertFree(t, o, pagefile.IDNode, 1, stats.NodeHighWater+64, free)
	if err := o.Paged().Update(t.Context(), func(tx *paged.Tx[string, float64]) error {
		for range min(len(free), 50) {
			id, err := tx.CreateNode(t.Context(), []string{"New"}, nil)
			if err != nil {
				return err
			}
			if !free[id] {
				return fmt.Errorf("a new node has id %d, which was not free", id)
			}
			delete(free, id)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mustClose(t, o)
	requireSound(t, dir, "after creates")
}

// TestBuildKeepsCallerIDs_4257: ids that the caller sets stay, whatever the labels.
func TestBuildKeepsCallerIDs_4257(t *testing.T) {
	env := testfw.Begin(t)
	k := weightKit[float64]{codec: txn.NewFloat64WeightCodec(), of: func(i int64) float64 { return float64(i) }}
	g := mixedLabels(env, 1500, "Rare")
	opts := groupingBuild(weightEncoding(t, k))
	opts.PreserveIDs = true
	dir := ramDir(t) + "/store"
	if _, err := bulk.Build(t.Context(), dir, bulkInput(g, k, true), opts); err != nil {
		t.Fatal(err)
	}
	requireSound(t, dir, "built")
	for i, id := range requireContent(t, renderStore(t, mustOpen(t, dir, k)), g, k) {
		if id != g.nodes[i].id {
			t.Fatalf("node %d has id %d, want %d", i, id, g.nodes[i].id)
		}
	}
}

// TestBuildManyLabels_4257: 10 000 rare labels beside frequent ones stay inside a small budget,
// and nothing of the input is lost.
func TestBuildManyLabels_4257(t *testing.T) {
	env := testfw.Begin(t)
	k := weightKit[float64]{codec: txn.NewFloat64WeightCodec(), of: func(i int64) float64 { return float64(i) }}
	g := mixedLabels(env, 12_000, "Rare")
	for i := range 10_000 {
		if i%4 != 0 { // these come first as often as second
			g.nodes[i].labels = append([]string{fmt.Sprintf("R%05d", i)}, g.nodes[i].labels...)
		} else {
			g.nodes[i].labels = append(g.nodes[i].labels, fmt.Sprintf("R%05d", i))
		}
	}
	dir := ramDir(t) + "/store"
	if _, err := bulk.Build(t.Context(), dir, bulkInput(g, k, false), groupingBuild(weightEncoding(t, k))); err != nil {
		t.Fatal(err)
	}
	requireSound(t, dir, "built")
	o, err := openStore(t.Context(), dir, k)
	if err != nil {
		t.Fatal(err)
	}
	defer mustClose(t, o)
	requireSameNodes(t, o, g)
}

// requireSameNodes checks each node of g by its key: labels and first property.
func requireSameNodes(t *testing.T, o *store.Opened[string, float64], g *gGraph) {
	t.Helper()
	ctx := t.Context()
	tx, err := o.Paged().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // it read only
	c := o.Paged().Components()
	var buf record.NodeBuffer
	for i := range g.nodes {
		n := &g.nodes[i]
		id, ok, err := tx.NodeID(ctx, n.key)
		if err != nil || !ok {
			t.Fatalf("node %q: found %v, %v", n.key, ok, err)
		}
		rec, err := c.Nodes.Read(ctx, id, &buf)
		if err != nil {
			t.Fatal(err)
		}
		if got := int(rec.Slot.Desc.LabelCount); got != len(n.labels) {
			t.Fatalf("node %q has %d labels, want %d", n.key, got, len(n.labels))
		}
		ls := o.Paged().Kernel().NodeCursor()
		if ok, err := ls.Single(ctx, tx.Snapshot(), id); err != nil || !ok {
			t.Fatalf("node %q: visible %v, %v", n.key, ok, err)
		}
		for _, l := range n.labels {
			lid, ok, err := c.Tokens.Lookup(ctx, record.TokenLabel, l)
			if err != nil || !ok {
				t.Fatalf("label %q: found %v, %v", l, ok, err)
			}
			ids, err := ls.Labels(nil)
			if err != nil || !slices.Contains(ids, lid) {
				t.Fatalf("node %q lacks label %q: %v", n.key, l, err)
			}
		}
		ls.Close()
	}
}

// TestBuildErrorsNamePositions_4257: an error names a node by its position in the stream, which
// is what the input knows, also when the build has given it another id.
func TestBuildErrorsNamePositions_4257(t *testing.T) {
	testfw.Begin(t)
	const n, first, second = 3000, 1201, 2702 // of labels A and C
	build := func(change func(i int, nd *bulk.Node), in bulk.Input) error {
		codec := txn.NewStringCodec()
		in.Nodes = func(yield func(*bulk.Node, error) bool) {
			for i := 1; i <= n; i++ {
				key, err := codec.Encode(nil, fmt.Sprintf("k%d", i))
				nd := bulk.Node{Key: key, Labels: []string{[]string{"B", "A", "C"}[i%3]}, Props: []bulk.Property{{Key: "x", Value: lpg.Int64Value(int64(i))}}}
				change(i, &nd)
				if !yield(&nd, err) {
					return
				}
			}
		}
		opts := groupingBuild(pagefile.WeightEncoding{Kind: pagefile.WeightNone})
		_, err := bulk.Build(t.Context(), ramDir(t)+"/store", &in, opts)
		return err
	}
	con := func(kind index.ConstraintKind) bulk.Input {
		return bulk.Input{Constraints: []bulk.ConstraintDef{{Name: "c", Token: "U", PropKey: "x", Entity: index.EntityNode, Kind: kind}}}
	}
	mark := func(nd *bulk.Node) { nd.Labels = append(nd.Labels, "U") }

	err := build(func(i int, nd *bulk.Node) {
		if i == first || i == second {
			mark(nd)
			nd.Props[0].Value = lpg.Int64Value(7)
		}
	}, con(index.ConstraintUnique))
	cv, ok := errors.AsType[*bulk.ConstraintViolationError](err)
	if !ok || cv.EntityID != second || cv.Holder != first {
		t.Errorf("UNIQUE: %v, want node %d with the value of node %d", err, second, first)
	}
	err = build(func(i int, nd *bulk.Node) {
		if i == second {
			mark(nd)
			nd.Props = nil
		}
	}, con(index.ConstraintNotNull))
	if cv, ok = errors.AsType[*bulk.ConstraintViolationError](err); !ok || cv.EntityID != second {
		t.Errorf("NOT NULL: %v, want node %d", err, second)
	}
	key, _ := txn.NewStringCodec().Encode(nil, fmt.Sprintf("k%d", first)) // never fails
	err = build(func(i int, nd *bulk.Node) {
		if i == second {
			nd.Key = key
		}
	}, bulk.Input{})
	if want := fmt.Sprintf("nodes %d and %d", first, second); !errors.Is(err, bulk.ErrDuplicateKey) || !strings.Contains(err.Error(), want) {
		t.Errorf("duplicate key: %v, want %s", err, want)
	}
	err = build(func(int, *bulk.Node) {}, bulk.Input{Rels: relsOf(bulk.Rel{Type: "T", Src: 1, Dst: n + 1})})
	if want := fmt.Sprintf("endpoint %d", n+1); !errors.Is(err, bulk.ErrInvalidInput) || !strings.Contains(err.Error(), want) {
		t.Errorf("endpoint: %v, want %s", err, want)
	}
}
