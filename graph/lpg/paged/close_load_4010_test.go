package paged_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

const (
	nodes4010   = 400
	writers4010 = 4
)

// load4010 is a store under load: goroutines read and write it until each meets the
// error of the closed store.
type load4010 struct {
	t     *testing.T
	pg    *paged.Graph[int, int64]
	g     *lpg.Graph[int, int64]
	acked [writers4010]atomic.Int64 // the last value each writer had acknowledged
	ops   atomic.Int64
}

func key4010(i int) string { return fmt.Sprintf("value of node %d", i) }

func (l *load4010) seed(ctx context.Context) error {
	return l.pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		var prev uint64
		for i := range nodes4010 {
			id, _, err := tx.CreateKeyedNode(ctx, i, []string{"L"}, []paged.Property{{Key: "k", Value: lpg.StringValue(key4010(i))}, {Key: "n", Value: lpg.Int64Value(0)}})
			if err != nil {
				return err
			}
			if i > 0 {
				if _, err := tx.CreateRel(ctx, prev, id, "R", int64(i), nil); err != nil {
					return err
				}
			}
			prev = id
		}
		return nil
	})
}

// run repeats op until it fails, and reports an error that is not that of a closed store.
func (l *load4010) run(wg *sync.WaitGroup, name string, op func() error) {
	wg.Go(func() {
		for {
			err := op()
			l.ops.Add(1)
			switch {
			case err == nil || errors.Is(err, mvcc.ErrSerializationConflict):
				continue
			case errors.Is(err, lpg.ErrClosed), errors.Is(err, graph.ErrViewClosed):
			default:
				l.t.Errorf("%s: %v does not match lpg.ErrClosed", name, err)
			}
			return
		}
	})
}

func (l *load4010) checkNode(i int, props map[string]lpg.PropertyValue) error {
	if s, _ := props["k"].String(); s != key4010(i) {
		return fmt.Errorf("node %d reads %v", i, props)
	}
	return nil
}

func (l *load4010) start(wg *sync.WaitGroup, env *testfw.Env) {
	ctx := context.Background()
	pick := func(r *rand.Rand) int { return writers4010 + r.IntN(nodes4010-writers4010) }
	for range 3 {
		r := env.Fork()
		l.run(wg, "NodePropertiesCtx", func() error {
			i := pick(r)
			props, err := l.g.NodePropertiesCtx(ctx, i)
			if err != nil {
				return err
			}
			return l.checkNode(i, props)
		})
		l.run(wg, "View.Nodes", func() error {
			v, err := l.pg.View(ctx)
			if err != nil {
				return err
			}
			defer v.Close()
			n := 0
			for range v.Nodes(ctx) {
				n++
			}
			if err := v.Err(); err != nil {
				return err
			}
			if n != nodes4010 {
				return fmt.Errorf("a scan saw %d nodes", n)
			}
			return nil
		})
	}
	// A cursor of the kernel at a snapshot that is registered nowhere.
	l.run(wg, "Kernel cursor", func() error {
		c := l.pg.Components()
		cur := c.Kernel.NodeCursor()
		defer cur.Close()
		cur.Scan(ctx, mvcc.Snapshot{StartTS: c.Clock.ReadTS()}, pagefile.FirstID, 0)
		n := 0
		for cur.Next() {
			n++
		}
		if err := cur.Err(); err != nil {
			return err
		}
		if n != nodes4010 {
			return fmt.Errorf("a cursor saw %d nodes", n)
		}
		return nil
	})
	for w := range writers4010 {
		next := int64(0)
		l.run(wg, "Update", func() error {
			next++
			err := l.pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
				id, _, err := tx.NodeID(ctx, w)
				if err != nil {
					return err
				}
				if err := tx.SetNodeProperty(ctx, id, "n", lpg.Int64Value(next)); err != nil {
					return err
				}
				return tx.SetNodeProperty(ctx, id, "m", lpg.Int64Value(next))
			})
			if err == nil {
				l.acked[w].Store(next)
			}
			return err
		})
	}
	built := 0
	l.run(wg, "CreateIndex", func() error {
		built++
		_, err := l.pg.CreateIndex(ctx, paged.IndexSpec{Name: fmt.Sprint("i", built), Token: "L", PropKey: fmt.Sprint("k", built%3), Entity: record.SchemaNodes, Kind: 2})
		if errors.Is(err, lpg.ErrClosed) || built > 6 {
			return lpg.ErrClosed // the store closed, or the builder has done its part
		}
		if errors.Is(err, pagefile.ErrStoreUnavailable) {
			return err
		}
		return nil // a second index over one property is refused
	})
}

