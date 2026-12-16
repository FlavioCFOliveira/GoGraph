package kernel_test

// label_probe_test.go — NodeCursor.ExistsWithLabel answers existence and one
// label exactly as NodeCursor.Single followed by HasLabel does, from the slot,
// the version chain and the label section of the visible version only (task
// 3600).

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// singleLabel is the reference answer: Single, then HasLabel when the node
// exists.
func singleLabel(t *testing.T, nc interface {
	Single(context.Context, mvcc.Snapshot, uint64) (bool, error)
	HasLabel(uint32) (bool, error)
}, s mvcc.Snapshot, id uint64, label uint32,
) (exists, has bool) {
	t.Helper()
	exists, err := nc.Single(t.Context(), s, id)
	if err != nil {
		t.Fatalf("Single(%d): %v", id, err)
	}
	if !exists {
		return false, false
	}
	if has, err = nc.HasLabel(label); err != nil {
		t.Fatalf("HasLabel(%d, %d): %v", id, label, err)
	}
	return true, has
}

// labelToken returns the token id of label name, which must exist.
func labelToken(t *testing.T, g *pGraph, name string) uint32 {
	t.Helper()
	id, ok, err := g.Tokens().Lookup(t.Context(), record.TokenLabel, name)
	if err != nil || !ok {
		t.Fatalf("label %q: %v, %v", name, ok, err)
	}
	return id
}

