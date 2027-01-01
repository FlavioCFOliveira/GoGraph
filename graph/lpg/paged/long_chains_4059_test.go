package paged_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// long4059 is a store with some nodes that carry a relationship to themselves, both with an indexed
// property v that every version changes.
type long4059 struct {
	t           *testing.T
	g           *paged.Graph[int, int64]
	nodes, rels []uint64
	last        int
}

// write writes n versions of each node and relationship in tx.
func (l *long4059) write(tx *paged.Tx[int, int64], n int) error {
	ctx := l.t.Context()
	for range n {
		tx.NextStatement()
		l.last++
		for i := range l.nodes {
			if err := errors.Join(tx.SetNodeProperty(ctx, l.nodes[i], "v", value.Int64Value(int64(l.last))),
				tx.SetRelProperty(ctx, l.rels[i], "v", value.Int64Value(int64(l.last)))); err != nil {
				return err
			}
		}
	}
	return nil
}

// commit writes n versions of each by transactions of perTx versions.
func (l *long4059) commit(n, perTx int) {
	l.t.Helper()
	for ; n > 0; n -= perTx {
		if err := l.g.Update(l.t.Context(), func(tx *paged.Tx[int, int64]) error { return l.write(tx, min(n, perTx)) }); err != nil {
			l.t.Fatal(err)
		}
	}
}

// few is the number of versions a transaction writes: one, unless there would be more
// transactions behind a reader than the store has room for (65,536).
func few(n int) int { return 1 + n/20_000 }

func (l *long4059) await(ts uint64) {
	l.t.Helper()
	c := l.g.Components()
	for deadline := time.Now().Add(5 * time.Minute); c.Purger.PurgedThrough() < ts; time.Sleep(time.Millisecond) {
		c.Purger.Notify()
		if err := c.Purger.Err(); err != nil || time.Now().After(deadline) {
			l.t.Fatalf("purge does not come to %d: %+v, %v", ts, c.Purger.Stats(), err)
		}
	}
}

