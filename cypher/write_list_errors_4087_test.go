package cypher

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestWriteListsKeepTheError_4087: the first error of a list of writes is the one the
// statement returns, wherever in the list the write is made: by a later item that needs
// it, by one that fails, or at the end; for one entity and for several.
func TestWriteListsKeepTheError_4087(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := mem3378Engine(t, &EngineOptions{},
		"CREATE CONSTRAINT FOR (n:U) REQUIRE n.x IS UNIQUE", "CREATE (:U {k: 1, x: 5}), (:U {k: 2, x: 6}), (:W {w: 1}), (:V {x: 5})")
	const match = "MATCH (a:U {k: 2}), (b:W), (v:V) "
	ways := map[string]func(q string) error{
		"Run": func(q string) error { // the same as RunInTx for a write
			_, err := mem3378Drain(e.RunAny(t.Context(), q, nil))
			return err
		},
		"RunInTx": func(q string) error {
			_, err := mem3378Drain(e.RunInTx(t.Context(), q, nil))
			return err
		},
		"BeginTx": func(q string) error {
			tx, err := e.BeginTx(t.Context())
			if err != nil {
				return err
			}
			_, err = mem3378Drain(tx.Exec(q, nil))
			return errors.Join(err, tx.Rollback())
		},
	}
	for _, q := range []string{
		match + "SET a.x = 5, a.y = 1",
		match + "SET a.x = 5, a.y = 1, a.y = 2",
		match + "SET a.y = 1, a.x = 5 SET a.z = a.x",
		match + "SET b.w = 1, a.x = 5, a.y = 1, a.y = 2",
		match + "SET b.w = 1, a.x = 5, a.y = 2",
		match + "REMOVE b.w SET a.x = 5, a.y = 2, a.y = 3",
		match + "SET b.w = 2, v:U, v.y = 1, v.y = 2",
		match + "SET a.x = 5, b.w = 2, b.w = 1 / 0",
		match + "SET b.w = 2, a += {x: 5, y: 1}, a.y = 2",
		match + "MERGE (c:U {k: 2}) ON MATCH SET b.w = 2, c.x = 5, c.y = 1, c.y = 2",
		match + "MERGE (c:U {k: 3}) ON CREATE SET b.w = 2, c.x = 5, c.y = 1, c.y = 2",
		match + "MERGE (a)-[r:R]->(b) ON CREATE SET r.y = 1, a.x = 5, r.y = 2",
	} {
		for way, run := range ways {
			if err := run(q); !errors.Is(err, exec.ErrConstraintViolation) {
				t.Errorf("%s: %s\ngives %v, want a violation of a constraint", way, q, err)
			}
		}
	}

	// The other transaction writes a.q, so every write of a is a conflict.
	for _, set := range []string{
		"SET a.w = 1, a.y = 1, a.y = 2", "SET b.w = 2, a.w = 1, a.y = 1, a.y = 2", "SET b.w = 2, a:Q, a.y = 1, a.y = 2",
		"MERGE (c:U {k: 2}) ON MATCH SET b.w = 2, c.w = 1, c.y = 1, c.y = 2",
	} {
		first, err := e.BeginTx(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mem3378Drain(first.Exec("MATCH (a:U {k: 2}) SET a.q = 1", nil)); err != nil {
			t.Fatal(err)
		}
		if err := ways["BeginTx"](match + set); !errors.Is(err, mvcc.ErrSerializationConflict) {
			t.Errorf("%s\ngives %v, want a conflict", set, err)
		}
		if err := first.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}
