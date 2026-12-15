package sim

// paged_store_engine_test.go — graph/query.StoreEngine across crashes and
// checkpoints (sprint 382 task 3517; follow-up of D578, which deleted the
// fluent-query family whose CSR checks have no paged meaning).
//
// TestSimPagedStoreEngineCrash commits seeded mutations to a paged store on a
// SimDisk and runs the StoreEngine patterns — label seeds, label
// conjunctions, an indexed and an unindexed equality, an indexed range, one
// and two hops, a missing label — before and after each crash mode (host,
// torn, process) and after a checkpoint followed by a host crash. Every
// answer must equal an in-test oracle evaluated over the acknowledged
// commits.

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/query"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// qNode is a node of the query oracle.
type qNode struct {
	labels map[string]bool
	id     uint64
	n      int64
}

// qModel is the acknowledged graph of the query family.
type qModel struct {
	nodes map[string]*qNode
	rels  map[uint64][2]string // id -> source and target keys
}

func (m *qModel) clone() *qModel {
	c := &qModel{nodes: make(map[string]*qNode, len(m.nodes)), rels: maps.Clone(m.rels)}
	for k, n := range m.nodes {
		c.nodes[k] = &qNode{id: n.id, n: n.n, labels: maps.Clone(n.labels)}
	}
	return c
}

// qSet is an oracle working set of node keys.
type qSet map[string]bool

func (m *qModel) where(in qSet, keep func(*qNode) bool) qSet {
	out := qSet{}
	for k, n := range m.nodes {
		if (in == nil || in[k]) && keep(n) {
			out[k] = true
		}
	}
	return out
}

func (m *qModel) out(in qSet) qSet {
	o := qSet{}
	for _, r := range m.rels {
		if in[r[0]] {
			o[r[1]] = true
		}
	}
	return o
}

type qPat = query.StorePattern[string, float64]

func qLabel(l string) query.Predicate[string, float64] { return query.WithLabel[string, float64](l) }

func qEq(n int64) query.Predicate[string, float64] {
	return query.WithProperty[string, float64]("n", lpg.Int64Value(n))
}

// qPatterns pairs each StoreEngine pattern with its oracle.
var qPatterns = []struct {
	name   string
	run    func(context.Context, *qPat) *qPat
	oracle func(*qModel) qSet
}{
	{"label A",
		func(ctx context.Context, p *qPat) *qPat { return p.Vertex(ctx, qLabel("A")) },
		func(m *qModel) qSet { return m.where(nil, func(n *qNode) bool { return n.labels["A"] }) }},
	{"labels A and B",
		func(ctx context.Context, p *qPat) *qPat { return p.Vertex(ctx, qLabel("A"), qLabel("B")) },
		func(m *qModel) qSet {
			return m.where(nil, func(n *qNode) bool { return n.labels["A"] && n.labels["B"] })
		}},
	{"indexed equality A.n = 2",
		func(ctx context.Context, p *qPat) *qPat { return p.Vertex(ctx, qLabel("A"), qEq(2)) },
		func(m *qModel) qSet { return m.where(nil, func(n *qNode) bool { return n.labels["A"] && n.n == 2 }) }},
	{"unindexed equality B.n = 3",
		func(ctx context.Context, p *qPat) *qPat { return p.Vertex(ctx, qLabel("B"), qEq(3)) },
		func(m *qModel) qSet { return m.where(nil, func(n *qNode) bool { return n.labels["B"] && n.n == 3 }) }},
	{"indexed range A.n in [1, 3]",
		func(ctx context.Context, p *qPat) *qPat {
			return p.Vertex(ctx, qLabel("A"), query.WithRange[string, float64]("n", lpg.Int64Value(1), lpg.Int64Value(3)))
		},
		func(m *qModel) qSet {
			return m.where(nil, func(n *qNode) bool { return n.labels["A"] && n.n >= 1 && n.n <= 3 })
		}},
	{"A -> B",
		func(ctx context.Context, p *qPat) *qPat {
			return p.Vertex(ctx, qLabel("A")).Out(ctx).Vertex(ctx, qLabel("B"))
		},
		func(m *qModel) qSet {
			return m.where(m.out(m.where(nil, func(n *qNode) bool { return n.labels["A"] })), func(n *qNode) bool { return n.labels["B"] })
		}},
	{"C -> -> any",
		func(ctx context.Context, p *qPat) *qPat { return p.Vertex(ctx, qLabel("C")).Out(ctx).Out(ctx) },
		func(m *qModel) qSet { return m.out(m.out(m.where(nil, func(n *qNode) bool { return n.labels["C"] }))) }},
	{"missing label",
		func(ctx context.Context, p *qPat) *qPat { return p.Vertex(ctx, qLabel("Missing")) },
		func(*qModel) qSet { return qSet{} }},
}

// qWorkload commits seeded mutations and keeps the oracle.
type qWorkload struct {
	g    *simPGraph
	m    *qModel
	seed *Seed
	next int
}

