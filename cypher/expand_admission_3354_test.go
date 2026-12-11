package cypher

// expand_admission_3354_test.go — engine-level gates for rmp #3354: a typed
// hop's relationship-type names are resolved once per build when they are all
// interned, and a slot reached through a type selection is not re-tested.
//
// Layer: short.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// admission3354Queries are answered by an engine walking the type index and by
// one held on the full scan; rows and order must agree. They cover typed and
// untyped hops, one and several types, every direction, re-initialisation once
// per outer row under Apply, and the expand-into seek.
var admission3354Queries = []string{
	"MATCH (h:H)-[r:A]->(n) RETURN h.k, id(r), n.k",
	"MATCH (h:H)<-[r:C]-(n) RETURN h.k, id(r), n.k",
	"MATCH (h:H)-[r:B]-(n) RETURN h.k, id(r), n.k",
	"MATCH (h:H)-[r:A|C]->(n) RETURN h.k, id(r), type(r), n.k",
	"MATCH (h:H)<-[r:B|C]-(n) RETURN h.k, id(r), type(r), n.k",
	"MATCH (h:H)-[r:A|B]-(n) RETURN h.k, id(r), type(r), n.k",
	"MATCH (h:H)-[r]->(n) RETURN h.k, id(r), type(r), n.k",
	"MATCH (h:H)<-[r]-(n) RETURN h.k, id(r), type(r), n.k",
	"MATCH (h:H)-[r]-(n) RETURN h.k, id(r), type(r), n.k",
	"MATCH (h:H) WITH h MATCH (h)<-[r:A|C]-(n) RETURN h.k, id(r), n.k",
	"MATCH (h:H) WITH h MATCH (h)-[r:B]-(n) RETURN h.k, id(r), n.k",
	"MATCH (h:H) WITH h MATCH (h)-[r]->(n) RETURN h.k, id(r), n.k",
	"MATCH (n:N) WITH n MATCH (n)-[r:A|B]->(h:H) RETURN n.k, id(r), h.k",
	"MATCH (a:H)-[:A]->(b:H)-[:A]->(c:H)-[:A]->(a) RETURN a.k, b.k, c.k",
	"MATCH (a:H)-[:A]->(b:H) WITH a, b MATCH (a)-[r:A|B]->(b) RETURN a.k, b.k, id(r)",
	"MATCH (a:H)-[:A]->(b:H) WITH a, b MATCH (b)<-[r:A]-(a) RETURN a.k, b.k, id(r)",
	"MATCH (a:H)-[:A]->(b:H) WITH a, b MATCH (a)-[r]-(b) RETURN a.k, b.k, id(r)",
	"MATCH (a:H)-[r1:A]->(b)<-[r2:A]-(c) RETURN a.k, id(r1), id(r2), c.k",
}

// TestExpandAdmission3354_DifferentialVsFullScan compares the typed walk, which
// no longer re-tests a selected slot, with the full scan, which tests every slot.
func TestExpandAdmission3354_DifferentialVsFullScan(t *testing.T) {
	g := typedHubGraph(t)
	typed := NewEngine(g)
	scan := NewEngine(g)
	scan.disableRelTypeIndexForTest = true
	for _, q := range admission3354Queries {
		got, want := orderedRows(t, typed, q), orderedRows(t, scan, q)
		if !slices.Equal(got, want) {
			t.Fatalf("%s\n typed: %v\n  scan: %v", q, got, want)
		}
		if len(want) == 0 {
			t.Fatalf("%s returned nothing, so it compares nothing", q)
		}
	}
	if n := typed.csrPairCache.relTypeIndexBuilds.Load(); n != 1 {
		t.Fatalf("typed engine built %d type indexes over one pair, want 1", n)
	}
}

// txRows3354 runs stmt in tx and renders its rows in emitted order.
func txRows3354(t *testing.T, tx *ExplicitTx, stmt string) []string {
	t.Helper()
	res, err := tx.Exec(stmt, nil)
	if err != nil {
		t.Fatalf("Exec(%q): %v", stmt, err)
	}
	defer func() { _ = res.Close() }()
	var rows []string
	for res.Next() {
		var b strings.Builder
		for i := range res.Columns() {
			fmt.Fprintf(&b, "%v|", res.ValueAt(i))
		}
		rows = append(rows, b.String())
	}
	if err := res.Err(); err != nil {
		t.Fatalf("Exec(%q): %v", stmt, err)
	}
	return rows
}