// TestCloseUnderLoad_4010: CloseCtx that gives up waiting releases the store under running
// readers, writers, cursors and index builds. Each ends with an error that matches
// lpg.ErrClosed, no read gives another node's data, and the host survives: the page cache
// was unmapped under them. The store on disk opens again with every acknowledged commit.
func TestCloseUnderLoad_4010(t *testing.T) {
	env := testfw.Begin(t)
	cfg := paged.Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()}
	for round := range testfw.AtLeast(env.Rand(), 6) {
		ctx := t.Context()
		l := &load4010{t: t}
		dir := ""
		if round%2 == 0 {
			pg, err := paged.OpenInMemory(ctx, cfg, &paged.Options{PageCacheBytes: 1 << 20, Streams: 8})
			if err != nil {
				t.Fatal(err)
			}
			l.pg = pg
		} else {
			dir = filepath.Join(t.TempDir(), "db")
			o, err := store.OpenPagedCtx(ctx, dir, intStoreOptions(), smallPaged())
			if err != nil {
				t.Fatal(err)
			}
			l.pg = o.Paged()
		}
		l.g = lpgOf(l.pg)
		if err := l.seed(ctx); err != nil {
			t.Fatal(err)
		}
		forgotten, err := l.pg.Begin(ctx) // a transaction that nobody ends in time
		if err != nil {
			t.Fatal(err)
		}
		if _, err := forgotten.CreateNode(ctx, []string{"Forgotten"}, nil); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		l.start(&wg, env)
		for l.ops.Load() < 100 {
			time.Sleep(time.Millisecond)
		}
		cctx, cancel := context.WithTimeout(context.Background(), time.Duration(env.Rand().IntN(6))*time.Millisecond)
		if err := l.pg.Close(cctx); !errors.Is(err, paged.ErrTransactionsRemain) {
			t.Errorf("Close under load: %v", err)
		}
		cancel()
		wg.Wait()
		if err := forgotten.Commit(ctx); !errors.Is(err, lpg.ErrClosed) {
			t.Errorf("commit after Close: %v", err)
		}
		if dir != "" {
			l.reopen(dir)
		}
	}
}

// reopen opens the store again and compares it with what was acknowledged.
func (l *load4010) reopen(dir string) {
	t := l.t
	t.Helper()
	ctx := t.Context()
	o, err := store.OpenPagedCtx(ctx, dir, intStoreOptions(), smallPaged())
	if err != nil {
		t.Fatalf("open after the forced close: %v", err)
	}
	for w := range writers4010 {
		props, err := o.Graph().NodePropertiesCtx(ctx, w)
		n, _ := props["n"].Int64()
		m, _ := props["m"].Int64()
		if err != nil || n != m || n < l.acked[w].Load() {
			t.Errorf("node %d reads n=%d m=%d, %v; %d was acknowledged", w, n, m, err, l.acked[w].Load())
		}
	}
	if n, err := o.Paged().Order(ctx); err != nil || n != nodes4010 {
		t.Errorf("%d nodes after the reopen, %v", n, err)
	}
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatal(err)
	}
	rep, err := storecheck.Check(ctx, storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: dir}, storecheck.LevelCrossRef)
	if err != nil || !rep.OK() {
		t.Errorf("store check: %v, %v", rep, err)
	}
}

// TestScanWhileStoreCloses_4010: scans that are inside a page when the store goes end with
// an error that matches lpg.ErrClosed. The process died of an unexpected fault address.
func TestScanWhileStoreCloses_4010(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	for range 10 {
		pg, err := paged.OpenInMemory(ctx, paged.Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()},
			&paged.Options{PageCacheBytes: 4 << 20, Streams: 4})
		if err != nil {
			t.Fatal(err)
		}
		l := &load4010{t: t, pg: pg}
		if err := l.seed(ctx); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 6 {
			v, err := pg.View(ctx)
			if err != nil {
				t.Fatal(err)
			}
			wg.Go(func() {
				defer v.Close()
				for v.Err() == nil {
					for range v.Nodes(ctx) {
						l.ops.Add(1)
					}
				}
				if !errors.Is(v.Err(), lpg.ErrClosed) {
					t.Errorf("scan: %v", v.Err())
				}
			})
		}
		for l.ops.Load() < 1000 {
			time.Sleep(time.Millisecond)
		}
		closeNow4010(t, pg)
		wg.Wait()
	}
}

func closeNow4010(t *testing.T, pg *paged.Graph[int, int64]) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if err := pg.Close(ctx); !errors.Is(err, paged.ErrTransactionsRemain) {
		t.Errorf("Close under readers: %v", err)
	}
}

// TestWaitsEndWithClose_4010: an index build that waits for a transaction nobody ends, and a
// write that waits for a slot such transactions hold, end when Close gives up waiting. They
// waited for ever.
func TestWaitsEndWithClose_4010(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	pg, err := paged.OpenInMemory(ctx, paged.Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()},
		&paged.Options{PageCacheBytes: 1 << 20, Streams: 4})
	if err != nil {
		t.Fatal(err)
	}
	limit, _ := paged.AdmissionForTest(pg)
	for range limit {
		tx, err := pg.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.CreateNode(ctx, []string{"L"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	ended := make(chan error, 2)
	go func() {
		_, err := pg.CreateIndex(context.Background(), paged.IndexSpec{Name: "i", Token: "L", PropKey: "p", Entity: record.SchemaNodes, Kind: 2})
		ended <- err
	}()
	go func() {
		ended <- pg.Update(context.Background(), func(tx *paged.Tx[int, int64]) error {
			_, err := tx.CreateNode(context.Background(), []string{"L"}, nil)
			return err
		})
	}()
	time.Sleep(20 * time.Millisecond) // long enough for both to wait; a late one is refused
	cctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if err := pg.Close(cctx); !errors.Is(err, paged.ErrTransactionsRemain) {
		t.Errorf("Close: %v", err)
	}
	for range 2 {
		select {
		case err := <-ended:
			if !errors.Is(err, lpg.ErrClosed) {
				t.Errorf("a wait ended with %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("a wait did not end with the store")
		}
	}
}
