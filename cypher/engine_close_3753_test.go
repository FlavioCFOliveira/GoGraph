package cypher_test

// engine_close_3753_test.go — rmp #3753: Engine.Close closes the graph only
// when the graph is in-memory. A store-owned graph (store.Open) is closed by
// its store.DB alone, so closing one engine leaves every other engine over the
// same store working; an in-memory graph is released by its engine's Close.
//
// Layer: short.

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

// closeTestTimeout bounds the engine work of one #3753 test.
const closeTestTimeout = 2 * time.Minute

// closeTestExec runs q in its own transaction and drains it.
func closeTestExec(ctx context.Context, eng *cypher.Engine, q string) error {
	res, err := eng.RunInTx(ctx, q, nil)
	if err != nil {
		return err
	}
	for res.Next() {
	}
	return errors.Join(res.Err(), res.Close())
}

// closeTestCount runs a one-row integer read through eng.
func closeTestCount(ctx context.Context, eng *cypher.Engine, q string) (int64, error) {
	res, err := eng.Run(ctx, q, nil)
	if err != nil {
		return 0, err
	}
	var n int64
	if res.Next() {
		v, ok := res.ValueAt(0).(expr.IntegerValue)
		if !ok {
			return 0, errors.Join(errors.New("count is not an integer"), res.Close())
		}
		n = int64(v)
	}
	return n, errors.Join(res.Err(), res.Close())
}

// TestEngineCloseKeepsStoreOwnedGraph_3753: two engines over one store-backed
// graph; closing the first (once or twice, drawn) leaves the graph open, and
// both engines still commit a write and read it back.
func TestEngineCloseKeepsStoreOwnedGraph_3753(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), closeTestTimeout)
	defer cancel()
	s := storetest.Open[string, float64](t, env)
	g := s.Opened().Graph()
	if g.InMemory() {
		t.Fatal("a store.Open graph reports InMemory")
	}
	first, second := cypher.NewEngine(g), cypher.NewEngine(g)
	if err := closeTestExec(ctx, first, "CREATE (:Before)"); err != nil {
		t.Fatalf("write before Close: %v", err)
	}
	for range 1 + env.Rand().IntN(2) {
		if err := first.Close(); err != nil {
			t.Fatalf("Engine.Close: %v", err)
		}
	}
	if err := closeTestExec(ctx, second, "CREATE (:After)"); err != nil {
		t.Fatalf("the other engine's write after Close: %v", err)
	}
	for name, eng := range map[string]*cypher.Engine{"closed engine": first, "other engine": second} {
		n, err := closeTestCount(ctx, eng, "MATCH (n) WHERE n:Before OR n:After RETURN count(n)")
		if err != nil {
			t.Fatalf("%s read after Close: %v", name, err)
		}
		if n != 2 {
			t.Fatalf("%s read %d nodes after Close, want 2", name, n)
		}
	}
	if err := second.Close(); err != nil {
		t.Fatalf("second Engine.Close: %v", err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("store close: %v", err)
	}
}

// TestEngineCloseReleasesInMemoryGraph_3753: Engine.Close of an engine over an
// lpg.New graph closes the graph — its temporary store directory is deleted and
// a later statement fails with lpg.ErrClosed — and the per-test goroutine
// check of testfw.Begin finds none of the engine's goroutines left.
func TestEngineCloseReleasesInMemoryGraph_3753(t *testing.T) {
	testfw.Begin(t).Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), closeTestTimeout)
	defer cancel()
	g, err := lpg.New[string, float64](lpg.Config{PageCacheBytes: 4 << 20}, codec.String(), codec.Float64Weight())
	if err != nil {
		t.Fatalf("lpg.New: %v", err)
	}
	t.Cleanup(func() { _ = g.Close() }) // idempotent: returns Engine.Close's result once the test closed it
	if !g.InMemory() {
		t.Fatal("an lpg.New graph does not report InMemory")
	}
	pg, ok := g.Backend().(*paged.Graph[string, float64])
	if !ok {
		t.Fatalf("lpg.New backend is %T, want *paged.Graph", g.Backend())
	}
	dir := pg.Components().Dir
	eng := cypher.NewEngine(g)
	if err := closeTestExec(ctx, eng, "CREATE (:Probe)"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("Engine.Close: %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("in-memory store directory %s after Engine.Close: stat err %v, want not exist", dir, err)
	}
	if err := closeTestExec(ctx, eng, "CREATE (:Late)"); !errors.Is(err, lpg.ErrClosed) {
		t.Fatalf("write after Engine.Close: %v, want lpg.ErrClosed", err)
	}
}