// TestExpandAdmission3354_WriteTransactionPrivatePair runs typed hops inside a
// write transaction — its private pair — over arcs of an existing type and of a
// type an earlier statement of the transaction creates. The same statements on
// a twin graph under an engine held on the full scan are the oracle.
func TestExpandAdmission3354_WriteTransactionPrivatePair(t *testing.T) {
	typed := NewEngine(typedHubGraph(t))
	scan := NewEngine(typedHubGraph(t))
	scan.disableRelTypeIndexForTest = true
	var txs [2]*ExplicitTx
	for i, e := range []*Engine{typed, scan} {
		tx, err := e.BeginTx(context.Background())
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		txs[i] = tx
	}
	for _, stmt := range []string{
		"MATCH (h:H {k: 'h0'}), (n:N {k: 'n5'}) CREATE (h)-[:A]->(n), (h)-[:TXNEW]->(n), (n)-[:TXNEW]->(h)",
		"MATCH (h:H)-[r:A|TXNEW]->(n) RETURN h.k, id(r), n.k",
		"MATCH (h:H)<-[r:TXNEW|C]-(n) RETURN h.k, id(r), n.k",
		"MATCH (h:H)-[r:TXNEW]-(n) RETURN h.k, id(r), n.k",
		"MATCH (h:H) WITH h MATCH (h)<-[r:TXNEW|B]-(n) RETURN h.k, id(r), n.k",
		"MATCH (h:H) WITH h MATCH (h)-[r]->(n) RETURN h.k, id(r), n.k",
		"MATCH (a:H)-[:A]->(b:N) WITH a, b MATCH (a)-[r:A|TXNEW]->(b) RETURN a.k, b.k, id(r)",
	} {
		got, want := txRows3354(t, txs[0], stmt), txRows3354(t, txs[1], stmt)
		if !slices.Equal(got, want) {
			t.Fatalf("%s\n typed: %v\n  scan: %v", stmt, got, want)
		}
		if !strings.HasPrefix(stmt, "MATCH (h:H {k: 'h0'})") && len(want) == 0 {
			t.Fatalf("%s returned nothing, so it compares nothing", stmt)
		}
		if strings.Contains(stmt, "r:TXNEW]-(n)") && len(want) != 2 {
			t.Fatalf("%s: %d rows, want the 2 TXNEW arcs the transaction created", stmt, len(want))
		}
	}
}

// TestExpandAdmission3354_TypeCreatedEarlierInStatement pins the case the
// build-time resolution must not freeze: a type no relationship carries when
// the plan is built, created by an earlier clause of the same statement, is
// seen by the later traversal.
func TestExpandAdmission3354_TypeCreatedEarlierInStatement(t *testing.T) {
	e := NewEngine(typedHubGraph(t))
	const q = "MATCH (h:H) CREATE (h)-[:LATE]->(h) WITH h MATCH (h)-[r:LATE]->(x) RETURN h.k, x.k"
	res, err := e.RunAny(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("RunAny: %v", err)
	}
	defer func() { _ = res.Close() }()
	var got []string
	for res.Next() {
		got = append(got, fmt.Sprintf("%v>%v", res.ValueAt(0), res.ValueAt(1)))
	}
	if err := res.Err(); err != nil {
		t.Fatalf("RunAny: %v", err)
	}
	// Each of the three hubs sees the LATE self-loop it has just created.
	slices.Sort(got)
	if want := []string{`"h0">"h0"`, `"h1">"h1"`, `"h2">"h2"`}; !slices.Equal(got, want) {
		t.Fatalf("rows %v, want %v", got, want)
	}
}

// TestExpandAdjacencySource3354_NoPerInitAllocation pins the removed per-Init
// cost: with every type name interned at build time, resolving the adjacency
// allocates nothing. Before rmp #3354 every call encoded the names into a new
// slice.
func TestExpandAdjacencySource3354_NoPerInitAllocation(t *testing.T) {
	g := typedHubGraph(t)
	bopts := &buildOpts{csrPairCache: newCSRPairCache()}
	view := g.ReadAt(nil)
	src := expandAdjacencySource(bopts, view, []string{"A", "C"})
	fwd, _, admit := src() // warm the pair and its column
	if fwd == nil || !admit.Active() {
		t.Fatal("adjacency source resolved no typed pair")
	}
	if got := testing.AllocsPerRun(100, func() {
		if _, _, a := src(); !a.Active() {
			t.Fatal("adjacency source lost its admission view")
		}
	}); got != 0 {
		t.Fatalf("an Init allocates %.0f times, want 0", got)
	}
}