func TestNodeCursor_ExistsWithLabelMatchesSingle(t *testing.T) {
	t.Parallel()
	g := openGraph(t)
	ctx := t.Context()
	rollback := func(tx *pTx) {
		_ = tx.Rollback(context.Background()) // read-only or already ended: nothing to release otherwise
	}

	// More labels than an inline list holds: the list is chained (LABELS_CHAIN).
	many := make([]string, 0, record.MaxInlineLabels+2)
	many = append(many, "A")
	for i := range record.MaxInlineLabels + 1 {
		many = append(many, fmt.Sprintf("Z%03d", i))
	}

	setup, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	create := func(labels []string, props []paged.Property) uint64 {
		t.Helper()
		id, err := setup.CreateNode(ctx, labels, props)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	inline := create([]string{"A"}, []paged.Property{{Key: "p", Value: value.Int64Value(1)}})
	dyn := create([]string{"A", "B"}, bigBody("x"))
	doomed := create([]string{"A"}, bigBody("y"))
	relabel := create([]string{"A"}, bigBody("r"))
	chained := create(many, bigBody("c"))
	bare := create(nil, bigBody("n"))
	tokenC := create([]string{"C"}, nil) // creates the C token; never changed
	if err := setup.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	a, b, c := labelToken(t, g, "A"), labelToken(t, g, "B"), labelToken(t, g, "C")
	z := labelToken(t, g, many[len(many)-1])

	// A reader whose snapshot predates every change below.
	old, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollback(old)

	// Committed: delete doomed, move relabel from A to C, rewrite dyn's body
	// (dyn's older version stays in the run the old reader resolves).
	chg, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := chg.DeleteNode(ctx, doomed); err != nil {
		t.Fatal(err)
	}
	if _, err := chg.RemoveLabel(ctx, relabel, "A"); err != nil {
		t.Fatal(err)
	}
	if _, err := chg.AddLabel(ctx, relabel, "C"); err != nil {
		t.Fatal(err)
	}
	if err := chg.SetNodeProperty(ctx, dyn, "k0", value.StringValue("moved")); err != nil {
		t.Fatal(err)
	}
	if err := chg.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// An in-flight writer: statement 0 adds B to inline, removes B from dyn,
	// creates fresh (C) and deletes bare; statement 1 follows.
	w, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollback(w)
	stmt0 := w.View().PagedSnapshot()
	if _, err := w.AddLabel(ctx, inline, "B"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.RemoveLabel(ctx, dyn, "B"); err != nil {
		t.Fatal(err)
	}
	fresh, err := w.CreateNode(ctx, []string{"C"}, bigBody("w"))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.DeleteNode(ctx, bare); err != nil {
		t.Fatal(err)
	}
	w.NextStatement()
	stmt1 := w.View().PagedSnapshot()

	now, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollback(now)

	nc := g.Kernel().NodeCursor()
	defer nc.Close()
	ref := g.Kernel().NodeCursor()
	defer ref.Close()
	probe := func(s mvcc.Snapshot, id uint64, label uint32) (bool, bool) {
		t.Helper()
		exists, has, err := nc.ExistsWithLabel(ctx, s, id, label)
		if err != nil {
			t.Fatalf("ExistsWithLabel(%d, %d): %v", id, label, err)
		}
		if nc.Next() {
			t.Fatal("Next after ExistsWithLabel returned true")
		}
		return exists, has
	}

	// Explicit expectations: the reference itself is checked on the cases
	// that distinguish versions.
	type want struct{ exists, has bool }
	explicit := []struct {
		what  string
		snap  mvcc.Snapshot
		id    uint64
		label uint32
		want  want
	}{
		{"inline A, committed", now.Snapshot(), inline, a, want{true, true}},
		{"inline B added uncommitted, own snapshot", w.Snapshot(), inline, b, want{true, true}},
		{"inline B added uncommitted, own statement before the write", stmt0, inline, b, want{true, false}},
		{"inline B added uncommitted, other snapshot", now.Snapshot(), inline, b, want{true, false}},
		{"dyn B removed uncommitted, own snapshot", w.Snapshot(), dyn, b, want{true, false}},
		{"dyn B removed uncommitted, next statement", stmt1, dyn, b, want{true, false}},
		{"dyn B removed uncommitted, other snapshot", now.Snapshot(), dyn, b, want{true, true}},
		{"dyn B, older body version", old.Snapshot(), dyn, b, want{true, true}},
		{"relabel A removed, committed", now.Snapshot(), relabel, a, want{true, false}},
		{"relabel C added, committed", now.Snapshot(), relabel, c, want{true, true}},
		{"relabel A, older snapshot", old.Snapshot(), relabel, a, want{true, true}},
		{"relabel C, older snapshot", old.Snapshot(), relabel, c, want{true, false}},
		{"doomed, deleted committed", now.Snapshot(), doomed, a, want{false, false}},
		{"doomed, older snapshot", old.Snapshot(), doomed, a, want{true, true}},
		{"chained list, first label", now.Snapshot(), chained, a, want{true, true}},
		{"chained list, last label", now.Snapshot(), chained, z, want{true, true}},
		{"chained list, absent label", now.Snapshot(), chained, b, want{true, false}},
		{"bare, no labels", now.Snapshot(), bare, a, want{true, false}},
		{"bare deleted uncommitted, own snapshot", w.Snapshot(), bare, a, want{false, false}},
		{"fresh created uncommitted, own snapshot", w.Snapshot(), fresh, c, want{true, true}},
		{"fresh created uncommitted, other snapshot", now.Snapshot(), fresh, c, want{false, false}},
		{"id above the node id space", now.Snapshot(), record.MaxNodeID + 1, a, want{false, false}},
	}
	for _, e := range explicit {
		exists, has := probe(e.snap, e.id, e.label)
		rExists, rHas := singleLabel(t, ref, e.snap, e.id, e.label)
		if (want{exists, has}) != e.want || (want{rExists, rHas}) != e.want {
			t.Fatalf("%s: ExistsWithLabel (%v, %v), Single+HasLabel (%v, %v), want %+v", e.what, exists, has, rExists, rHas, e.want)
		}
	}

	// Exhaustive agreement over every snapshot, node and label.
	snaps := map[string]mvcc.Snapshot{"old": old.Snapshot(), "now": now.Snapshot(), "own": w.Snapshot(), "stmt0": stmt0, "stmt1": stmt1}
	ids := []uint64{inline, dyn, doomed, relabel, chained, bare, tokenC, fresh, fresh + 1000}
	labels := []uint32{a, b, c, z, z + 1000}
	check := func() {
		t.Helper()
		for name, s := range snaps {
			for _, id := range ids {
				for _, l := range labels {
					exists, has := probe(s, id, l)
					rExists, rHas := singleLabel(t, ref, s, id, l)
					if exists != rExists || has != rHas {
						t.Fatalf("snapshot %s, node %d, label %d: ExistsWithLabel (%v, %v), Single+HasLabel (%v, %v)", name, id, l, exists, has, rExists, rHas)
					}
				}
			}
		}
	}
	check()

	// After rollback the writer's changes are gone for a new reader.
	if err := w.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollback(after)
	delete(snaps, "own")
	delete(snaps, "stmt0")
	delete(snaps, "stmt1")
	snaps["after"] = after.Snapshot()
	check()
	if exists, has := probe(after.Snapshot(), dyn, b); !exists || !has {
		t.Fatalf("dyn B after rollback: (%v, %v), want (true, true)", exists, has)
	}
}

// TestNodeCursor_ExistsWithLabelPageAccesses proves which pages the probe
// reads: a node without labels costs the node page only, whatever its body;
// a dynamic-run body with labels costs the node page and the run page: the
// slot re-check reads no page while the node page's optimistic version still
// validates (task 3604) — fewer than Single, which also copies and parses the
// whole body and copies the slot again.
func TestNodeCursor_ExistsWithLabelPageAccesses(t *testing.T) {
	t.Parallel()
	g := openGraph(t)
	ctx := t.Context()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bare, err := tx.CreateNode(ctx, nil, bigBody("x"))
	if err != nil {
		t.Fatal(err)
	}
	labelled, err := tx.CreateNode(ctx, []string{"A"}, bigBody("y"))
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	a := labelToken(t, g, "A")
	r, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Rollback(context.Background()) }() // read-only
	s := r.Snapshot()
	pager := g.Components().Pager
	nc := g.Kernel().NodeCursor()
	defer nc.Close()
	// The pager's counters also see the engine's background work (write-back
	// of the commit above, purge): the least of a few runs is the probe's own
	// count, which background work can only raise.
	accesses := func(probe func() error) uint64 {
		t.Helper()
		least := uint64(1 << 63)
		for range 5 {
			before := pager.Stats()
			if err := probe(); err != nil {
				t.Fatal(err)
			}
			after := pager.Stats()
			least = min(least, (after.Hits+after.Faults)-(before.Hits+before.Faults))
		}
		return least
	}
	labelProbe := func(id uint64) func() error {
		return func() error {
			_, _, err := nc.ExistsWithLabel(ctx, s, id, a)
			return err
		}
	}
	single := func(id uint64) func() error {
		return func() error {
			if _, err := nc.Single(ctx, s, id); err != nil {
				return err
			}
			_, err := nc.HasLabel(a)
			return err
		}
	}
	if got := accesses(labelProbe(bare)); got != 1 {
		t.Fatalf("ExistsWithLabel of an unlabelled dynamic-body node: %d page accesses, want 1", got)
	}
	if got, ref := accesses(labelProbe(labelled)), accesses(single(labelled)); got != 2 || got >= ref {
		t.Fatalf("ExistsWithLabel of a labelled dynamic-body node: %d page accesses (want 2), Single %d", got, ref)
	}
}

// BenchmarkNodeLabelTest compares the label test of the Cypher row pipeline
// before (probe=Single: Single then HasLabel, the full read) and after
// (probe=ExistsWithLabel) task 3600, over labelled nodes whose bodies live in
// dynamic runs. cache=hot cycles over 64 nodes; cache=cold strides over 16384
// nodes whose bodies exceed the 4 MiB page cache. Compare with benchstat -col
// /probe.
func BenchmarkNodeLabelTest(b *testing.B) {
	for _, bc := range []struct {
		name  string
		nodes int
	}{{"hot", 64}, {"cold", 16384}} {
		b.Run("cache="+bc.name, func(b *testing.B) {
			g := openGraph(b)
			ctx := b.Context()
			ids := make([]uint64, 0, bc.nodes)
			for len(ids) < bc.nodes {
				tx, err := g.Begin(ctx)
				if err != nil {
					b.Fatal(err)
				}
				for range min(1024, bc.nodes-len(ids)) {
					id, err := tx.CreateNode(ctx, []string{"A", "B"}, bigBody("x"))
					if err != nil {
						b.Fatal(err)
					}
					ids = append(ids, id)
				}
				if err := tx.Commit(ctx); err != nil {
					b.Fatal(err)
				}
			}
			label, ok, err := g.Tokens().Lookup(ctx, record.TokenLabel, "B")
			if err != nil || !ok {
				b.Fatalf("label B: %v, %v", ok, err)
			}
			r, err := g.Begin(ctx)
			if err != nil {
				b.Fatal(err)
			}
			defer func() { _ = r.Rollback(context.Background()) }() // read-only
			s := r.Snapshot()
			pager := g.Components().Pager
			for _, probe := range []string{"Single", "ExistsWithLabel"} {
				b.Run("probe="+probe, func(b *testing.B) {
					nc := g.Kernel().NodeCursor()
					defer nc.Close()
					fn := func(id uint64) (bool, error) {
						_, has, err := nc.ExistsWithLabel(ctx, s, id, label)
						return has, err
					}
					if probe == "Single" {
						fn = func(id uint64) (bool, error) {
							if ok, err := nc.Single(ctx, s, id); err != nil || !ok {
								return ok, err
							}
							return nc.HasLabel(label)
						}
					}
					before := pager.Stats()
					i := 0
					for b.Loop() {
						has, err := fn(ids[(i*7919)%len(ids)]) // a prime stride: no page locality
						if err != nil || !has {
							b.Fatalf("%s = %v, %v", probe, has, err)
						}
						i++
					}
					after := pager.Stats()
					b.ReportMetric(float64((after.Hits+after.Faults)-(before.Hits+before.Faults))/float64(i), "pages/op")
					b.ReportMetric(float64(after.PagesRead-before.PagesRead)/float64(i), "reads/op")
				})
			}
		})
	}
}
