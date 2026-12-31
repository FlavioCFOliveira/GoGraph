package paged_test

// No counter of the store depends on the labels of both a node and its relationships (rmp #4247):
// what a label change and a relationship read and log, which transactions commit beside each other,
// and the open of a store that an earlier revision filled with such counters.
//
// Layer: short.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// open4247 opens an in-memory store. The end of the test closes it, which folds every counter:
// one that came to be negative fails there.
// open4247 opens a graph with the given number of undo streams, 0 for the usual one. With one stream no
// transaction makes the first page of a stream, which costs six page lookups that others do not need.
func open4247(t *testing.T, streams int) *paged.Graph[int, float64] {
	t.Helper()
	g, err := paged.OpenInMemory(t.Context(), paged.Config[int, float64]{Codec: codec.Int(), Weightless: true}, &paged.Options{PageCacheBytes: 32 << 20, Streams: streams})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return g
}

func update4247(t *testing.T, g *paged.Graph[int, float64], fn func(tx *paged.Tx[int, float64]) error) {
	t.Helper()
	if err := g.Update(t.Context(), fn); err != nil {
		t.Fatal(err)
	}
}

func begin4247(t *testing.T, g *paged.Graph[int, float64]) *paged.Tx[int, float64] {
	t.Helper()
	tx, err := g.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

// hub4247 creates a node labelled H with degree relationships of type R to nodes labelled N, and
// returns it with the last of them and its relationship.
func hub4247(t *testing.T, g *paged.Graph[int, float64], degree int) (hub, last, rel uint64) {
	t.Helper()
	ctx := t.Context()
	update4247(t, g, func(tx *paged.Tx[int, float64]) (err error) {
		if hub, err = tx.CreateNode(ctx, []string{"H"}, nil); err != nil {
			return err
		}
		for range degree {
			if last, err = tx.CreateNode(ctx, []string{"N"}, nil); err != nil {
				return err
			}
			if rel, err = tx.CreateRel(ctx, hub, last, "R", 0, nil); err != nil {
				return err
			}
		}
		return nil
	})
	return hub, last, rel
}

// pages4247 returns the page lookups of a transaction that runs do, the commit included: the
// fewest of several, each begun when purge had nothing left to do.
func pages4247(t *testing.T, g *paged.Graph[int, float64], do func(i int, tx *paged.Tx[int, float64]) error) uint64 {
	t.Helper()
	c := g.Components()
	fewest := ^uint64(0)
	for i := range 6 {
		start := c.Purger.Stats().Passes
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
			c.Purger.Notify()
			if st := c.Purger.Stats(); st.History == 0 && st.Passes > start+2 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("purge does not end: %+v", c.Purger.Stats())
			}
		}
		before := c.Pager.Stats()
		tx := begin4247(t, g)
		if err := do(i, tx); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		after := c.Pager.Stats()
		fewest = min(fewest, after.Hits+after.Faults-before.Hits-before.Faults)
	}
	return fewest
}

// TestLabelChangeReadsNoRelationship_4247: a label change looks at as many pages for a node with
// thousands of relationships as for one without, whether they are in its record or in a tree
// of their own, and logs the counters of the labels alone.
func TestLabelChangeReadsNoRelationship_4247(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open4247(t, 1)
	change := func(node uint64) uint64 {
		return pages4247(t, g, func(i int, tx *paged.Tx[int, float64]) error {
			do := tx.AddLabel
			if i%2 == 1 {
				do = tx.RemoveLabel
			}
			if changed, err := do(ctx, node, "X"); err != nil || !changed {
				return fmt.Errorf("changed %v: %w", changed, err)
			}
			if n := tx.CountDeltas().Len(); n != 1 {
				t.Errorf("%d counters changed, want that of the label", n)
			}
			return nil
		})
	}
	alone, _, _ := hub4247(t, g, 0)
	want := change(alone)
	for _, degree := range []int{60, 3000} {
		hub, _, _ := hub4247(t, g, degree)
		// The record of a node with 60 relationships is not in the slot, and is written anew.
		if got := change(hub); got > want+16 {
			t.Errorf("degree %d: %d page lookups, %d without relationships", degree, got, want)
		}
	}
}

