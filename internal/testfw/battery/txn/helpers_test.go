package txn_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// graphT is the store-backed graph of every test: string user keys and int64
// weights, the types storetest and the model driver default to.
type graphT = paged.Graph[string, int64]

// txT is a write transaction of graphT.
type txT = paged.Tx[string, int64]

// viewT is a read view of graphT.
type viewT = paged.ReadView[string, int64]

// opTimeout bounds the engine work of one test.
const opTimeout = 5 * time.Minute

// ctxFor returns a context bounded by opTimeout, cancelled at the test's end.
func ctxFor(tb testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	tb.Cleanup(cancel)
	return ctx
}

// snapView returns the shared read view of s, a snapshot g.BeginRead opened.
func snapView(t testing.TB, g *graphT, s *paged.Snapshot) *viewT {
	t.Helper()
	v, ok := g.PagedView(s).(*viewT)
	if !ok || v == nil {
		t.Fatal("PagedView of a BeginRead snapshot is not a *paged.ReadView")
	}
	return v
}

// assertModel compares the newest committed state of s's graph with model
// version v and fails the test, naming when, on a difference.
func assertModel(ctx context.Context, t *testing.T, s *storetest.Store[string, int64], v uint64, when string) {
	t.Helper()
	g := s.Graph()
	snap := g.BeginRead()
	defer g.EndRead(snap)
	if !model.AssertEqual(ctx, t, s.Model(), v, g, snap) {
		t.Fatalf("%s: the store differs from model version %d", when, v)
	}
}

// fingerprint renders the newest committed state of g's keyed nodes — labels,
// properties, outgoing relationships with their type and properties — as one
// sorted text, for tests that compare a state before and after an operation
// that must change nothing.
func fingerprint(ctx context.Context, t testing.TB, g *graphT) string {
	t.Helper()
	snap := g.BeginRead()
	defer g.EndRead(snap)
	v := snapView(t, g, snap)
	var lines []string
	for id, key := range v.Nodes(ctx) {
		labels, err := v.NodeLabelsOf(ctx, id)
		if err != nil {
			t.Fatalf("labels of %q: %v", key, err)
		}
		props, err := v.NodePropertiesOf(ctx, id)
		if err != nil {
			t.Fatalf("properties of %q: %v", key, err)
		}
		slices.Sort(labels)
		lines = append(lines, fmt.Sprintf("node %d %q %v %s", id, key, labels, renderProps(props)))
		rels, err := v.RelsFrom(ctx, id)
		if err != nil {
			t.Fatalf("relationships of %q: %v", key, err)
		}
		for _, rel := range rels {
			rp, err := v.RelPropertiesOf(ctx, rel.Handle)
			if err != nil {
				t.Fatalf("properties of relationship %d: %v", rel.Handle, err)
			}
			lines = append(lines, fmt.Sprintf("rel %d %d->%d %q %s", rel.Handle, rel.Source, rel.Target, rel.Type, renderProps(rp)))
		}
	}
	if err := v.Err(); err != nil {
		t.Fatalf("node scan: %v", err)
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// renderProps renders a property map in key order.
func renderProps(m map[string]value.PropertyValue) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%v;", k, m[k])
	}
	return b.String()
}

// nodeID resolves key in the newest committed state of g.
func nodeID(ctx context.Context, t testing.TB, g *graphT, key string) (graph.NodeID, bool) {
	t.Helper()
	snap := g.BeginRead()
	defer g.EndRead(snap)
	id, ok, err := snapView(t, g, snap).NodeIDOf(ctx, key)
	if err != nil {
		t.Fatalf("NodeIDOf(%q): %v", key, err)
	}
	return id, ok
}

// recorder is a testing.TB that records Error and Errorf instead of failing,
// for a check whose failure is legitimate in one case the caller decides
// afterwards (a revocable snapshot revoked while it was read).
type recorder struct {
	testing.TB
	msgs []string
}

func (r *recorder) Helper() {}

func (r *recorder) Error(args ...any) { r.msgs = append(r.msgs, fmt.Sprint(args...)) }

func (r *recorder) Errorf(format string, args ...any) {
	r.msgs = append(r.msgs, fmt.Sprintf(format, args...))
}

// noPanic runs fn and converts a panic into an error naming what.
func noPanic(what string, fn func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("%s %w: %v", what, errPanicked, p)
		}
	}()
	return fn()
}

// errPanicked marks an error noPanic made from a panic.
var errPanicked = errors.New("panicked")

// closeStore closes s at the end of a test (storetest fails a test that leaves
// its store open), before the storetest epilogue crashes and checks it.
func closeStore(ctx context.Context, t *testing.T, s *storetest.Store[string, int64]) {
	t.Helper()
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close the store: %v", err)
	}
}

// stopping reports whether a stress worker must stop: its level is stopping
// or its context ended. A worker that stops returns nil (stress.Worker).
func stopping(ctx context.Context, gr *stress.Goroutine) bool {
	return gr.Stopped() || ctx.Err() != nil
}
