package kernel_test

import (
	"context"
	"testing"
)

// TestKernelNodeExists_MatchesSingleAcrossEviction checks Kernel.NodeExists
// against NodeCursor.Single over 8192 nodes whose bodies (about 5 MiB)
// exceed the 4 MiB page cache, so that probes take both the resident-page copy
// (pagecache.Pager.ReadResident, task 3610) and the fault path of an evicted
// page: every third node is deleted, and a reader whose snapshot predates the
// deletes must still see them.
func TestKernelNodeExists_MatchesSingleAcrossEviction(t *testing.T) {
	t.Parallel()
	const nodes = 8192
	g := openGraph(t)
	ctx := t.Context()
	ids := make([]uint64, 0, nodes)
	for len(ids) < nodes {
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for range 512 {
			id, err := tx.CreateNode(ctx, []string{"A"}, bigBody("e"))
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	old, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Rollback(context.Background()) }() // read-only
	del, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < nodes; i += 3 {
		if err := del.DeleteNode(ctx, ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := del.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	cur, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cur.Rollback(context.Background()) }() // read-only

	k := g.Kernel()
	nc := k.NodeCursor()
	defer nc.Close()
	pager := g.Components().Pager
	before := pager.Stats()
	for _, rd := range []struct {
		name    string
		tx      *pTx
		deleted bool
	}{{"before the deletes", old, false}, {"after the deletes", cur, true}} {
		s := rd.tx.Snapshot()
		for j := range nodes {
			i := (j * 1031) % nodes // 1031 is prime: a permutation
			id := ids[i]
			want := !rd.deleted || i%3 != 0
			got, err := k.NodeExists(ctx, s, id)
			if err != nil {
				t.Fatalf("%s: Kernel.NodeExists(%d): %v", rd.name, id, err)
			}
			single, err := nc.Single(ctx, s, id)
			if err != nil {
				t.Fatalf("%s: Single(%d): %v", rd.name, id, err)
			}
			if got != want || single != want {
				t.Fatalf("%s: node %d: Kernel.NodeExists %v, Single %v, want %v", rd.name, id, got, single, want)
			}
		}
	}
	if after := pager.Stats(); after.PagesRead == before.PagesRead || after.Hits == before.Hits {
		t.Fatalf("pager stats %+v -> %+v: the probes did not take both the hit and the read path", before, after)
	}
}