// TestRelationshipReadsNoLabel_4247: to create and to delete a relationship takes as many page lookups
// between nodes whose labels fill pages of their own as between nodes with one label, and
// changes the counters of its type alone.
func TestRelationshipReadsNoLabel_4247(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open4247(t, 1)
	many := make([]string, 12_000) // three pages for each node
	for i := range many {
		many[i] = fmt.Sprintf("L%05d", i)
	}
	pair := func(labels []string) (src, dst uint64) {
		update4247(t, g, func(tx *paged.Tx[int, float64]) (err error) {
			if src, err = tx.CreateNode(ctx, labels, nil); err != nil {
				return err
			}
			dst, err = tx.CreateNode(ctx, labels, nil)
			return err
		})
		return src, dst
	}
	measure := func(labels []string) (create, remove uint64) {
		src, dst := pair(labels)
		var rels []uint64
		changes := func(tx *paged.Tx[int, float64], by int64) {
			rt, ok, err := g.Tokens().Lookup(ctx, record.TokenRelType, "R")
			if err != nil || !ok {
				t.Fatalf("type R: %v, %v", ok, err)
			}
			d := tx.CountDeltas()
			if d.Len() != 2 || d.Get(count.EdgesKey(rt)) != by || d.Get(count.EdgesKey(count.AnyType)) != by {
				t.Errorf("%d labels: %d counters changed, want those of the type and of all types", len(labels), d.Len())
			}
		}
		create = pages4247(t, g, func(_ int, tx *paged.Tx[int, float64]) error {
			id, err := tx.CreateRel(ctx, src, dst, "R", 0, nil)
			rels = append(rels, id)
			changes(tx, 1)
			return err
		})
		remove = pages4247(t, g, func(i int, tx *paged.Tx[int, float64]) error {
			err := tx.DeleteRel(ctx, rels[i])
			changes(tx, -1)
			return err
		})
		return create, remove
	}
	create1, remove1 := measure([]string{"One"})
	createN, removeN := measure(many)
	if createN > create1+3 || removeN > remove1+3 {
		t.Errorf("%d and %d page lookups to create and to delete between nodes with %d labels, %d and %d with one",
			createN, removeN, len(many), create1, remove1)
	}
}

// TestLabelsConflictWithNoRelationship_4247: transactions that change the labels of a node and the
// relationships it or a neighbour has commit beside each other, unless both write the record of one node.
func TestLabelsConflictWithNoRelationship_4247(t *testing.T) {
	testfw.Begin(t)
	type step func(ctx context.Context, tx *paged.Tx[int, float64], hub, last, rel uint64) error
	relabel := func(ctx context.Context, tx *paged.Tx[int, float64], hub, _, _ uint64) error {
		_, err := tx.AddLabel(ctx, hub, "X")
		return err
	}
	relabelLast := func(ctx context.Context, tx *paged.Tx[int, float64], _, last, _ uint64) error {
		_, err := tx.RemoveLabel(ctx, last, "N")
		return err
	}
	create := func(ctx context.Context, tx *paged.Tx[int, float64], hub, last, _ uint64) error {
		_, err := tx.CreateRel(ctx, hub, last, "R", 0, nil)
		return err
	}
	const dense = 600 // the relationships are in a tree of their own
	for _, tc := range []struct {
		name   string
		a, b   step
		degree int
		both   bool
		rels   int64 // added by both
	}{
		{"labels of the two ends", relabel, relabelLast, 1, true, 0},
		{"labels of the two ends, dense", relabel, relabelLast, dense, true, 0},
		{"new relationship at a dense node", relabel, create, dense, true, 1},
		{"deleted relationship at a dense node", relabel, func(ctx context.Context, tx *paged.Tx[int, float64], _, _, rel uint64) error {
			return tx.DeleteRel(ctx, rel)
		}, dense, true, -1},
		{"new relationship in the record of the node", relabel, create, 1, false, 0},
		{"new relationship at the other end", relabelLast, create, dense, false, 0},
	} {
		for _, swap := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/swap=%v", tc.name, swap), func(t *testing.T) {
				testfw.Begin(t)
				ctx := t.Context()
				g := open4247(t, 0)
				hub, last, rel := hub4247(t, g, tc.degree)
				steps := []step{tc.a, tc.b}
				if swap {
					slices.Reverse(steps)
				}
				txs := []*paged.Tx[int, float64]{begin4247(t, g), begin4247(t, g)}
				for i, do := range steps {
					if err := do(ctx, txs[i], hub, last, rel); err != nil && (tc.both || !errors.Is(err, mvcc.ErrSerializationConflict)) {
						t.Fatal(err)
					}
				}
				ok := 0
				for _, tx := range txs {
					switch err := tx.Commit(ctx); {
					case err == nil:
						ok++
					case !errors.Is(err, mvcc.ErrSerializationConflict):
						t.Fatal(err)
					}
				}
				if want := map[bool]int{true: 2, false: 1}[tc.both]; ok != want {
					t.Fatalf("%d of the two transactions committed, want %d", ok, want)
				}
				if !tc.both {
					return
				}
				tx := begin4247(t, g)
				defer func() { _ = tx.Rollback(ctx) }() // it read only
				n, exact, err := g.Components().Kernel.Counts(tx.Snapshot(), nil).Relationships(ctx, count.AnyType)
				if want := int64(tc.degree) + tc.rels; err != nil || !exact || n != want {
					t.Errorf("%d relationships, %v, %v, want %d", n, exact, err, want)
				}
			})
		}
	}
}

