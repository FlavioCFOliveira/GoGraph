package index_test

// Shared helpers: contexts, read views, tokens, purge waits and Cypher drains.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// opTimeout bounds the engine work of one test.
const opTimeout = 5 * time.Minute

// ctxFor returns a context bounded by opTimeout, cancelled at the test's end.
func ctxFor(tb testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	tb.Cleanup(cancel)
	return ctx
}

// closeStore closes the open incarnation of s and fails the test on error.
func closeStore[W any](ctx context.Context, t testing.TB, s *storetest.Store[string, W]) {
	t.Helper()
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close store: %v", err)
	}
}

// readView opens a snapshot of g and returns its paged read view and the
// release of the snapshot, which may be called more than once.
func readView[W any](t testing.TB, g *paged.Graph[string, W]) (*paged.ReadView[string, W], func()) {
	t.Helper()
	snap := g.BeginRead()
	rv, ok := g.PagedView(snap).(*paged.ReadView[string, W])
	if !ok || rv == nil {
		g.EndRead(snap)
		t.Fatal("PagedView of a BeginRead snapshot is not a *paged.ReadView")
	}
	var once sync.Once
	return rv, func() { once.Do(func() { g.EndRead(snap) }) }
}

// tokenID returns the token id of name, false when the token does not exist.
func tokenID[W any](ctx context.Context, t testing.TB, g *paged.Graph[string, W], kind record.TokenKind, name string) (uint32, bool) {
	t.Helper()
	id, ok, err := g.Tokens().Lookup(ctx, kind, name)
	if err != nil {
		t.Fatalf("token lookup %q: %v", name, err)
	}
	return id, ok
}

// awaitPurge commits one node and waits until purge of g has passed its
// commit, or fails after 30 s: every transaction committed before is purged.
func awaitPurge[W any](ctx context.Context, t testing.TB, g *paged.Graph[string, W]) {
	t.Helper()
	ts, err := g.UpdateTS(ctx, func(tx *paged.Tx[string, W]) error {
		_, err := tx.CreateNode(ctx, nil, nil)
		return err
	})
	if err != nil {
		t.Fatalf("purge marker commit: %v", err)
	}
	p := g.Components().Purger
	deadline := time.Now().Add(30 * time.Second)
	for p.PurgedThrough() < ts {
		if time.Now().After(deadline) {
			t.Fatalf("purge stuck at %d below %d (err %v)", p.PurgedThrough(), ts, p.Err())
		}
		p.Notify()
		time.Sleep(time.Millisecond)
	}
}

// liveSchemaNamed reports whether the committed schema of g holds a
// definition named name.
func liveSchemaNamed[W any](ctx context.Context, t testing.TB, g *paged.Graph[string, W], name string) bool {
	t.Helper()
	for def, err := range g.Components().Schema.All(ctx) {
		if err != nil {
			t.Fatalf("schema scan: %v", err)
		}
		if def.Name == name {
			return true
		}
	}
	return false
}

// newEngine returns a Cypher engine over s with engcfg-drawn options, closed
// at the test's end before the store's epilogue.
func newEngine(t *testing.T, env *testfw.Env, s *storetest.Store[string, float64]) *cypher.Engine {
	t.Helper()
	opts, _ := engcfg.New(t, env).Engine()
	eng := cypher.NewEngineWithOptions(s.Opened().Graph(), opts)
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	return eng
}

// closeAll closes the engines over s, then s. An engine's Close closes the
// store-backed graph it was built over (rmp #3753), so engines are
// closed only once every statement has run.
func closeAll(ctx context.Context, t testing.TB, s *storetest.Store[string, float64], engines ...*cypher.Engine) {
	t.Helper()
	for _, eng := range engines {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	}
	closeStore(ctx, t, s)
}

// runTx runs the write statement q in its own transaction and drains it.
func runTx(ctx context.Context, eng *cypher.Engine, q string) error {
	res, err := eng.RunInTx(ctx, q, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", q, err)
	}
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		return errors.Join(fmt.Errorf("%s: %w", q, err), res.Close())
	}
	return res.Close()
}

// rows runs the read statement q and returns its rows rendered as sorted text.
func rows(ctx context.Context, eng *cypher.Engine, q string) ([]string, error) {
	res, err := eng.Run(ctx, q, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", q, err)
	}
	var out []string
	for res.Next() {
		parts := make([]string, len(res.Columns()))
		for i := range parts {
			parts[i] = res.ValueAt(i).String()
		}
		out = append(out, strings.Join(parts, " | "))
	}
	if err := res.Err(); err != nil {
		return nil, errors.Join(fmt.Errorf("%s: %w", q, err), res.Close())
	}
	slices.Sort(out)
	return out, res.Close()
}

// mustTx runs q with runTx and fails the test on error.
func mustTx(ctx context.Context, t testing.TB, eng *cypher.Engine, q string) {
	t.Helper()
	if err := runTx(ctx, eng, q); err != nil {
		t.Fatal(err)
	}
}
