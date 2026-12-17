package kernel_test

// exists_test.go — NodeCursor.Exists and Kernel.NodeExists answer node
// existence exactly as NodeCursor.Single does, from the slot and its version
// chain alone, without reading the node body (tasks 3580, 3604).

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// bigBody returns properties whose encoded body exceeds the inline slot body
// (record.NodeInlineBodyBytes), so the node body lives in a dynamic run.
func bigBody(tag string) []paged.Property {
	props := make([]paged.Property, 0, 8)
	for i := range 8 {
		props = append(props, paged.Property{
			Key:   fmt.Sprintf("k%d", i),
			Value: value.StringValue(strings.Repeat(tag, 64)),
		})
	}
	return props
}

// probeBoth asserts that Exists, Kernel.NodeExists (task 3604) and Single
// agree on id at s and equal want.
func probeBoth(t *testing.T, g *pGraph, s mvcc.Snapshot, id uint64, want bool, what string) {
	t.Helper()
	kexists, err := g.Kernel().NodeExists(t.Context(), s, id)
	if err != nil {
		t.Fatalf("%s: Kernel.NodeExists(%d): %v", what, id, err)
	}
	if kexists != want {
		t.Fatalf("%s: node %d: Kernel.NodeExists %v, want %v", what, id, kexists, want)
	}
	nc := g.Kernel().NodeCursor()
	defer nc.Close()
	got, err := nc.Exists(t.Context(), s, id)
	if err != nil {
		t.Fatalf("%s: Exists(%d): %v", what, id, err)
	}
	if nc.Next() {
		t.Fatalf("%s: Next after Exists returned true", what)
	}
	single, err := nc.Single(t.Context(), s, id)
	if err != nil {
		t.Fatalf("%s: Single(%d): %v", what, id, err)
	}
	if got != want || single != want {
		t.Fatalf("%s: node %d: Exists %v, Single %v, want %v", what, id, got, single, want)
	}
}

func TestNodeCursor_ExistsMatchesSingle(t *testing.T) {
	t.Parallel()
	g := openGraph(t)
	ctx := t.Context()
	rollback := func(tx *pTx) {
		_ = tx.Rollback(context.Background()) // read-only or already ended: nothing to release otherwise
	}

	// Base: kept (inline body), kept (dynamic-run body), doomed (deleted later).
	setup, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	inline, err := setup.CreateNode(ctx, []string{"A"}, []paged.Property{{Key: "p", Value: value.Int64Value(1)}})
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := setup.CreateNode(ctx, []string{"A", "B"}, bigBody("x"))
	if err != nil {
		t.Fatal(err)
	}
	doomed, err := setup.CreateNode(ctx, nil, bigBody("y"))
	if err != nil {
		t.Fatal(err)
	}
	if err := setup.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// A reader whose snapshot predates the delete and the update below.
	old, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollback(old)

	// Delete doomed and rewrite dyn's body (an older version for old).
	del, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := del.DeleteNode(ctx, doomed); err != nil {
		t.Fatal(err)
	}
	if err := del.SetNodeProperty(ctx, dyn, "k0", value.StringValue(strings.Repeat("z", 200))); err != nil {
		t.Fatal(err)
	}
	if err := del.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// An in-flight writer: creates a node in statement 0, deletes inline.
	w, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollback(w)
	stmt0 := w.View().PagedSnapshot()
	fresh, err := w.CreateNode(ctx, []string{"C"}, bigBody("w"))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.DeleteNode(ctx, inline); err != nil {
		t.Fatal(err)
	}
	w.NextStatement()
	stmt1 := w.View().PagedSnapshot()

	now, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollback(now)

	cases := []struct {
		what string
		snap mvcc.Snapshot
		id   uint64
		want bool
	}{
		{"visible inline body", now.Snapshot(), inline, true},
		{"visible dynamic body, newest version", now.Snapshot(), dyn, true},
		{"deleted, committed", now.Snapshot(), doomed, false},
		{"deleted, older snapshot sees the live version", old.Snapshot(), doomed, true},
		{"updated, older snapshot sees the older version", old.Snapshot(), dyn, true},
		{"created uncommitted, own snapshot", w.Snapshot(), fresh, true},
		{"created uncommitted, next statement", stmt1, fresh, true},
		{"created uncommitted, own statement before the write", stmt0, fresh, false},
		{"created uncommitted, other snapshot", now.Snapshot(), fresh, false},
		{"created uncommitted, older snapshot", old.Snapshot(), fresh, false},
		{"deleted uncommitted, own snapshot", w.Snapshot(), inline, false},
		{"deleted uncommitted, own statement before the delete", stmt0, inline, true},
		{"deleted uncommitted, other snapshot", now.Snapshot(), inline, true},
		{"deleted committed, writer snapshot", w.Snapshot(), doomed, false},
		{"never created (free slot)", now.Snapshot(), fresh + 1000, false},
		{"id above the node id space", now.Snapshot(), record.MaxNodeID + 1, false},
	}
	for _, c := range cases {
		probeBoth(t, g, c.snap, c.id, c.want, c.what)
	}

	// After rollback the created node is gone and the deleted one is back.
	if err := w.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollback(after)
	probeBoth(t, g, after.Snapshot(), fresh, false, "created then rolled back")
	probeBoth(t, g, after.Snapshot(), inline, true, "deleted then rolled back")
}

