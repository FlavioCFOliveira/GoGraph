package paged_test

// An index build leaves its second scan out when nobody has committed since the snapshot of the
// first one, and only then (rmp #4019).

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

const values4019 = 12 // of the property p

func open4019(t testing.TB, hooks *commithold.Hooks) *paged.Graph[int, int64] {
	t.Helper()
	g, err := paged.OpenInMemory(context.Background(), paged.Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()},
		&paged.Options{PageCacheBytes: 8 << 20, CommitHooks: hooks})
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

func p4019(v int) []paged.Property {
	return []paged.Property{{Key: "p", Value: value.Int64Value(int64(v))}}
}

func nodes4019(t testing.TB, g *paged.Graph[int, int64], n int) []uint64 {
	t.Helper()
	ids := make([]uint64, n)
	if err := g.Update(context.Background(), func(tx *paged.Tx[int, int64]) (err error) {
		for i := range ids {
			if ids[i], err = tx.CreateNode(context.Background(), []string{"X"}, p4019(i%values4019)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return ids
}

func create4019(ctx context.Context, g *paged.Graph[int, int64]) (uint32, error) {
	return g.CreateIndex(ctx, paged.IndexSpec{Name: "x", Token: "X", PropKey: "p", Entity: record.SchemaNodes, Kind: 2})
}

// check4019 compares the index on (:X {p}) with a scan of the nodes at one snapshot, and returns
// the number of nodes with a value.
func check4019(t *testing.T, g *paged.Graph[int, int64]) int {
	t.Helper()
	ctx := t.Context()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c := g.Components()
	label, _, err := c.Tokens.Lookup(ctx, record.TokenLabel, "X")
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := c.Tokens.Lookup(ctx, record.TokenPropKey, "p")
	if err != nil {
		t.Fatal(err)
	}
	s := tx.Snapshot()
	want := make([][]uint64, values4019)
	nc, pc := c.Kernel.NodeCursor(), c.Kernel.PropertyCursor()
	defer nc.Close()
	defer pc.Close()
	n := 0
	for nc.Scan(ctx, s, 0, 0); nc.Next(); {
		has, err := nc.HasLabel(label)
		if err == nil && has {
			if err = nc.Properties(pc); err == nil {
				has, err = pc.Find(key)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		if has {
			v, _ := pc.Int64()
			want[v] = append(want[v], nc.ID())
			n++
		}
	}
	if err := nc.Err(); err != nil {
		t.Fatal(err)
	}
	p, ok := c.Kernel.FindIndex(s, index.EntityNode, label, key)
	if !ok {
		t.Fatal("the index is not in use")
	}
	sc := c.Kernel.IndexSeekCursor()
	defer sc.Close()
	for v := range want {
		var got []uint64
		for sc.SeekEqual(ctx, s, p, value.Int64Value(int64(v))); sc.Next(); {
			got = append(got, sc.ID())
		}
		if err := sc.Err(); err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		if !slices.Equal(got, want[v]) {
			t.Fatalf("the index has %v under %d, the nodes %v", got, v, want[v])
		}
	}
	return n
}

// hookedCtx4019 runs do at every look at the context.
type hookedCtx4019 struct {
	context.Context //nolint:containedctx // a context itself
	do              func()
}

func (c hookedCtx4019) Err() error {
	c.do()
	return c.Context.Err()
}

// TestIndexBuildOverOneWriter_4019: a transaction writes before the index is registered, so it does
// not maintain it, and commits while the build reads, or ends after the state transaction of the
// build: by a commit, or not.
func TestIndexBuildOverOneWriter_4019(t *testing.T) {
	testfw.Begin(t)
	for _, end := range []string{"early commit", "commit", "rollback"} {
		t.Run(end, func(t *testing.T) {
			ctx := t.Context()
			var (
				g      *paged.Graph[int, int64]
				tx     *paged.Tx[int, int64]
				id     uint64
				commit int // of the build; 0 outside
				inHook bool
				looks  int // at the context of the build, after the fence
			)
			g = open4019(t, &commithold.Hooks{AfterPublish: func(uint64, uint64) {
				if commit == 0 || inHook {
					return
				}
				inHook = true
				defer func() { inHook = false }()
				var err error
				commit++
				switch commit {
				case 3: // the fence: the build has not read yet
					if tx, err = g.Begin(ctx); err == nil {
						err = tx.SetNodeProperty(ctx, id, "p", value.Int64Value(7))
					}
				case 4: // the state transaction, behind the registration
					switch end {
					case "commit":
						err = tx.Commit(ctx)
					case "rollback":
						err = tx.Rollback(ctx)
					}
				}
				if err != nil {
					t.Error(err)
				}
			}})
			id = nodes4019(t, g, 3000)[0]
			commit = 1
			_, err := create4019(hookedCtx4019{ctx, func() {
				if inHook || commit != 3 || end != "early commit" {
					return
				}
				// The scan looks at every page, most of them after it has passed the node.
				looks++
				if looks == 12 {
					inHook = true
					defer func() { inHook = false }()
					if err := tx.Commit(ctx); err != nil {
						t.Error(err)
					}
				}
			}}, g)
			last := commit
			if commit = 0; err != nil {
				t.Fatal(err)
			}
			// The definition, the fence, the state, one batch where there is an entry to add, the end.
			if want := map[string]int{"early commit": 6, "commit": 6, "rollback": 5}[end]; last != want {
				t.Fatalf("%d commits, not %d: the hook did not meet the steps it was made for", last-1, want-1)
			}
			check4019(t, g)
		})
	}
}

// TestIndexBuildBesideWriters_4019: what the index holds when its build ends is what the nodes
// hold, whatever writers have done meanwhile.
func TestIndexBuildBesideWriters_4019(t *testing.T) {
	env := testfw.Begin(t)
	g := open4019(t, nil)
	ids := nodes4019(t, g, 3000)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var wg sync.WaitGroup
	errAbort := errors.New("abort")
	for range 3 {
		r := env.Fork()
		wg.Go(func() {
			for ctx.Err() == nil {
				err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
					for range 1 + r.IntN(4) {
						id := ids[r.IntN(len(ids))]
						var err error
						switch r.IntN(6) {
						case 0:
							_, err = tx.RemoveNodeProperty(ctx, id, "p")
						case 1:
							_, err = tx.RemoveLabel(ctx, id, "X")
						case 2:
							_, err = tx.AddLabel(ctx, id, "X")
						default:
							err = tx.SetNodeProperty(ctx, id, "p", value.Int64Value(r.Int64N(values4019)))
						}
						if err != nil {
							return err
						}
					}
					if r.IntN(4) == 0 {
						return errAbort
					}
					return nil
				})
				if err != nil && ctx.Err() == nil && !errors.Is(err, errAbort) {
					t.Error(err)
					return
				}
			}
		})
	}
	entries := 0
	for range 15 {
		id, err := create4019(t.Context(), g)
		if err != nil {
			t.Fatal(err)
		}
		entries += check4019(t, g)
		if err := g.Update(t.Context(), func(tx *paged.Tx[int, int64]) error { return tx.DropSchema(t.Context(), id) }); err != nil {
			t.Fatal(err)
		}
	}
	stop()
	wg.Wait()
	if entries < 5000 {
		t.Errorf("%d entries: the test shows little", entries)
	}
}

// TestQuietIndexBuildReadsOnce_4019: nobody writes, and the build reads each node once.
func TestQuietIndexBuildReadsOnce_4019(t *testing.T) {
	testfw.Begin(t)
	const nodes = 4000
	g := open4019(t, nil)
	nodes4019(t, g, nodes)
	pager := g.Components().Pager
	fewest := ^uint64(0) // purge and the checkpointer read pages too
	for range 5 {
		before := pager.Stats()
		id, err := create4019(t.Context(), g)
		if err != nil {
			t.Fatal(err)
		}
		after := pager.Stats()
		fewest = min(fewest, after.Hits+after.Faults-before.Hits-before.Faults)
		if n := check4019(t, g); n != nodes {
			t.Fatalf("%d entries", n)
		}
		if err := g.Update(t.Context(), func(tx *paged.Tx[int, int64]) error { return tx.DropSchema(t.Context(), id) }); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d page reads for %d nodes", fewest, nodes)
	if fewest > nodes*3/2 {
		t.Errorf("%d page reads for %d nodes", fewest, nodes)
	}
}