func (w *qWorkload) commit(t *testing.T, n int) {
	t.Helper()
	ctx := t.Context()
	for range n {
		var next *qModel
		ts, err := w.g.UpdateTS(ctx, func(tx *paged.Tx[string, float64]) error {
			next = w.m.clone()
			for range 1 + w.seed.IntN(4) {
				if err := w.op(ctx, tx, next); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("commit: %v", err)
		}
		if err := w.g.AwaitVisible(ctx, ts); err != nil {
			t.Fatal(err)
		}
		w.m = next
	}
}

func (w *qWorkload) op(ctx context.Context, tx *paged.Tx[string, float64], m *qModel) error {
	keys := slices.Sorted(maps.Keys(m.nodes))
	kind := w.seed.IntN(7)
	if len(keys) < 4 {
		kind = 0
	}
	pick := func() *qNode { return m.nodes[keys[w.seed.IntN(len(keys))]] }
	switch kind {
	case 0, 1:
		key := fmt.Sprintf("q%04d", w.next)
		w.next++
		labels := [][]string{{"A"}, {"B"}, {"A", "B"}, {"C"}, {"A", "C"}}[w.seed.IntN(5)]
		n := int64(w.seed.IntN(5))
		id, _, err := tx.CreateKeyedNode(ctx, key, labels, []paged.Property{{Key: "n", Value: lpg.Int64Value(n)}})
		if err != nil {
			return err
		}
		ls := map[string]bool{}
		for _, l := range labels {
			ls[l] = true
		}
		m.nodes[key] = &qNode{id: id, n: n, labels: ls}
	case 2:
		nd := pick()
		nd.n = int64(w.seed.IntN(5))
		return tx.SetNodeProperty(ctx, nd.id, "n", lpg.Int64Value(nd.n))
	case 3:
		nd := pick()
		if _, err := tx.AddLabel(ctx, nd.id, "B"); err != nil {
			return err
		}
		nd.labels["B"] = true
	case 4:
		nd := pick()
		if _, err := tx.RemoveLabel(ctx, nd.id, "A"); err != nil {
			return err
		}
		delete(nd.labels, "A")
	case 5:
		src, dst := keys[w.seed.IntN(len(keys))], keys[w.seed.IntN(len(keys))]
		id, err := tx.CreateRel(ctx, m.nodes[src].id, m.nodes[dst].id, "R", 0, nil)
		if err != nil {
			return err
		}
		m.rels[id] = [2]string{src, dst}
	case 6:
		if len(m.rels) == 0 {
			return nil
		}
		ids := slices.Sorted(maps.Keys(m.rels))
		id := ids[w.seed.IntN(len(ids))]
		if err := tx.DeleteRel(ctx, id); err != nil {
			return err
		}
		delete(m.rels, id)
	}
	return nil
}

// checkPatterns runs every pattern on w.g and compares it with the oracle.
func (w *qWorkload) checkPatterns(t *testing.T, phase string) {
	t.Helper()
	for _, p := range qPatterns {
		got := runStoreQuery(t, w.g, p.run)
		want := slices.Sorted(maps.Keys(p.oracle(w.m)))
		if !slices.Equal(got, want) {
			t.Fatalf("%s: pattern %q returned %v, the acknowledged commits give %v", phase, p.name, got, want)
		}
	}
}

func TestSimPagedStoreEngineCrash(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) }) // registered first: runs after every store's cleanup
	ctx := t.Context()
	d, sw := newSimPagedStore(t, 71, nil)
	w := &qWorkload{g: sw.g, m: &qModel{nodes: map[string]*qNode{}, rels: map[uint64][2]string{}}, seed: NewSeed(71)}
	if _, err := w.g.CreateIndex(ctx, paged.IndexSpec{Name: "a_n", Token: "A", PropKey: "n", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatalf("create index: %v", err)
	}
	w.commit(t, 20)
	w.checkPatterns(t, "before any crash")
	rng := NewSeed(710)
	rows := []struct {
		name       string
		mode       simCrashMode
		checkpoint bool
	}{
		{"host crash", simCrashHost, false},
		{"torn crash", simCrashTorn, false},
		{"process crash", simCrashProcess, false},
		{"checkpoint, then host crash", simCrashHost, true},
		{"checkpoint, then torn crash", simCrashTorn, true},
	}
	for _, r := range rows {
		if r.checkpoint {
			checkpointSim(t, w.g)
		}
		w.commit(t, 10)
		w.checkPatterns(t, r.name+": before")
		if r.mode == simCrashTorn {
			writeBackDirty(t, w.g)
		}
		torn := crashSim(t, d, r.mode, rng)
		closeCrashed(t, w.g)
		w.g = openSimPagedT(t, d)
		t.Logf("%s: %d nodes, %d relationships, %d pages torn", r.name, len(w.m.nodes), len(w.m.rels), torn)
		w.checkPatterns(t, r.name+": after")
	}
	closeClean(t, w.g)
}