// TestNodeCursor_ExistsReadsNoBody proves that Exists reads only the node
// page: a node whose body is in a dynamic run costs Single the node page
// twice and the run's page, and Exists the node page once.
//
// The pager counts every goroutine's accesses, and the store's background
// work — the undo purge of the commit above — can fault a page inside a
// probe's window (task 3609). Such accesses only add, so an existence probe
// counts the fewest accesses of up to existsTrials runs: its own count. A
// probe that read the body would exceed one access in every run.
func TestNodeCursor_ExistsReadsNoBody(t *testing.T) {
	t.Parallel()
	g := openGraph(t)
	ctx := t.Context()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id, err := tx.CreateNode(ctx, nil, bigBody("x"))
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	r, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Rollback(context.Background()) }() // read-only
	s := r.Snapshot()
	pager := g.Components().Pager
	nc := g.Kernel().NodeCursor()
	defer nc.Close()
	const existsTrials = 64
	// accesses returns the fewest page accesses probe made over up to trials
	// runs, stopping once a run made at most floor.
	accesses := func(trials int, floor uint64, probe func() (bool, error)) uint64 {
		t.Helper()
		fewest := uint64(math.MaxUint64)
		for i := range trials {
			if i > 0 {
				time.Sleep(time.Millisecond) // let the background work finish
			}
			before := pager.Stats()
			ok, err := probe()
			after := pager.Stats()
			if err != nil || !ok {
				t.Fatalf("probe = %v, %v; want true", ok, err)
			}
			fewest = min(fewest, (after.Hits+after.Faults)-(before.Hits+before.Faults))
			if fewest <= floor {
				break
			}
		}
		return fewest
	}
	single := accesses(1, 0, func() (bool, error) { return nc.Single(ctx, s, id) })
	exists := accesses(existsTrials, 1, func() (bool, error) { return nc.Exists(ctx, s, id) })
	if exists != 1 || single <= exists {
		t.Fatalf("page accesses: Exists %d (want 1), Single %d (want more than Exists)", exists, single)
	}
	if kexists := accesses(existsTrials, 1, func() (bool, error) { return g.Kernel().NodeExists(ctx, s, id) }); kexists != 1 {
		t.Fatalf("page accesses: Kernel.NodeExists %d, want 1", kexists)
	}
}

// BenchmarkNodeExistence compares the existence probe of the Cypher row
// pipeline before (probe=Single, the full read) and after (probe=Exists) task
// 3580, over nodes whose bodies live in dynamic runs. cache=hot cycles over 64
// nodes; cache=cold strides over 16384 nodes whose bodies exceed the 4 MiB
// page cache. Compare with benchstat -col /probe.
func BenchmarkNodeExistence(b *testing.B) {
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
					id, err := tx.CreateNode(ctx, []string{"A"}, bigBody("x"))
					if err != nil {
						b.Fatal(err)
					}
					ids = append(ids, id)
				}
				if err := tx.Commit(ctx); err != nil {
					b.Fatal(err)
				}
			}
			r, err := g.Begin(ctx)
			if err != nil {
				b.Fatal(err)
			}
			defer func() { _ = r.Rollback(context.Background()) }() // read-only
			s := r.Snapshot()
			pager := g.Components().Pager
			for _, probe := range []string{"Single", "Exists"} {
				b.Run("probe="+probe, func(b *testing.B) {
					nc := g.Kernel().NodeCursor()
					defer nc.Close()
					fn := nc.Exists
					if probe == "Single" {
						fn = nc.Single
					}
					before := pager.Stats()
					i := 0
					for b.Loop() {
						ok, err := fn(ctx, s, ids[(i*7919)%len(ids)]) // a prime stride: no page locality
						if err != nil || !ok {
							b.Fatalf("%s = %v, %v", probe, ok, err)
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
