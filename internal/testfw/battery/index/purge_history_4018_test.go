package index_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// hotValues is the number of values the hot entities take: few, so that a value returns
// while an older version with it is being purged.
const hotValues = 12

// indexDiffers compares, at snapshot s, what the property index and the token index of
// kind ent find with a scan of the records, and describes the first difference.
func indexDiffers(ctx context.Context, g *graphT, s mvcc.Snapshot, ent index.Entity, token, key uint32) (string, error) {
	want, err := holders(ctx, g, s, ent, token, key)
	if err != nil {
		return "", err
	}
	idx, ok := g.Kernel().FindIndex(s, ent, token, key)
	if !ok {
		return "", nil // the snapshot is older than the index
	}
	sc := g.Kernel().IndexSeekCursor()
	defer sc.Close()
	for v := range int64(hotValues) {
		var got, held []uint64
		for sc.SeekEqual(ctx, s, idx, value.Int64Value(v)); sc.Next(); {
			got = append(got, sc.ID())
		}
		if err := sc.Err(); err != nil {
			return "", err
		}
		for id, w := range want {
			if w == v {
				held = append(held, id)
			}
		}
		slices.Sort(got)
		slices.Sort(held)
		if !slices.Equal(got, held) {
			return fmt.Sprintf("entity kind %d, value %d at %d: the index finds %v, a scan %v", ent, v, s.StartTS, got, held), nil
		}
	}
	return "", nil
}

// labelDiffers compares, at snapshot s, the nodes the token index finds for label with
// the ones a scan of the records finds.
func labelDiffers(ctx context.Context, g *graphT, s mvcc.Snapshot, label uint32) (string, error) {
	var got, want []uint64
	tc := g.Components().Indexes.Labels().Scan(ctx, label, 0, 0, s)
	defer tc.Close()
	for tc.Next() {
		got = append(got, tc.ID())
	}
	nc := g.Kernel().NodeCursor()
	defer nc.Close()
	for nc.Scan(ctx, s, 0, 0); nc.Next(); {
		has, err := nc.HasLabel(label)
		if err != nil {
			return "", err
		}
		if has {
			want = append(want, nc.ID())
		}
	}
	if err := errors.Join(tc.Err(), nc.Err()); err != nil {
		return "", err
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		return fmt.Sprintf("label at %d: the index finds %v, a scan %v", s.StartTS, got, want), nil
	}
	return "", nil
}

// hotWriter changes a few entities again and again.
type hotWriter struct {
	g           *graphT
	r           *rand.Rand
	nodes, rels []uint64
}

var errOnPurpose = errors.New("rolled back on purpose")

// step commits or rolls back one transaction with one to three changes.
func (w *hotWriter) step(ctx context.Context) error {
	r := w.r
	abort := r.IntN(4) == 0
	nodes, rels := slices.Clone(w.nodes), slices.Clone(w.rels)
	val := func() value.PropertyValue { return value.Int64Value(r.Int64N(hotValues)) }
	props := func() []paged.Property { return []paged.Property{{Key: "v", Value: val()}} }
	err := w.g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		copy(nodes, w.nodes)
		copy(rels, w.rels)
		for range 1 + r.IntN(3) {
			i := r.IntN(len(nodes))
			var err error
			switch op := r.IntN(40); {
			case op < 16:
				err = tx.SetNodeProperty(ctx, nodes[i], "v", val())
			case op < 26:
				err = tx.SetRelProperty(ctx, rels[i], "v", val())
			case op < 29:
				_, err = tx.RemoveNodeProperty(ctx, nodes[i], "v")
			case op < 31:
				_, err = tx.RemoveRelProperty(ctx, rels[i], "v")
			case op < 34:
				_, err = tx.RemoveLabel(ctx, nodes[i], "X")
			case op < 39:
				_, err = tx.AddLabel(ctx, nodes[i], "X")
			default: // delete the node with its relationship, and create both again
				if err := tx.DetachDeleteNode(ctx, nodes[i]); err != nil {
					return err
				}
				if nodes[i], err = tx.CreateNode(ctx, []string{"X"}, props()); err != nil {
					return err
				}
				rels[i], err = tx.CreateRel(ctx, nodes[i], nodes[i], "X", 1, props())
			}
			if err != nil {
				return err
			}
		}
		if abort {
			return errOnPurpose
		}
		return nil
	})
	if errors.Is(err, errOnPurpose) {
		return nil
	}
	if err == nil {
		w.nodes, w.rels = nodes, rels
	}
	return err
}

