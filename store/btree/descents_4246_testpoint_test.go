//go:build gograph_testpoint

package btree_test

// descents_4246_testpoint_test.go — the searches of the trees of the user keys that Cypher writes make (rmp #4246).
// Layer: short.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
)

// TestCypherSearchesNoKeyTree_4246: after the first creation of a store no CREATE and no MERGE searches the trees of the keys, so
// none writes to them or logs a change of them.
func TestCypherSearchesNoKeyTree_4246(t *testing.T) {
	testfw.Begin(t)
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	run := func(q string) {
		t.Helper()
		res, err := eng.RunInTx(t.Context(), q, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		for res.Next() { //nolint:revive // the rows are not looked at
		}
		if err := res.Close(); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	run(`CREATE (:P)`)
	for _, q := range []string{
		`CREATE (:P)`,
		`UNWIND range(1, 50) AS i CREATE (:P {i: i})`,
		`UNWIND range(1, 5) AS i MERGE (n:M {i: i})`,
		`MERGE (a:X {i: 1})-[:R]->(b:Y {i: 2})`,
	} {
		byKey, byID := btree.Descents(btree.TreeIDByKey), btree.Descents(btree.TreeKeyByID)
		run(q)
		byKey, byID = btree.Descents(btree.TreeIDByKey)-byKey, btree.Descents(btree.TreeKeyByID)-byID
		if byKey != 0 || byID != 0 {
			t.Errorf("%s: %d searches of ID_BY_KEY and %d of KEY_BY_ID, want none", q, byKey, byID)
		}
	}
}
