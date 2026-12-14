package sim

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/schema"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// TestSimPagedWriteOverConcurrentDeleteConflicts is the regression test of
// task 3476's FINDINGs on the paged write path (graph/lpg/paged writeNode,
// writeRelProps; store/record RelWriter.Delete, DenseStore.placement and
// planAdd): a transaction that writes a node or a relationship its
// snapshot sees, after another transaction deleted it and committed, must be
// refused with a serialization conflict — a write-write conflict under
// snapshot isolation, which the caller retries — never with "node not found"
// or "relationship not found", which reports a record the snapshot does not
// see. A delete visible to the snapshot keeps the not-found answer.
func TestSimPagedWriteOverConcurrentDeleteConflicts(t *testing.T) {
	st, err := OpenSimStore(NewSimDisk(NewSeed(5), 0), simulatorStoreConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	eng := st.Engine()
	seed, deleter, writer := eng.NewSession(), eng.NewSession(), eng.NewSession()
	mustExecCommit(t, seed, "CREATE (:Person {name:'n'}), (:Person {name:'a'})-[:KNOWS {w:1}]->(:Person {name:'b'}), "+
		"(:Person {name:'c'}), (:Person {name:'d'}), (:Person {name:'e'})-[:KNOWS]->(:Person {name:'f'})", nil)

	for _, tc := range []struct {
		name, del, write string
	}{
		{"node property over a committed DETACH DELETE",
			"MATCH (n:Person {name:'n'}) DETACH DELETE n", "MATCH (n:Person {name:'n'}) SET n.age = 5"},
		{"relationship property over a committed relationship DELETE",
			"MATCH (:Person {name:'a'})-[r:KNOWS]->() DELETE r", "MATCH (:Person {name:'a'})-[r:KNOWS]->() SET r.w = 2"},
		{"relationship CREATE to an endpoint of a committed DETACH DELETE",
			"MATCH (n:Person {name:'d'}) DETACH DELETE n", "MATCH (a:Person {name:'c'}), (b:Person {name:'d'}) CREATE (a)-[:KNOWS]->(b)"},
		{"DETACH DELETE over a committed DELETE of one of its relationships",
			"MATCH (:Person {name:'e'})-[r:KNOWS]->() DELETE r", "MATCH (n:Person {name:'e'}) DETACH DELETE n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := writer.BeginTx(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }() // refused or not, the transaction ends here
			// Pin the snapshot before the delete commits.
			if _, err := tx.ExecAny("MATCH (n) RETURN count(n)", nil); err != nil {
				t.Fatal(err)
			}
			mustExecCommit(t, deleter, tc.del, nil)
			_, err = tx.ExecAny(tc.write, nil)
			if !errors.Is(err, mvcc.ErrSerializationConflict) {
				t.Fatalf("write over a delete committed after the snapshot: err = %v, want a serialization conflict", err)
			}
		})
	}
	// Control: once the delete is visible to the snapshot, the record is
	// simply gone — the write matches nothing and commits.
	mustExecCommit(t, writer, "MATCH (n:Person {name:'n'}) SET n.age = 5", nil)
	if n := engineCount(t, eng, "MATCH (n:Person {name:'n'}) RETURN count(n)"); n != 0 {
		t.Fatalf("deleted node still visible: %d", n)
	}
}

// TestSimPagedValidateNodeReadsTheStore is the regression test of task 3476's
// FINDING on graph/lpg ValidateNode: on a graph backed by the paged store the
// node lives in the store, not in the skeleton's key mapper, and ValidateNode
// reported every node clean. A value planted while no validator was installed
// must be reported once the schema is installed again; a clean node must pass.
func TestSimPagedValidateNodeReadsTheStore(t *testing.T) {
	st, err := OpenSimStore(NewSimDisk(NewSeed(6), 0), simulatorStoreConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	g := st.Store().Graph()
	if err := g.SetNodeLabel("v1", tsEngineLabel); err != nil {
		t.Fatal(err)
	}
	if err := g.SetNodeProperty("v1", tsEngineKeyName, lpg.StringValue("v1")); err != nil {
		t.Fatal(err)
	}
	// Planted with no validator installed: a STRING age the schema forbids.
	if err := g.SetNodeProperty("v1", tsEngineKeyAge, lpg.StringValue("old")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := typedSchemaInstall(g, typedSchemaEngineDecls(), map[string][]string{tsEngineLabel: {tsEngineKeyName}}); err != nil {
		t.Fatal(err)
	}
	if err := g.ValidateNode("v1"); !errors.Is(err, schema.ErrTypeMismatch) {
		t.Fatalf("ValidateNode over a planted STRING age = %v, want a type mismatch", err)
	}
	if err := g.SetNodeProperty("v1", tsEngineKeyAge, lpg.Int64Value(30)); err != nil {
		t.Fatal(err)
	}
	if err := g.ValidateNode("v1"); err != nil {
		t.Fatalf("ValidateNode over a repaired node = %v, want nil", err)
	}
}