// TestPurgeOfLongChainsIsLinear purges entities with many versions: behind a reader, with a second
// reader in the middle, below a transaction that goes on writing them, by one transaction and by
// many. The undo records read for a version must not grow with their number, and nothing may be
// left (rmp #4059).
func TestPurgeOfLongChainsIsLinear(t *testing.T) {
	sizes := []int{1000, 8000}
	if testfw.Layer() >= testfw.Nightly {
		sizes = []int{300_000}
	}
	for _, tc := range []struct {
		name     string
		entities int // nodes, each with a relationship
		run      func(l *long4059, n int)
	}{
		{"many transactions", 1, func(l *long4059, n int) {
			hold := l.g.BeginRead()
			l.commit(n, few(n))
			l.g.EndRead(hold)
		}},
		{"one transaction for all", 1, func(l *long4059, n int) { l.commit(n, n) }},
		{"several entities", 4, func(l *long4059, n int) {
			hold := l.g.BeginRead()
			l.commit(n/4, 3)
			l.g.EndRead(hold)
		}},
		{"a reader in the middle", 1, func(l *long4059, n int) {
			first := l.g.BeginRead()
			l.commit(n/2, few(n))
			ts, second := l.g.Components().Clock.ReadTS(), l.g.BeginRead()
			l.commit(n/2, few(n))
			l.g.EndRead(first)
			l.await(ts) // half of the versions, below the ones the reader keeps
			l.g.EndRead(second)
		}},
		{"a transaction that goes on writing", 1, func(l *long4059, n int) {
			ctx := l.t.Context()
			first := l.g.BeginRead()
			l.commit(n/2, few(n))
			ts := l.g.Components().Clock.ReadTS()
			tx, err := l.g.Begin(ctx)
			if err != nil {
				l.t.Fatal(err)
			}
			if err := l.write(tx, n/4); err != nil {
				l.t.Fatal(errors.Join(err, tx.Rollback(ctx)))
			}
			l.g.EndRead(first)
			err = l.write(tx, n/4)
			if err != nil {
				l.t.Fatal(errors.Join(err, tx.Rollback(ctx)))
			}
			l.await(ts - 1) // the newest committed version stays
			if err := tx.Commit(ctx); err != nil {
				l.t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			ctx, dir := t.Context(), filepath.Join(t.TempDir(), "db")
			opts := smallPaged()
			opts.NoSync, opts.Streams, opts.PageCacheBytes = true, 256, 32<<20
			o, err := store.OpenPagedCtx(ctx, dir, intStoreOptions(), opts)
			if err != nil {
				t.Fatal(err)
			}
			l := &long4059{t: t, g: o.Paged()}
			if err := l.g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
				for range tc.entities {
					n, err := tx.CreateNode(ctx, []string{"L"}, nil)
					if err != nil {
						return err
					}
					r, err := tx.CreateRel(ctx, n, n, "L", 1, nil)
					if err != nil {
						return err
					}
					l.nodes, l.rels = append(l.nodes, n), append(l.rels, r)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for i, spec := range []paged.IndexSpec{{Entity: record.SchemaNodes, Kind: 2}, {Entity: record.SchemaRelationships, Kind: 4}} {
				spec.Name, spec.Token, spec.PropKey = fmt.Sprint("x", i), "L", "v"
				if _, err := l.g.CreateIndex(ctx, spec); err != nil {
					t.Fatal(err)
				}
			}
			c := l.g.Components()
			for _, n := range sizes {
				walked, removed := c.UndoRecordsWalked(), c.IndexPurgeStats().Entries
				before, start := l.last, time.Now()
				tc.run(l, n)
				l.await(c.Clock.ReadTS())
				versions := uint64(2 * (l.last - before) * tc.entities)
				walked, removed = c.UndoRecordsWalked()-walked, c.IndexPurgeStats().Entries-removed
				t.Logf("%d versions in %v: %.1f undo records read for each, %d entries removed", versions, time.Since(start).Round(time.Millisecond), float64(walked)/float64(versions), removed)
				if walked > 16*versions {
					t.Errorf("%d undo records read to purge %d versions", walked, versions)
				}
				if removed+uint64(2*tc.entities) < versions {
					t.Errorf("%d entries removed after %d versions", removed, versions)
				}
			}
			if err := o.CloseCtx(ctx); err != nil {
				t.Fatal(err)
			}
			rep, err := storecheck.Check(ctx, storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: dir}, storecheck.LevelCrossRef)
			if err != nil || !rep.OK() {
				t.Errorf("the closed store: %v, %v", rep, err)
			}
		})
	}
}

// TestPurgeReadsALargeValueOnce: a node keeps a large indexed value while relationships and
// another indexed property give it many versions. Purge reads the value as often as there are
// different ones, not once for each version; and the writer, faster than purge, is slowed
// down and not refused (rmp #4064).
func TestPurgeReadsALargeValueOnce(t *testing.T) {
	env := testfw.Begin(t)
	ctx, dir := t.Context(), filepath.Join(t.TempDir(), "db")
	opts := smallPaged()
	opts.NoSync, opts.PageCacheBytes, opts.UndoSpaceLimit, opts.MaxTxUndoBytes = true, 32<<20, 4<<20, 1<<20
	o, err := store.OpenPagedCtx(ctx, dir, intStoreOptions(), opts)
	if err != nil {
		t.Fatal(err)
	}
	g := o.Paged()
	for i, key := range []string{"big", "n"} {
		if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: fmt.Sprint("x", i), Token: "Hub", PropKey: key, Entity: record.SchemaNodes, Kind: 2}); err != nil {
			t.Fatal(err)
		}
	}
	const hubs, versions = 60, 120
	size := 200_000 + env.Rand().IntN(100_000)
	c := g.Components()
	var old uint64
	hold := g.BeginRead()
	for i := range hubs {
		if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			id, err := tx.CreateNode(ctx, []string{"Hub"}, []paged.Property{{Key: "big", Value: value.StringValue(strings.Repeat("b", size) + fmt.Sprint(i))}})
			if err != nil {
				return err
			}
			for v := range versions {
				tx.NextStatement()
				if err := tx.SetNodeProperty(ctx, id, "n", value.Int64Value(int64(v))); err != nil {
					return err
				}
			}
			if i > 0 {
				err = tx.DetachDeleteNode(ctx, old)
			}
			old = id
			return err
		}); err != nil {
			t.Fatalf("transaction %d: %v", i, err)
		}
		if i == 10 {
			g.EndRead(hold)
		}
	}
	for deadline := time.Now().Add(time.Minute); c.Purger.PurgedThrough() < c.Clock.ReadTS(); time.Sleep(time.Millisecond) {
		c.Purger.Notify()
		if time.Now().After(deadline) {
			t.Fatalf("purge does not end: %+v", c.Purger.Stats())
		}
	}
	st := c.IndexPurgeStats()
	t.Logf("%d hubs with %d versions each: %d chained values read, %d undo records", hubs, versions, st.Values, st.Walked)
	if st.Values == 0 || st.Values > 6*hubs {
		t.Errorf("%d chained values read for %d different ones", st.Values, hubs)
	}
	if err := o.CloseCtx(context.WithoutCancel(ctx)); err != nil {
		t.Fatal(err)
	}
	rep, err := storecheck.Check(ctx, storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: dir}, storecheck.LevelCrossRef)
	if err != nil || !rep.OK() {
		t.Errorf("the closed store: %v, %v", rep, err)
	}
}
