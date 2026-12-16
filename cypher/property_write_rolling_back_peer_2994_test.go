package cypher_test

// property_write_rolling_back_peer_2994_test.go — regression gate for rmp #2994.
//
// Both mutator adapters read a property's pre-image, and lpg judges a SET a no-op,
// against the PRESENT node state, which can hold a value written by a peer
// transaction that has not committed and is about to roll back. Two defects were
// suspected:
//
//   - the undo pre-image: T's inverse would restore the peer's rolled-back value;
//   - the no-op judgement: T's SET of the value the peer wrote would be judged a
//     no-op, write no version, and be lost when the peer rolls back.
//
// Both are refuted by the write-write conflict test, which runs before any
// presence or equality guard. On the paged engine every one of these writes is
// ruled by the record's claim check (mvcc.Claimant.Check, docs/isolation-design.md §7.1): the peer's
// in-flight stamp heads the node record, so T's SET and T's REMOVE alike are
// refused at the write, the statement returns the serialization conflict, and T
// is doomed (§7.3). No write of T reaches a page, so no pre-image is kept. The
// old engine's void REMOVE primitive, which let the statement succeed and
// refused only at commit, does not exist on this engine (rmp #3566).
//
// The oracle is the committed value after the peer and T have both finished: it
// must be the value committed before either began, and T must never report a
// successful commit.

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// peerEngine2994 builds one engine flavour seeded with node 0 holding p = 1 and
// node 1, the node T also writes for real so it is not a version-free transaction.
type peerEngine2994 struct {
	name string
	open func(t *testing.T) *cypher.Engine
}

var peerEngines2994 = []peerEngine2994{
	{name: "memory", open: func(t *testing.T) *cypher.Engine {
		g := lpgtest.StringFloat64(t)
		eng := cypher.NewEngine(g)
		t.Cleanup(func() { _ = eng.Close() })
		return eng
	}},
	{name: "wal", open: func(t *testing.T) *cypher.Engine {
		_, eng := portIOpenTemp(t, nil)
		return eng
	}},
}

// peerCase2994 is one interleaving: the peer's uncommitted write and T's write
// of the same property of node 0, whose committed value is 1.
type peerCase2994 struct {
	name, peer, t string
	// wrote is the value T's write leaves on n.p: what n.p must read if T ever
	// reports a successful commit, so a write judged a no-op and dropped is caught.
	wrote expr.Value
}

var peerCases2994 = []peerCase2994{
	// No-op suspicion: T writes the value the peer holds uncommitted.
	{name: "set_equal_to_peer", peer: "SET n.p = 2", t: "SET n.p = 2", wrote: expr.IntegerValue(2)},
	// Pre-image suspicion, SET: T's pre-image would be the peer's 2.
	{name: "set_other_than_peer", peer: "SET n.p = 2", t: "SET n.p = 3", wrote: expr.IntegerValue(3)},
	// Pre-image suspicion, REMOVE: the inverse would re-set the peer's 2.
	{name: "remove_over_peer_set", peer: "SET n.p = 2", t: "REMOVE n.p", wrote: expr.Null},
	{name: "set_null_over_peer_set", peer: "SET n.p = 2", t: "SET n.p = null", wrote: expr.Null},
	// The peer removed the key: T's SET of the committed value is judged against
	// an absent key, and T's REMOVE against an absent key is a no-op.
	{name: "set_committed_over_peer_remove", peer: "REMOVE n.p", t: "SET n.p = 1", wrote: expr.IntegerValue(1)},
	{name: "remove_over_peer_remove", peer: "REMOVE n.p", t: "REMOVE n.p", wrote: expr.Null},
}

func peerExec2994(tx *cypher.ExplicitTx, q string) error {
	res, err := tx.Exec(q, nil)
	if err != nil {
		return err
	}
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		_ = res.Close()
		return err
	}
	return res.Close()
}

// committedP2994 reads node 0's p from a fresh autocommit read.
func committedP2994(t *testing.T, eng *cypher.Engine) expr.Value {
	t.Helper()
	const q = "MATCH (n:Item {id:0}) RETURN n.p"
	res, err := eng.Run(context.Background(), q, nil)
	rows := noopDrain(t, q, res, err)
	if len(rows) != 1 {
		t.Fatalf("%s: %d rows, want 1", q, len(rows))
	}
	return rows[0][0]
}

// TestPropertyWrite_RollingBackPeer_2994: the peer writes node 0's p and does not
// commit; T writes the same property; the peer rolls back; T commits or rolls
// back. T must be refused with a serialization conflict and the committed value
// must still be 1, the value committed before either began.
func TestPropertyWrite_RollingBackPeer_2994(t *testing.T) {
	t.Parallel()
	for _, e := range peerEngines2994 {
		for _, c := range peerCases2994 {
			for _, finish := range []string{"commit", "rollback"} {
				t.Run(e.name+"/"+c.name+"/"+finish, func(t *testing.T) {
					t.Parallel()
					ctx := context.Background()
					eng := e.open(t)
					noopRun(t, eng, "CREATE (:Item {id:0, p:1}), (:Item {id:1})")

					peer, err := eng.BeginTx(ctx)
					if err != nil {
						t.Fatal(err)
					}
					noopTxRun(t, peer, "MATCH (n:Item {id:0}) "+c.peer)

					tt, err := eng.BeginTx(ctx)
					if err != nil {
						t.Fatal(err)
					}
					noopTxRun(t, tt, "MATCH (n:Item {id:1}) SET n.z = 1")
					execErr := peerExec2994(tt, "MATCH (n:Item {id:0}) "+c.t)

					if err := peer.Rollback(); err != nil {
						t.Fatalf("peer rollback: %v", err)
					}

					var finErr error
					if finish == "commit" {
						finErr = tt.Commit()
					} else {
						finErr = tt.Rollback()
					}

					// Refutation path: T is refused because the peer's
					// uncommitted version heads the chain.
					if !errors.Is(execErr, cypher.ErrSerializationConflict) {
						t.Errorf("T's %q was not refused with a serialization conflict: %v", c.t, execErr)
					}
					got := committedP2994(t, eng)
					if finish == "commit" && finErr == nil {
						t.Errorf("T committed over a peer's uncommitted write of the same property")
						if got != c.wrote {
							t.Errorf("T reported a successful commit of n.p = %v, yet n.p = %v: a lost update (rmp #2994)",
								c.wrote, got)
						}
					}
					if iv, ok := got.(expr.IntegerValue); !ok || iv != 1 {
						t.Errorf("committed n.p = %v (%T), want 1: a rolled-back peer value or a lost write survived (rmp #2994)",
							got, got)
					}
					// A later writer reads and writes the same property: a version
					// either transaction left behind would refuse it or feed it a
					// wrong value.
					noopRun(t, eng, "MATCH (n:Item {id:0}) SET n.p = n.p + 10")
					if got := committedP2994(t, eng); got != expr.IntegerValue(11) {
						t.Errorf("after a later n.p + 10: n.p = %v, want 11", got)
					}
				})
			}
		}
	}
}