// TestDeleteOfAnEndConflicts_4247: a transaction that deletes a node and one that gives it a
// relationship never both commit. No check of labels at the commit stands behind the claims any more.
func TestDeleteOfAnEndConflicts_4247(t *testing.T) {
	testfw.Begin(t)
	for _, degree := range []int{0, 600} {
		for _, order := range []string{"delete, create", "create, delete", "delete commits first", "create commits first"} {
			t.Run(fmt.Sprintf("degree=%d/%s", degree, order), func(t *testing.T) {
				testfw.Begin(t)
				ctx := t.Context()
				g := open4247(t, 0)
				hub, _, _ := hub4247(t, g, degree)
				other, _, _ := hub4247(t, g, 0)
				del, ins := begin4247(t, g), begin4247(t, g)
				failed, ended := map[*paged.Tx[int, float64]]error{}, map[*paged.Tx[int, float64]]bool{}
				remove := func() { failed[del] = del.DetachDeleteNode(ctx, hub) }
				create := func() { _, failed[ins] = ins.CreateRel(ctx, hub, other, "R", 0, nil) }
				commit := func(tx *paged.Tx[int, float64]) { failed[tx], ended[tx] = tx.Commit(ctx), true }
				switch order {
				case "delete, create":
					remove()
					create()
				case "create, delete":
					create()
					remove()
				case "delete commits first":
					remove()
					commit(del)
					create()
				case "create commits first":
					create()
					commit(ins)
					remove()
				}
				ok := 0
				for _, tx := range []*paged.Tx[int, float64]{del, ins} {
					if failed[tx] == nil && !ended[tx] {
						commit(tx)
					}
					switch err := failed[tx]; {
					case err == nil:
						ok++
					case !errors.Is(err, mvcc.ErrSerializationConflict):
						t.Errorf("refused with %v, want a serialization conflict", err)
					}
					if !ended[tx] {
						if err := tx.Rollback(ctx); err != nil {
							t.Error(err)
						}
					}
				}
				if ok != 1 {
					t.Errorf("%d of the two transactions committed, want 1", ok)
				}
			})
		}
	}
}

// retired4247 returns the keys of the counters by label pair that an earlier revision kept for a
// relationship (:a)-[:rt]->(:b) (docs/storage-format-v1.md §12.7).
func retired4247(a, rt, b uint32) []count.Key {
	keys := make([]count.Key, 0, 6)
	for _, t := range []uint32{rt, count.AnyType} {
		sum := uint64(count.CounterDegreeSum)<<56 | uint64(t)<<24
		keys = append(keys,
			count.Key{sum | uint64(count.DirOut), uint64(a), 0},
			count.Key{sum | uint64(count.DirIn), uint64(b), 0},
			count.Key{uint64(count.CounterTriple)<<56 | uint64(t)<<24, uint64(a), uint64(b)})
	}
	return keys
}

// unmark4247 takes the feature flag out of the control file of the store in dir, as an earlier
// revision wrote it. keepTime leaves the modification time, by which an open knows the file.
func unmark4247(t *testing.T, dir string, keepTime bool) {
	t.Helper()
	path := filepath.Join(dir, "wal.control")
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path) //nolint:gosec // G304: a file of the test
	if err != nil {
		t.Fatal(err)
	}
	if !marked4247(t, dir) {
		t.Fatal("the store has no mark to take")
	}
	clear(b[32:40])
	binary.LittleEndian.PutUint32(b[252:], crc32.Checksum(b[:252], crc32.MakeTable(crc32.Castagnoli)))
	f, err := os.OpenFile(path, os.O_WRONLY, 0) //nolint:gosec // G304: as above
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(b)
	at := fi.ModTime()
	if !keepTime {
		at = at.Add(time.Second)
	}
	if err := errors.Join(err, f.Close(), os.Chtimes(path, at, at)); err != nil {
		t.Fatal(err)
	}
}

// marked4247 reports whether the control file of the store in dir says that its counters by
// label pair are stale.
func marked4247(t *testing.T, dir string) bool {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "wal.control")) //nolint:gosec // G304: a file of the test
	if err != nil {
		t.Fatal(err)
	}
	return b[32]&1 != 0
}

