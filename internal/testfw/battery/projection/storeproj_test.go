package projection_test

import (
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
)

// TestStoreProjections: P, the storecsr projection of a random model-checked
// store, equals the model; then KatzStore — run by search/internal/storeproj,
// and whose walk counts count every parallel arc — returns bit for bit what
// Katz returns over P, P.BuildReverse() and P.BuildSymmetric() for the
// Outgoing, Incoming and Undirected projections. In P.BuildSymmetric() the
// prelude's reciprocal pair a→b, b→a gives a two arcs to b, its self-loop one
// arc, and b's parallel pair to c two arcs. A nil account returns
// search.ErrNoBudget, an undeclared projection search.ErrProjection, and an
// account with nothing free memtrack.ErrPoolExhausted, leaving nothing
// charged.
func TestStoreProjections(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	s, pre, version := openDuelStore(t, env)
	g := s.Graph()
	v, _ := s.Model().At(version)
	p := pin(t, g)
	src := source(p)
	acct := trackingAccount(t, "battery-projection-katz")
	pc, err := storecsr.Build(ctx, src, storecsr.Filter{}, acct)
	if err != nil {
		t.Fatal(err)
	}
	held := acct.Used()
	want, order, maxID := modelArcs(v, filterSpec{})
	requireProjection(t, "outgoing projection", pc, want, order, maxID)

	sym := pc.BuildSymmetric()
	count := func(c *csr.CSR[int64], u, dst uint64) int {
		n := 0
		for _, a := range csrArcs(c, u, func(w int64) int64 { return w }) {
			if a.dst == dst {
				n++
			}
		}
		return n
	}
	if n := count(sym, pre.a, pre.b); n != 2 {
		t.Errorf("undirected projection: a has %d arcs to b, want 2 (the reciprocal pair as parallel arcs)", n)
	}
	if n := count(sym, pre.a, pre.a); n != 1 {
		t.Errorf("undirected projection: a has %d self arcs, want 1", n)
	}
	if n := count(sym, pre.b, pre.c); n != 2 {
		t.Errorf("undirected projection: b has %d arcs to c, want 2 (parallel relationships)", n)
	}
	if n := count(sym, pre.c, pre.b); n != 2 {
		t.Errorf("undirected projection: c has %d arcs to b, want 2 (mirrored parallel relationships)", n)
	}

	opts := centrality.DefaultKatzOptions()
	for _, tc := range []struct {
		proj search.Projection
		c    *csr.CSR[int64]
	}{
		{search.ProjectOutgoing, pc},
		{search.ProjectIncoming, pc.BuildReverse()},
		{search.ProjectUndirected, sym},
	} {
		wantScores, wantIters, err := centrality.Katz(tc.c, opts)
		if err != nil {
			t.Fatalf("%s: Katz: %v", tc.proj, err)
		}
		got, iters, err := centrality.KatzStore(ctx, src, storecsr.Filter{}, tc.proj, acct, opts)
		if err != nil {
			t.Fatalf("%s: KatzStore: %v", tc.proj, err)
		}
		if iters != wantIters || len(got) != len(wantScores) {
			t.Fatalf("%s: KatzStore %d scores in %d iterations, Katz %d in %d", tc.proj, len(got), iters, len(wantScores), wantIters)
		}
		for i := range got {
			if math.Float64bits(got[i]) != math.Float64bits(wantScores[i]) {
				t.Fatalf("%s: node %d score %v, Katz over the expected projection %v", tc.proj, i, got[i], wantScores[i])
			}
		}
	}
	if _, _, err := centrality.KatzStore(ctx, src, storecsr.Filter{}, search.ProjectOutgoing, nil, opts); !errors.Is(err, search.ErrNoBudget) {
		t.Fatalf("KatzStore with a nil account: %v, want search.ErrNoBudget", err)
	}
	if _, _, err := centrality.KatzStore(ctx, src, storecsr.Filter{}, search.Projection(7), acct, opts); !errors.Is(err, search.ErrProjection) {
		t.Fatalf("KatzStore with an undeclared projection: %v, want search.ErrProjection", err)
	}
	for _, proj := range []search.Projection{search.ProjectOutgoing, search.ProjectIncoming, search.ProjectUndirected} {
		b, hog, full := budgetWithFree(t, 1<<20, 0)
		if _, _, err := centrality.KatzStore(ctx, src, storecsr.Filter{}, proj, full, opts); !errors.Is(err, memtrack.ErrPoolExhausted) {
			t.Fatalf("%s: KatzStore with nothing free: %v, want memtrack.ErrPoolExhausted", proj, err)
		}
		if full.Used() != 0 || b.Pool().Used() != hog.Used() {
			t.Fatalf("%s: the refused run left %d bytes charged", proj, full.Used())
		}
	}
	if acct.Used() != held {
		t.Fatalf("the store-backed runs left %d bytes charged, %d before them (the held projection)", acct.Used(), held)
	}
	env.AddNote(fmt.Sprintf("projection.arcs=%d nodes=%d", pc.Size(), pc.Order()))
	pc.Release()
	if acct.Used() != 0 {
		t.Fatalf("%d bytes stay charged after every projection was released", acct.Used())
	}
	p.done()
	closeStore(ctx, t, s)
}
