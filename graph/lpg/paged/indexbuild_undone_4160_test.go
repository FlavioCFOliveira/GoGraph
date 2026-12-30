package paged_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

type g4160 = paged.Graph[int, int64]
type tx4160 = paged.Tx[int, int64]

// slowCtx4160 is a context whose looks take a little while the gate is up, and stop while pause is.
type slowCtx4160 struct {
	context.Context //nolint:containedctx // a context itself
	gate, pause     atomic.Bool
}

func (c *slowCtx4160) Err() error {
	for c.pause.Load() {
		time.Sleep(50 * time.Microsecond)
	}
	if c.gate.Load() {
		time.Sleep(20 * time.Microsecond)
	}
	return c.Context.Err()
}

func entry4160(t *testing.T, g *g4160, tree uint32, v int64, id uint64) bool {
	t.Helper()
	tr, err := g.Components().Directory.Open(context.Background(), tree)
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := index.AppendEntryKey(nil, value.Int64Value(v), id)
	if err != nil {
		t.Fatal(err)
	}
	_, _, ok, err := tr.Get(context.Background(), key, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func until4160(t *testing.T, what string, f func() bool) bool {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); !f(); {
		if time.Now().After(end) {
			t.Errorf("setup: never %s", what)
			return false
		}
	}
	return true
}

func tree4160(t *testing.T, g *g4160) uint32 {
	t.Helper()
	for d, err := range g.Components().Schema.All(context.Background()) {
		if err != nil {
			t.Fatal(err)
		}
		return d.TreeID
	}
	return 0
}

// TestRolledBackBatchLosesNoEntry_4160: a batch of the check of a UNIQUE constraint adds the entry (1, e). A writer that sets e back to 1 finds it
// there. The batch rolls back, because of a blocker behind, and takes the entry away. It runs again at a
// snapshot that does not see the writer: held = another commit keeps the writer invisible; otherwise the
// writer commits by itself between the snapshot and the look at e.
func TestRolledBackBatchLosesNoEntry_4160(t *testing.T) {
	for _, mode := range []string{"control", "held"} {
		t.Run(mode, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			var (
				g        *g4160
				unblock  = make(chan struct{})
				ids      []uint64
				step     atomic.Int64
				hold     atomic.Bool
				heldCh   = make(chan struct{})
				release  = make(chan struct{})
				ready    = make(chan struct{})
				wg       sync.WaitGroup
				prepared atomic.Bool
			)
			step.Store(-1 << 40)
			set := func(tx *tx4160, id uint64, k string, v int64) error {
				return tx.SetNodeProperty(ctx, id, k, value.Int64Value(v))
			}
			hooks := &commithold.Hooks{
				AfterDurable: func(uint64, uint64) {
					if hold.CompareAndSwap(true, false) {
						close(heldCh)
						<-release
					}
				},
				AfterPublish: func(uint64, uint64) {
					if step.Add(1) != 2 {
						return
					}
					// Behind the fence, so nothing waits for it.
					set6 := make(chan struct{})
					wg.Go(func() { // an operation of its own: the check waits for it, as it does not for an explicit transaction
						if err := g.Update(ctx, func(tx *tx4160) error {
							if err := set(tx, ids[1], "p", 6); err != nil {
								return err
							}
							close(set6)
							<-unblock
							return nil
						}); err != nil {
							t.Error(err)
						}
					})
					<-set6
					prepared.Store(true)
					close(ready)
				},
			}
			g = open4019(t, hooks)
			const n = 900
			if err := g.Update(ctx, func(tx *tx4160) error {
				ids = ids[:0]
				for i := range n {
					v := int64(1000 + i)
					switch i {
					case 0:
						v = 1 // e
					case 1, n - 1:
						v = 5 // that of ids[1] is on its way to 6
					}
					id, err := tx.CreateNode(ctx, []string{"X"}, []paged.Property{{Key: "p", Value: value.Int64Value(v)}})
					if err != nil {
						return err
					}
					ids = append(ids, id)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			slow := &slowCtx4160{Context: ctx}
			slow.gate.Store(true)
			step.Store(0)
			built := make(chan error, 1)
			go func() { built <- constraint4160(index.ConstraintUnique)(slow, g) }()
			<-ready
			tree := tree4160(t, g)
			e := ids[0]
			if !until4160(t, "is the entry of the batch there", func() bool { return entry4160(t, g, tree, 1, e) }) {
				return
			}
			slow.pause.Store(true)
			time.Sleep(5 * time.Millisecond)
			var back *tx4160
			if mode != "control" {
				if err := g.Update(ctx, func(tx *tx4160) error { return set(tx, e, "p", 9) }); err != nil {
					t.Fatal(err)
				}
				var err error
				if back, err = g.Begin(ctx); err == nil {
					err = set(back, e, "p", 1)
				}
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("the writer found the entry: %v", entry4160(t, g, tree, 1, e))
			}
			if !entry4160(t, g, tree, 1, e) {
				t.Error("setup: the batch had ended before")
			}
			slow.gate.Store(false)
			slow.pause.Store(false)
			until4160(t, "has the batch rolled back", func() bool { return !entry4160(t, g, tree, 1, e) })
			commit := func(tx *tx4160) {
				wg.Go(func() {
					if err := tx.Commit(context.Background()); err != nil {
						t.Error(err)
					}
				})
			}
			switch mode {
			case "held":
				early, err := g.Begin(ctx)
				if err == nil {
					err = set(early, ids[5], "other", 1)
				}
				if err != nil {
					t.Fatal(err)
				}
				hold.Store(true)
				commit(early)
				<-heldCh
				commit(back)
				time.Sleep(50 * time.Millisecond)
				slow.gate.Store(false)
				close(unblock)
				time.Sleep(200 * time.Millisecond)
				close(release)
			default:
				close(unblock)
			}
			wg.Wait()
			switch err := <-built; {
			case errors.Is(err, mvcc.ErrWaitBudgetExceeded):
				t.Skipf("the host is too slow for this order: the CREATE gave up: %v", err)
			case err != nil:
				t.Fatalf("CREATE CONSTRAINT: %v", err)
			}
			there := entry4160(t, g, tree, 1, e)
			derr := g.Update(ctx, func(tx *tx4160) error {
				_, err := tx.CreateNode(ctx, []string{"X"}, []paged.Property{{Key: "p", Value: value.Int64Value(1)}})
				return err
			})
			t.Logf("entry (1, e) there: %v; a second node with 1: %v", there, derr)
			if !there || derr == nil {
				t.Errorf("LOST: e holds 1, its entry is there: %v, and a second node with the value is refused: %v", there, derr != nil)
			}
		})
	}
}

// TestUniqueBesideWriters_4160: the same without any hook: writers move values under a UNIQUE constraint that is created again and again.
func TestUniqueBesideWriters_4160(t *testing.T) {
	env := testfw.Begin(t)
	g := open4019(t, nil)
	ctx := t.Context()
	const n = 300
	ids := make([]uint64, n)
	if err := g.Update(ctx, func(tx *tx4160) (err error) {
		for i := range ids {
			if ids[i], err = tx.CreateNode(ctx, []string{"X"}, []paged.Property{{Key: "p", Value: value.Int64Value(int64(10 * i))}}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	for w := range 6 {
		r := env.Fork()
		wg.Go(func() {
			for !stop.Load() {
				i := r.IntN(n/6)*6 + w // its own nodes
				if w < 4 {             // a node goes away from its value and back
					for _, v := range []int64{int64(10*i + 1), int64(10 * i)} {
						tx, err := g.Begin(ctx)
						if err != nil {
							t.Error(err)
							return
						}
						err = tx.SetNodeProperty(ctx, ids[i], "p", value.Int64Value(v))
						if r.IntN(2) == 0 {
							time.Sleep(time.Duration(r.IntN(300)) * time.Microsecond)
						}
						if err == nil {
							err = tx.Commit(ctx)
						} else {
							_ = tx.Rollback(ctx)
						}
						_ = err
					}
					continue
				}
				// two nodes exchange a value: the check of the constraint meets blockers
				j := (r.IntN(n/6))*6 + w
				if i == j {
					continue
				}
				for _, v := range []int64{int64(10*j + 3), int64(10 * i)} {
					if tx, err := g.Begin(ctx); err == nil {
						err = tx.SetNodeProperty(ctx, ids[i], "p", value.Int64Value(v))
						time.Sleep(time.Duration(r.IntN(500)) * time.Microsecond)
						if err == nil {
							err = tx.Commit(ctx)
						} else {
							_ = tx.Rollback(ctx)
						}
						_ = err
					}
				}
			}
		})
	}
	made, failed, lost := 0, 0, 0
	long := 2 * time.Second
	if testfw.Layer() >= testfw.Soak {
		long = 40 * time.Second
	}
	for end := time.Now().Add(long); time.Now().Before(end) && lost < 3; {
		id, err := g.CreateConstraint(ctx, paged.ConstraintSpec{Name: "x", Token: "X", PropKey: "p", Entity: record.SchemaNodes, Kind: index.ConstraintUnique})
		if err != nil {
			failed++
			continue
		}
		made++
		tree := tree4160(t, g)
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pc := g.Components().Kernel.PropertyCursor()
		key, _, err := g.Components().Tokens.Lookup(ctx, record.TokenPropKey, "p")
		if err != nil {
			t.Fatal(err)
		}
		for i, nid := range ids {
			if ok, err := pc.InitNode(ctx, tx.Snapshot(), nid); err != nil || !ok {
				t.Fatal(ok, err)
			}
			if ok, err := pc.Find(key); err != nil || !ok {
				t.Fatal(ok, err)
			}
			v, err := pc.Value()
			if err != nil {
				t.Fatal(err)
			}
			x, _ := v.Int64()
			if !entry4160(t, g, tree, x, nid) {
				lost++
				t.Errorf("LOST: constraint %d (%d made): node %d holds %d without an entry", id, made, i, x)
			}
		}
		pc.Close()
		_ = tx.Rollback(ctx)
		if err := g.Update(ctx, func(tx *tx4160) error { return tx.DropSchema(ctx, id) }); err != nil {
			t.Fatal(err)
		}
	}
	stop.Store(true)
	wg.Wait()
	t.Logf("made %d, failed %d, lost %d", made, failed, lost)
}

// TestCreatesOfOneName_4159: many CREATEs of one name, of one rule and of names of their own, with contexts that end, and a Close.
func TestCreatesOfOneName_4159(t *testing.T) {
	env := testfw.Begin(t)
	g := open4019(t, nil)
	nodes4019(t, g, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var other, exists atomic.Int64
	for round := range 40 {
		var won atomic.Int64
		var wg sync.WaitGroup
		for w := range 12 {
			short := time.Duration(env.Rand().IntN(8000)) * time.Microsecond
			wg.Go(func() {
				c := ctx
				if w%4 == 3 {
					var stop context.CancelFunc
					c, stop = context.WithTimeout(ctx, short)
					defer stop()
				}
				name := "x"
				if w%2 == 1 {
					name = fmt.Sprintf("n%d", w) // the same rule with another name
				}
				_, err := g.CreateConstraint(c, paged.ConstraintSpec{Name: name, Token: "X", PropKey: "p", Entity: record.SchemaNodes, Kind: index.ConstraintUnique})
				var ex *paged.SchemaExistsError
				switch {
				case err == nil:
					won.Add(1)
				case errors.As(err, &ex):
					exists.Add(1)
				case !errors.Is(err, context.DeadlineExceeded):
					other.Add(1)
					t.Errorf("round %d: %v", round, err)
				}
			})
		}
		wg.Wait()
		n := 0
		for d, err := range g.Components().Schema.All(ctx) {
			if err != nil {
				t.Fatal(err)
			}
			n++
			if err := g.Update(ctx, func(tx *tx4160) error { return tx.DropSchema(ctx, d.ID) }); err != nil {
				t.Error(err)
			}
		}
		if int64(n) != won.Load() || n > 1 {
			t.Errorf("round %d: %d definitions, %d successes", round, n, won.Load())
		}
	}
	if ctx.Err() != nil {
		t.Error("HANG")
	}
	t.Logf("exists %d", exists.Load())
	// Close while CREATEs queue.
	h := openPlain4160(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for {
				id, err := h.CreateIndex(context.Background(), paged.IndexSpec{Name: "x", Token: "X", PropKey: "p", Entity: record.SchemaNodes, Kind: 2})
				if errors.Is(err, paged.ErrClosed) {
					return
				}
				if err == nil {
					_ = h.Update(context.Background(), func(tx *tx4160) error { return tx.DropSchema(context.Background(), id) })
				}
			}
		})
	}
	time.Sleep(50 * time.Millisecond)
	if err := h.Close(context.Background()); err != nil {
		t.Logf("close: %v", err)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("HANG: a CREATE outlives Close")
	}
}

func openPlain4160(t *testing.T) *g4160 {
	t.Helper()
	h, err := paged.OpenInMemory(context.Background(), intConfig(), &paged.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return h
}
