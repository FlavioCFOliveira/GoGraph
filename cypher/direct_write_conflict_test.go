package cypher_test

// direct_write_conflict_test.go — rmp #2947: a direct Go-API write against a
// peer transaction's UNCOMMITTED write on the same node.
//
// Before the fix every case below acknowledged the direct write with nil and
// then lost it when the peer rolled back: the peer's undo restored its
// pre-image over a write the caller had been told succeeded (a dirty write).
// The contract now is that the direct write refuses with a retryable
// mvcc.ErrSerializationConflict, changes nothing, and succeeds once the peer
// commits or rolls back. Each case asserts all three, and the exact final state
// on both peer outcomes.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

type directGraph = lpg.Graph[string, float64]

// directFixture builds n1:L {id:'1', k:'v'} and an unconnected n2.
func directFixture(t *testing.T) (*directGraph, *cypher.Engine) {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	t.Cleanup(func() { _ = g.Close() })
	for _, err := range []error{
		g.AddNode("n1"),
		g.AddNode("n2"),
		g.SetNodeProperty("n1", "id", lpg.StringValue("1")),
		g.SetNodeProperty("n1", "k", lpg.StringValue("v")),
		g.SetNodeLabel("n1", "L"),
	} {
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	return g, cypher.NewEngine(g)
}

func execTx(t *testing.T, tx *cypher.ExplicitTx, q string) {
	t.Helper()
	res, err := tx.ExecAny(q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	_ = res.Close()
}

// nodeState renders everything a case can change on n1, so "the refused call
// changed nothing" and "the final state is exact" are both one comparison.
func nodeState(t *testing.T, g *directGraph) string {
	t.Helper()
	k, hasK := g.NodeProperties("n1")["k"]
	labels := g.NodeLabels("n1")
	slices.Sort(labels)
	_, exists := lpgtest.Project(t, g).Lookup("n1")
	ks, _ := k.String()
	return fmt.Sprintf("k=%v/%v labels=%v removed=%v", ks, hasK, labels, !exists)
}

func requireDirectConflict(t *testing.T, err error) {
	t.Helper()
	var c *mvcc.Conflict
	if !errors.As(err, &c) || !c.ConcurrentWriter() {
		t.Fatalf("refusal %v does not carry an in-flight *mvcc.Conflict", err)
	}
	if !errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Fatalf("refusal %v does not match mvcc.ErrSerializationConflict", err)
	}
}

func TestDirectWrite_RefusesAPendingPeerWrite(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		peer   string
		direct func(g *directGraph) error
		// wantCommit and wantRollback are the exact final states after the peer
		// commits or rolls back and the direct write is retried. A removed node
		// reads as having no properties and no labels.
		wantCommit, wantRollback string
		// retryErrCommit, when set, is the error the retry must return after
		// the peer commits: the committed peer write makes the direct write
		// illegal, so it is refused and changes nothing.
		retryErrCommit error
	}{
		{
			name:         "property delete vs pending remove",
			peer:         `MATCH (n {id:'1'}) REMOVE n.k`,
			direct:       func(g *directGraph) error { return g.DelNodeProperty("n1", "k") },
			wantCommit:   "k=/false labels=[L] removed=false",
			wantRollback: "k=/false labels=[L] removed=false",
		},
		{
			name:         "property delete vs pending set",
			peer:         `MATCH (n {id:'1'}) SET n.k = 'peer'`,
			direct:       func(g *directGraph) error { return g.DelNodeProperty("n1", "k") },
			wantCommit:   "k=/false labels=[L] removed=false",
			wantRollback: "k=/false labels=[L] removed=false",
		},
		{
			name: "property set vs pending set",
			peer: `MATCH (n {id:'1'}) SET n.k = 'peer'`,
			direct: func(g *directGraph) error {
				return g.SetNodeProperty("n1", "k", lpg.StringValue("direct"))
			},
			wantCommit:   "k=direct/true labels=[L] removed=false",
			wantRollback: "k=direct/true labels=[L] removed=false",
		},
		{
			name:         "label remove vs pending remove",
			peer:         `MATCH (n {id:'1'}) REMOVE n:L`,
			direct:       func(g *directGraph) error { return g.RemoveNodeLabel("n1", "L") },
			wantCommit:   "k=v/true labels=[] removed=false",
			wantRollback: "k=v/true labels=[] removed=false",
		},
		{
			name:         "label set vs pending set",
			peer:         `MATCH (n {id:'1'}) SET n:M`,
			direct:       func(g *directGraph) error { return g.SetNodeLabel("n1", "M") },
			wantCommit:   "k=v/true labels=[L M] removed=false",
			wantRollback: "k=v/true labels=[L M] removed=false",
		},
		{
			name:         "node removal vs pending property set",
			peer:         `MATCH (n {id:'1'}) SET n.k = 'peer'`,
			direct:       func(g *directGraph) error { return g.RemoveNode("n1") },
			wantCommit:   "k=/false labels=[] removed=true",
			wantRollback: "k=/false labels=[] removed=true",
		},
		{
			// The paged engine refuses to delete a node that still has a
			// relationship (referential integrity), so once the peer's
			// relationship is committed the retried removal is refused and n1
			// survives intact.
			name:           "node removal vs pending relationship create",
			peer:           `MATCH (a {id:'1'}) CREATE (a)-[:R]->(:Other)`,
			direct:         func(g *directGraph) error { return g.RemoveNode("n1") },
			wantCommit:     "k=v/true labels=[L] removed=false",
			wantRollback:   "k=/false labels=[] removed=true",
			retryErrCommit: paged.ErrNodeHasRelationships,
		},
		{
			name:   "property set vs pending node delete",
			peer:   `MATCH (n {id:'1'}) DETACH DELETE n`,
			direct: func(g *directGraph) error { return g.SetNodeProperty("n1", "k", lpg.StringValue("direct")) },
			// SetNodeProperty inserts the node when it is absent, so after the
			// peer's committed delete the retry creates a fresh, unlabelled n1.
			wantCommit:   "k=direct/true labels=[] removed=false",
			wantRollback: "k=direct/true labels=[L] removed=false",
		},
	}
	for _, c := range cases {
		for _, commit := range []bool{true, false} {
			outcome := "rollback"
			if commit {
				outcome = "commit"
			}
			t.Run(c.name+"/"+outcome, func(t *testing.T) {
				g, eng := directFixture(t)
				tx, err := eng.BeginTx(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				execTx(t, tx, c.peer)
				before := nodeState(t, g)

				requireDirectConflict(t, c.direct(g))
				if got := nodeState(t, g); got != before {
					t.Fatalf("the refused direct write changed state: %s -> %s", before, got)
				}

				if commit {
					err = tx.Commit()
				} else {
					err = tx.Rollback()
				}
				if err != nil {
					t.Fatalf("peer %s: %v", outcome, err)
				}
				// Retryable: once the peer has finished, the same call is no
				// longer a conflict. It succeeds, or returns retryErrCommit when
				// the peer's committed write makes it illegal.
				err = c.direct(g)
				switch {
				case commit && c.retryErrCommit != nil:
					if !errors.Is(err, c.retryErrCommit) {
						t.Fatalf("retry after the peer's %s: err = %v, want %v", outcome, err, c.retryErrCommit)
					}
				case err != nil:
					t.Fatalf("retry after the peer's %s: %v", outcome, err)
				}
				want := c.wantRollback
				if commit {
					want = c.wantCommit
				}
				if got := nodeState(t, g); got != want {
					t.Fatalf("final state after peer %s and the retried direct write = %s, want %s",
						outcome, got, want)
				}
			})
		}
	}
}

// TestDirectWrite_UntouchedObjectIsNotCapturedByAnOpenTransaction pins the root
// cause behind rmp #2947: an explicit transaction used to claim the graph's
// ambient stamp slot for its whole life, so a direct write ANYWHERE in the
// process — on an object the transaction never touched — was stamped with that
// transaction's record. It was invisible to new readers until the transaction
// ended, although the caller had been told it committed. A direct write is
// committed the instant it is made, so it must be visible at once and survive
// the unrelated transaction's outcome either way.
func TestDirectWrite_UntouchedObjectIsNotCapturedByAnOpenTransaction(t *testing.T) {
	t.Parallel()
	for _, commit := range []bool{true, false} {
		outcome := "rollback"
		if commit {
			outcome = "commit"
		}
		t.Run(outcome, func(t *testing.T) {
			g, eng := directFixture(t)
			tx, err := eng.BeginTx(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			execTx(t, tx, `MATCH (n {id:'1'}) SET n.k = 'peer'`)

			if err := g.SetNodeProperty("n2", "x", lpg.StringValue("direct")); err != nil {
				t.Fatalf("direct write on an untouched node: %v", err)
			}
			if err := g.SetNodeLabel("n2", "D"); err != nil {
				t.Fatalf("direct label on an untouched node: %v", err)
			}
			snap := g.BeginRead()
			_, sawProp := g.ReadAt(snap).NodeProperties("n2")["x"]
			sawLabel := g.ReadAt(snap).HasNodeLabel("n2", "D")
			g.EndRead(snap)
			if !sawProp || !sawLabel {
				t.Fatalf("a reader that began after the direct write saw prop=%v label=%v: the "+
					"write joined the open, unrelated transaction", sawProp, sawLabel)
			}

			if commit {
				err = tx.Commit()
			} else {
				err = tx.Rollback()
			}
			if err != nil {
				t.Fatalf("peer %s: %v", outcome, err)
			}
			snap = g.BeginRead()
			_, sawProp = g.ReadAt(snap).NodeProperties("n2")["x"]
			sawLabel = g.ReadAt(snap).HasNodeLabel("n2", "D")
			g.EndRead(snap)
			if !sawProp || !sawLabel {
				t.Fatalf("after the unrelated transaction's %s a reader saw prop=%v label=%v",
					outcome, sawProp, sawLabel)
			}
		})
	}
}

// edgeFixture builds n1 {id:'1'} -[:R {k:'v'}]-> n2 {id:'2'} through the
// direct API.
func edgeFixture(t *testing.T) (*directGraph, *cypher.Engine) {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	t.Cleanup(func() { _ = g.Close() })
	for _, err := range []error{
		g.AddNode("n1"),
		g.AddNode("n2"),
		g.SetNodeProperty("n1", "id", lpg.StringValue("1")),
		g.SetNodeProperty("n2", "id", lpg.StringValue("2")),
		// The type is fixed at creation (lpg.ErrRelTypeImmutable).
		g.AddEdgeLabeled("n1", "n2", 1, "R"),
		g.SetEdgeProperty("n1", "n2", "k", lpg.StringValue("v")),
	} {
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	return g, cypher.NewEngine(g)
}

// edgeState renders what an edge case can change on n1→n2.
func edgeState(t *testing.T, g *directGraph) string {
	t.Helper()
	k, hasK := g.EdgeProperties("n1", "n2")["k"]
	ks, _ := k.String()
	return fmt.Sprintf("edge=%v k=%v/%v", lpgtest.HasEdge(t, g, "n1", "n2"), ks, hasK)
}

// TestDirectWrite_EdgeRefusesAPendingPeerWrite is the probe14 edge matrix
// (rmp #2947): property set and delete and edge removal, against a peer
// transaction's pending write on the same relationship. Each refuses while the peer is in flight, changes nothing,
// and succeeds once the peer commits or rolls back.
func TestDirectWrite_EdgeRefusesAPendingPeerWrite(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		peer   string
		direct func(g *directGraph) error
		// Exact final states after the peer's outcome and the retried write.
		wantCommit, wantRollback string
	}{
		{
			name: "property set vs pending set",
			peer: `MATCH (:N1 {id:'1'})-[r]->(:N2 {id:'2'}) SET r.k = 'peer'`,
			direct: func(g *directGraph) error {
				return g.SetEdgeProperty("n1", "n2", "k", lpg.StringValue("direct"))
			},
			wantCommit:   "edge=true k=direct/true",
			wantRollback: "edge=true k=direct/true",
		},
		{
			name:         "property delete vs pending remove",
			peer:         `MATCH (:N1 {id:'1'})-[r]->(:N2 {id:'2'}) REMOVE r.k`,
			direct:       func(g *directGraph) error { return g.DelEdgeProperty("n1", "n2", "k") },
			wantCommit:   "edge=true k=/false",
			wantRollback: "edge=true k=/false",
		},
		{
			name:         "removal vs pending property set",
			peer:         `MATCH (:N1 {id:'1'})-[r]->(:N2 {id:'2'}) SET r.k = 'peer'`,
			direct:       func(g *directGraph) error { return g.RemoveEdge("n1", "n2") },
			wantCommit:   "edge=false k=/false",
			wantRollback: "edge=false k=/false",
		},
	}
	for _, c := range cases {
		for _, commit := range []bool{true, false} {
			outcome := "rollback"
			if commit {
				outcome = "commit"
			}
			t.Run(c.name+"/"+outcome, func(t *testing.T) {
				g, eng := edgeFixture(t)
				for _, err := range []error{g.SetNodeLabel("n1", "N1"), g.SetNodeLabel("n2", "N2")} {
					if err != nil {
						t.Fatal(err)
					}
				}
				tx, err := eng.BeginTx(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				execTx(t, tx, c.peer)
				before := edgeState(t, g)

				requireDirectConflict(t, c.direct(g))
				if got := edgeState(t, g); got != before {
					t.Fatalf("the refused direct write changed state: %s -> %s", before, got)
				}

				if commit {
					err = tx.Commit()
				} else {
					err = tx.Rollback()
				}
				if err != nil {
					t.Fatalf("peer %s: %v", outcome, err)
				}
				if err := c.direct(g); err != nil {
					t.Fatalf("retry after the peer's %s: %v", outcome, err)
				}
				want := c.wantRollback
				if commit {
					want = c.wantCommit
				}
				if got := edgeState(t, g); got != want {
					t.Fatalf("final state after peer %s and the retried direct write = %s, want %s",
						outcome, got, want)
				}
			})
		}
	}
}