// heldSnapshot is an open snapshot.
type heldSnapshot struct {
	s     mvcc.Snapshot
	close func()
}

// TestPurgeKeepsWhatSnapshotsSee_4018 changes a few entities without pause, with values
// that return to an earlier one, deletes and rollbacks, while purge runs and snapshots
// open and close in any order. At every open snapshot the indexes find what a scan
// finds: purge learns which entries newer versions hold from histories it keeps
// (store/index/history.go), and one entry removed too early is a row a query misses.
// The close of the store checks that no entry is left over either.
func TestPurgeKeepsWhatSnapshotsSee_4018(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	s := storetest.Open[string, int64](t, env)
	g := s.Graph()
	w := &hotWriter{g: g, r: env.Fork()}
	const hot = 3
	w.nodes, w.rels = loadCarriers(ctx, t, g, hot, func(int) bool { return true })
	for _, ent := range []index.Entity{index.EntityNode, index.EntityRel} {
		if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: fmt.Sprintf("x%d", ent), Token: "X", PropKey: "v", Entity: schemaEntity(ent), Kind: 2}); err != nil {
			t.Fatal(err)
		}
	}
	label, _ := tokenID(ctx, t, g, record.TokenLabel, "X")
	typ, _ := tokenID(ctx, t, g, record.TokenRelType, "X")
	key, _ := tokenID(ctx, t, g, record.TokenPropKey, "v")

	r := env.Fork()
	var open []heldSnapshot
	release := func(i int) {
		open[i].close()
		open = slices.Delete(open, i, i+1)
	}
	compare := func(step int) {
		for _, h := range open {
			for ent, token := range map[index.Entity]uint32{index.EntityNode: label, index.EntityRel: typ} {
				diff, err := indexDiffers(ctx, g, h.s, ent, token, key)
				if err != nil {
					t.Fatal(err)
				}
				if diff == "" && ent == index.EntityNode {
					if diff, err = labelDiffers(ctx, g, h.s, label); err != nil {
						t.Fatal(err)
					}
				}
				if diff != "" {
					t.Fatalf("step %d, %d snapshots open: %s", step, len(open), diff)
				}
			}
		}
	}

	// A second index that comes and goes changes the catalogue the histories belong to.
	var ddl sync.WaitGroup
	stop := make(chan struct{})
	ddl.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			id, err := g.CreateIndex(ctx, paged.IndexSpec{Name: fmt.Sprintf("other%d", i), Token: "X", PropKey: "w", Entity: record.SchemaNodes, Kind: 2})
			if err == nil {
				err = g.Update(ctx, func(tx *paged.Tx[string, int64]) error { return tx.DropSchema(ctx, id) })
			}
			if err != nil {
				t.Errorf("index %d: %v", i, err)
				return
			}
		}
	})
	defer closeStore(ctx, t, s)
	defer func() {
		close(stop)
		for len(open) > 0 {
			release(0) // a schema change waits for older snapshots
		}
		ddl.Wait()
	}()

	const steps = 3000
	for i := range steps {
		if err := w.step(ctx); err != nil && !errors.Is(err, mvcc.ErrSerializationConflict) {
			t.Fatalf("step %d: %v", i, err)
		}
		switch n := r.IntN(100); {
		case n < 4 && len(open) < 6:
			rv, done := readView(t, g)
			open = append(open, heldSnapshot{rv.Snapshot(), done})
		case n < 6 && len(open) > 0:
			// Often the oldest, on which purge waits: it then has a long chain to do.
			i := 0
			if r.IntN(3) == 0 {
				i = r.IntN(len(open))
			}
			release(i)
		case n < 16:
			compare(i)
		}
	}
	compare(steps)
}
