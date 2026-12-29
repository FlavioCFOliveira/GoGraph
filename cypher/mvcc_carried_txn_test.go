package cypher_test

// mvcc_carried_txn_test.go — rmp #2320's acceptance gate: the Cypher write path
// CARRIES its transaction, so every version of one statement lands on ONE
// record.
//
// # Why these two assertions and not "the tests are green"
//
// The defect this task closes is invisible to a green suite, which is exactly how
// it shipped: with one write bracket open at a time the ambient slot always names
// the writer's own transaction, so the shortcut is indistinguishable from the
// correct thing. It becomes wrong only under two overlapping brackets, and then it
// is wrong SILENTLY — every field involved is atomic, so -race says nothing, and
// the damage (a statement split across two commit records) is only observable to a
// reader that happens to snapshot between the two commit instants.
//
// TestWritePath_OneStatementLandsOnOneCommitRecord plants a DECOY transaction
// and requires the statement to ignore it. The old engine's ambient-slot
// resolution counter and its gates were deleted with that engine (rmp #3532):
// the paged engine has no ambient slot.

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// TestWritePath_OneStatementLandsOnOneCommitRecord is acceptance criterion 3, and
// it is the assertion that actually reproduces the shipped defect's mechanism.
//
// A DECOY write transaction is opened on the graph and left open, so the ambient
// slot names it for the whole statement. Any write that resolves through the slot
// adopts the decoy's commit record instead of its own — precisely what two
// overlapping brackets did — and since the decoy NEVER COMMITS, anything that
// landed on its record is invisible to every reader, forever. So the statement's
// effect being wholly visible afterwards, while the decoy is still open, is a
// direct proof that no part of it resolved through the slot.
//
// The other half is atomicity in the other direction: a snapshot taken BEFORE the
// statement must see none of it, which is what fails if a write published at an
// instant earlier than its own transaction's commit.
//
// The decoy runs on its own goroutine so the statement's bracket is not nested
// inside it, and writes nothing, so the only effect it has on the run is the slot
// it publishes.
func TestWritePath_OneStatementLandsOnOneCommitRecord(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngine(g)

	if r, err := eng.RunAny(context.Background(), `CREATE (:Acct {id:'a', bal:100})`, nil); err != nil {
		t.Fatalf("seed: %v", err)
	} else if err := drain(r); err != nil {
		t.Fatalf("seed drain: %v", err)
	}
	// The node's storage KEY, which the engine mints and which is not the `id`
	// property. The snapshot accessors are keyed by it, so it has to be resolved
	// rather than assumed.
	nodeKey := soleNodeKey(t, g)

	// A snapshot from BEFORE the statement. It must see the seeded state and none
	// of what follows, whatever the slot says.
	beforeSnap := g.BeginRead()
	defer g.EndRead(beforeSnap)
	if b, ok := g.ReadAt(beforeSnap).GetNodeProperty(nodeKey, "bal"); !ok {
		t.Fatal("the pre-statement snapshot cannot see the seeded property; " +
			"the test is not observing what it thinks it is")
	} else if got, _ := b.Int64(); got != 100 {
		t.Fatalf("pre-statement bal = %d, want the seeded 100", got)
	}

	decoyOpen := make(chan struct{})
	decoyRelease := make(chan struct{})
	decoyDone := make(chan struct{})
	go func() {
		defer close(decoyDone)
		_ = g.ApplyVersioned(func(lpg.WriteTx) error {
			close(decoyOpen)
			<-decoyRelease
			return nil
		})
	}()
	<-decoyOpen
	// A shared bracket does not claim an ambient slot, so nothing can resolve
	// through the decoy at all; the assertions below prove the statement's own
	// atomicity and visibility.
	// Released exactly once however this test exits, so a failure cannot leak the
	// bracket and wedge the package's remaining tests on the schema barrier.
	released := false
	releaseDecoy := func() {
		if released {
			return
		}
		released = true
		close(decoyRelease)
		<-decoyDone
	}
	defer releaseDecoy()

	const stmt = `MATCH (a:Acct {id:'a'}) SET a.bal = 55, a.tag = 'x' ` +
		`CREATE (a)-[:SELF {k:1}]->(a)`
	r, err := eng.RunAny(context.Background(), stmt, nil)
	if err != nil {
		t.Fatalf("statement: %v", err)
	}
	if err := drain(r); err != nil {
		t.Fatalf("drain: %v", err)
	}

	// A snapshot from AFTER the statement committed, taken while the decoy is
	// STILL open — so anything that landed on the decoy's record is invisible here.
	afterSnap := g.BeginRead()
	after := g.ReadAt(afterSnap)
	bal, okBal := after.GetNodeProperty(nodeKey, "bal")
	tag, okTag := after.GetNodeProperty(nodeKey, "tag")
	selfEdge := after.HasEdge(nodeKey, nodeKey)
	edgeProps := after.EdgeProperties(nodeKey, nodeKey)
	g.EndRead(afterSnap)

	if !okBal || !okTag {
		t.Fatalf("the statement's property writes are not both visible after it committed "+
			"(bal present=%v, tag present=%v); a write resolved through the ambient slot and "+
			"published on the decoy transaction's record, which never commits (rmp #2320)", okBal, okTag)
	}
	if got, _ := bal.Int64(); got != 55 {
		t.Fatalf("bal = %d, want 55", got)
	}
	if got, _ := tag.String(); got != "x" {
		t.Fatalf("tag = %q, want %q", got, "x")
	}
	if !selfEdge {
		t.Fatal("the statement's self-edge is not visible after it committed; its ADJACENCY " +
			"write did not publish with the rest of its statement — the store that had no " +
			"transaction-carrying form at all before rmp #2320")
	}
	if _, ok := edgeProps["k"]; !ok {
		t.Fatalf("the statement's columnar edge property is not visible after it committed "+
			"(got %v); that store also writes through the adjacency entry", edgeProps)
	}

	// The pre-statement snapshot must still see NONE of it, and its own seeded
	// value unchanged.
	before := g.ReadAt(beforeSnap)
	if _, ok := before.GetNodeProperty(nodeKey, "tag"); ok {
		t.Fatal("a snapshot taken before the statement observed its property write; " +
			"the statement's versions became visible at an instant earlier than its commit")
	}
	if before.HasEdge(nodeKey, nodeKey) {
		t.Fatal("a snapshot taken before the statement observed its edge")
	}
	if b, ok := before.GetNodeProperty(nodeKey, "bal"); !ok {
		t.Fatal("the pre-statement snapshot lost the seeded property")
	} else if got, _ := b.Int64(); got != 100 {
		t.Fatalf("pre-statement bal = %d after the statement, want the seeded 100", got)
	}
}

// soleNodeKey returns the storage key of the only node in g, failing the test when
// there is not exactly one. The Cypher engine mints node keys itself, so a test
// that wants to use the snapshot accessors — which are keyed by them — has to
// resolve the key rather than assume it matches a property.
func soleNodeKey(t *testing.T, g *lpg.Graph[string, float64]) string {
	t.Helper()
	var keys []string
	portIWalk(t, g, func(_ graph.NodeID, key string) bool {
		keys = append(keys, key)
		return true
	})
	if len(keys) != 1 {
		t.Fatalf("want exactly one node, got %d: %v", len(keys), keys)
	}
	return keys[0]
}

// drain consumes and closes a result, which for a write is what fsyncs or rolls
// back, so it must always run.
func drain(r *cypher.Result) error {
	for r.Next() { // drain the stream
	}
	if err := r.Err(); err != nil {
		_ = r.Close()
		return fmt.Errorf("stream: %w", err)
	}
	return r.Close()
}