// TestOpenOfAStoreWithPairCounters_4247: a store whose COUNTS tree and whose log hold counters by
// label pair is opened after a crash, as a copy of it, and after a clean close. Its other counters
// are right, the old ones are never answered, changed or taken for damage, and the control file refuses
// the store to an earlier revision before the first commit.
func TestOpenOfAStoreWithPairCounters_4247(t *testing.T) {
	testfw.Begin(t)
	for _, how := range []string{"crashed", "copied", "closed"} {
		t.Run(how, func(t *testing.T) {
			env := testfw.Begin(t)
			ctx := t.Context()
			s := storetest.Open[int, int64](t, env, storetest.WithBackend(storetest.BackendOS), storetest.WithTune(func(o *paged.Options) {
				o.CheckpointInterval, o.CheckpointWALBytes = 1000*time.Hour, 1<<40 // the log keeps what no checkpoint of the test folds
			}))
			if !marked4247(t, s.Dir()) {
				t.Fatal("a new store does not say that it has no counters by label pair")
			}
			var a, b, rel uint64
			var old []count.Key
			entry := uint64(10) // what the tree holds of each old counter
			// connect adds n relationships, with the deltas of the earlier revision.
			connect := func(n int) {
				t.Helper()
				g := s.Graph()
				tx, err := g.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if a == 0 {
					if a, err = tx.CreateNode(ctx, []string{"A"}, []paged.Property{{Key: "p", Value: value.Int64Value(1)}}); err != nil {
						t.Fatal(err)
					}
					if b, err = tx.CreateNode(ctx, []string{"B"}, nil); err != nil {
						t.Fatal(err)
					}
				}
				for range n {
					if rel, err = tx.CreateRel(ctx, a, b, "R", 1, nil); err != nil {
						t.Fatal(err)
					}
				}
				if old == nil {
					var ids [3]uint32
					for i, k := range []record.TokenKind{record.TokenLabel, record.TokenRelType, record.TokenLabel} {
						id, ok, err := g.Tokens().Lookup(ctx, k, []string{"A", "R", "B"}[i])
						if err != nil || !ok {
							t.Fatalf("token %d: %v, %v", i, ok, err)
						}
						ids[i] = id
					}
					old = retired4247(ids[0], ids[1], ids[2])
				}
				for _, k := range old {
					tx.CountDeltas().Add(k, int64(n))
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			}
			// verify checks the counters against rels, and the entries of the old ones, which stay
			// as the last fold of the earlier revision left them.
			verify := func(when string, rels int64) {
				t.Helper()
				g := s.Graph()
				tx, err := g.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(ctx) }() // it read only
				cc := g.Components().Kernel.Counts(tx.Snapshot(), nil)
				if n, exact, err := cc.Relationships(ctx, count.AnyType); err != nil || !exact || n != rels {
					t.Errorf("%s: %d relationships, %v, %v, want %d", when, n, exact, err, rels)
				}
				if n, exact, err := cc.Nodes(ctx, count.AnyLabel); err != nil || !exact || n != 2 {
					t.Errorf("%s: %d nodes, %v, %v, want 2", when, n, exact, err)
				}
				tree, err := g.Components().Directory.Open(ctx, btree.TreeCounts)
				if err != nil {
					t.Fatal(err)
				}
				for _, k := range old {
					if n, exact, err := cc.Count(ctx, k); err != nil || exact {
						t.Errorf("%s: retired counter %v answers %d, %v", when, k, n, err)
					}
					kb := k.Bytes()
					v, _, found, err := tree.Get(ctx, kb[:], nil)
					if err != nil || !found || binary.LittleEndian.Uint64(v) != entry {
						t.Errorf("%s: entry of retired counter %v: % x, %v, %v, want the count %d", when, k, v, found, err, entry)
					}
				}
			}
			connect(10)
			if err := s.Graph().Components().Checkpoint.RunOnce(ctx); err != nil { // into the tree
				t.Fatal(err)
			}
			connect(5)           // in the log alone
			if how == "closed" { // the next open takes no checkpoint, which would write the mark
				entry = 15
				if err := s.Close(ctx); err != nil {
					t.Fatal(err)
				}
			} else {
				s.Crash(storetest.CrashProcess)
			}
			unmark4247(t, s.Dir(), how != "copied")

			if err := s.Reopen(ctx); err != nil {
				t.Fatal(err)
			}
			if !marked4247(t, s.Dir()) {
				t.Error("an earlier revision would open the store and believe the counters")
			}
			verify("opened", 15)
			if err := s.Graph().Update(ctx, func(tx *paged.Tx[int, int64]) error {
				if _, err := tx.RemoveLabel(ctx, a, "A"); err != nil {
					return err
				}
				return tx.DeleteRel(ctx, rel)
			}); err != nil {
				t.Fatal(err)
			}
			if err := s.Graph().Components().Checkpoint.RunOnce(ctx); err != nil {
				t.Fatal(err)
			}
			verify("written", 14)
			if err := s.Close(ctx); err != nil {
				t.Fatal(err)
			}
			check3996(t, osInput3996(s.Dir()))
			if err := s.Reopen(ctx); err != nil {
				t.Fatal(err)
			}
			verify("reopened", 14)
			if err := s.Close(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}
