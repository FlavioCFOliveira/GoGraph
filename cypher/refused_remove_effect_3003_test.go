package cypher

// refused_remove_effect_3003_test.go — regression gate for rmp #3003.
//
// A property removal — of a node property, of a relationship's per-pair
// property, or of a relationship instance's by-handle property — that a peer
// transaction's uncommitted write on the same property refuses must not count
// -properties, and the removing transaction must not commit. The defect was
// found on the deleted in-memory engine, whose adapters judged the removal
// against the PRESENT state; these gates now hold the paged engine to it, in
// memory and on disk.

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

func refusedRemoveEngines3003() map[string]func(t *testing.T) *Engine {
	return map[string]func(t *testing.T) *Engine{
		"memory": func(t *testing.T) *Engine {
			eng := NewEngine(lpgtest.StringFloat64(t))
			t.Cleanup(func() { _ = eng.Close() })
			return eng
		},
		"wal": portCOpenedEngine,
	}
}

// refusedRemoveExec3003 runs q in tx and drains it.
func refusedRemoveExec3003(t *testing.T, tx *ExplicitTx, q string) {
	t.Helper()
	res, err := tx.Exec(q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("%s: close: %v", q, err)
	}
}

func refusedRemoveSetup3003(t *testing.T, eng *Engine) {
	t.Helper()
	res, err := eng.RunInTx(context.Background(),
		"CREATE (:Item {id:0, p:1})-[:R {p:1}]->(:Item {id:1})", nil)
	if err != nil {
		t.Fatal(err)
	}
	for res.Next() {
	}
	if err := res.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestRefusedRemove_CommitConflicts_3003: the peer writes p and does not
// commit; T removes p. T's removal is refused with a serialization conflict
// and T does not commit. The control removes p with no peer and commits.
func TestRefusedRemove_CommitConflicts_3003(t *testing.T) {
	t.Parallel()
	removals := []struct {
		name, match, peer, remove string
	}{
		{"node_remove", "MATCH (n:Item {id:0})", "SET n.p = 2", "REMOVE n.p"},
		{"node_set_null", "MATCH (n:Item {id:0})", "SET n.p = 2", "SET n.p = null"},
		{"rel_remove", "MATCH ()-[n:R]->()", "SET n.p = 2", "REMOVE n.p"},
		{"rel_set_null", "MATCH ()-[n:R]->()", "SET n.p = 2", "SET n.p = null"},
	}
	for engName, open := range refusedRemoveEngines3003() {
		for _, rm := range removals {
			for _, withPeer := range []bool{true, false} {
				arm := "control"
				if withPeer {
					arm = "refused"
				}
				t.Run(engName+"/"+rm.name+"/"+arm, func(t *testing.T) {
					t.Parallel()
					ctx := context.Background()
					eng := open(t)
					refusedRemoveSetup3003(t, eng)

					var peer *ExplicitTx
					if withPeer {
						var err error
						if peer, err = eng.BeginTx(ctx); err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() { _ = peer.Rollback() })
						refusedRemoveExec3003(t, peer, rm.match+" "+rm.peer)
					}
					tt, err := eng.BeginTx(ctx)
					if err != nil {
						t.Fatal(err)
					}
					if !withPeer {
						refusedRemoveExec3003(t, tt, rm.match+" "+rm.remove)
						if err := tt.Commit(); err != nil {
							t.Fatalf("control commit: %v", err)
						}
						return
					}
					// The paged engine refuses the removal at the write, as a
					// serialization conflict, and T must not commit.
					t.Cleanup(func() { _ = tt.Rollback() })
					q := rm.match + " " + rm.remove
					res, err := tt.Exec(q, nil)
					if err == nil {
						for res.Next() {
						}
						err = errors.Join(res.Err(), res.Close())
					}
					if !errors.Is(err, ErrSerializationConflict) {
						t.Errorf("%s behind a peer's uncommitted write: %v, want a serialization conflict", q, err)
					}
					if cerr := tt.Commit(); cerr == nil {
						t.Error("T committed after its removal was refused")
					}
				})
			}
		}
	}
}

// TestRefusedRemove_NoCount_3003 drives the paged adapter's removal surfaces
// directly, with the statement counters armed: a removal refused by a peer's
// uncommitted write fails with a serialization conflict and counts nothing;
// the control counts -properties 1. An autocommit statement whose removal is
// refused hands back no Result, so the adapter's own counter is the only place
// a miscount is visible.
func TestRefusedRemove_NoCount_3003(t *testing.T) {
	t.Parallel()
	surfaces := []struct {
		name string
		peer string
		del  func(m exec.GraphMutator, handle uint64) error
	}{
		{"node", "MATCH (n) WHERE n.p = 1 SET n.p = 2", func(m exec.GraphMutator, _ uint64) error {
			return m.DelNodeProperty("n0", "p")
		}},
		{"rel_pair", "MATCH ()-[r]->() SET r.p = 2", func(m exec.GraphMutator, _ uint64) error {
			return m.(interface {
				DelEdgeProperty(src, dst, key string) error
			}).DelEdgeProperty("n0", "n1", "p")
		}},
		{"rel_instance", "MATCH ()-[r]->() SET r.p = 2", func(m exec.GraphMutator, handle uint64) error {
			return m.(interface {
				DelEdgePropertyOnInstance(src, dst string, handle uint64, key string) error
			}).DelEdgePropertyOnInstance("n0", "n1", handle, "p")
		}},
	}
	for engName, open := range refusedRemoveEngines3003() {
		for _, sf := range surfaces {
			for _, withPeer := range []bool{true, false} {
				arm := "control"
				if withPeer {
					arm = "refused"
				}
				t.Run(engName+"/"+sf.name+"/"+arm, func(t *testing.T) {
					t.Parallel()
					ctx := context.Background()
					eng := open(t)
					g := eng.g
					for _, err := range []error{
						g.AddNode("n0"), g.AddNode("n1"), g.AddEdge("n0", "n1", 1),
						g.SetNodeProperty("n0", "p", lpg.Int64Value(1)),
						g.SetEdgeProperty("n0", "n1", "p", lpg.Int64Value(1)),
					} {
						if err != nil {
							t.Fatal(err)
						}
					}
					rels := portCRelsFrom(t, g, "n0")
					if len(rels) != 1 {
						t.Fatalf("setup: %d relationships, want 1", len(rels))
					}
					if err := g.SetEdgePropertyByHandle("n0", "n1", rels[0].Handle, "p", lpg.Int64Value(1)); err != nil {
						t.Fatal(err)
					}
					if withPeer {
						peer, err := eng.BeginTx(ctx)
						if err != nil {
							t.Fatal(err)
						}
						refusedRemoveExec3003(t, peer, sf.peer)
						t.Cleanup(func() { _ = peer.Rollback() })
					}

					pg := pagedGraphOf(g)
					ptx, err := pg.Begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = ptx.Rollback(ctx) }()
					m := newPagedMutator(ctx, eng, pg, ptx, nil)
					counters := m.counters
					err = sf.del(m, rels[0].Handle)
					switch {
					case withPeer && !errors.Is(err, ErrSerializationConflict):
						t.Fatalf("removal behind a peer's uncommitted write: %v, want a serialization conflict", err)
					case !withPeer && err != nil:
						t.Fatalf("removal: %v", err)
					}

					want := int64(1)
					if withPeer {
						want = 0
					}
					if counters.PropertiesRemoved != want {
						t.Errorf("-properties = %d, want %d", counters.PropertiesRemoved, want)
					}
				})
			}
		}
	}
}
