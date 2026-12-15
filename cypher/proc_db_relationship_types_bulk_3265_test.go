package cypher_test

// proc_db_relationship_types_bulk_3265_test.go — rmp #3265: CALL
// db.relationshipTypes() lists the types of a bulk-imported graph, on the
// in-memory and on the store-backed wiring, and of a Cypher-created graph.
//
// Layer: short.

import (
	"context"
	"errors"
	"path/filepath"
	"sort"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/legacystore"
	"github.com/FlavioCFOliveira/GoGraph/store/bulkimport"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// relTypes3265 is the type set every graph of this file holds.
var relTypes3265 = []string{"IS_LOCATED_IN", "KNOWS", "WORK_AT"}

// bulkBuilder3265 bulk-imports three persons, a city and a company joined by
// KNOWS (twice), IS_LOCATED_IN and WORK_AT edges.
func bulkBuilder3265(t *testing.T) *bulkimport.Builder[float64] {
	t.Helper()
	b := bulkimport.New[float64](bulkimport.Options{})
	if err := b.AddNodes([]bulkimport.Node{
		{Key: "p1", Labels: []string{"Person"}}, {Key: "p2", Labels: []string{"Person"}},
		{Key: "city", Labels: []string{"City"}}, {Key: "co", Labels: []string{"Company"}},
	}); err != nil {
		t.Fatalf("AddNodes: %v", err)
	}
	if err := b.AddEdges([]bulkimport.Edge[float64]{
		{Src: "p1", Dst: "p2", Type: "KNOWS"}, {Src: "p2", Dst: "p1", Type: "KNOWS"},
		{Src: "p1", Dst: "city", Type: "IS_LOCATED_IN"}, {Src: "p2", Dst: "co", Type: "WORK_AT"},
	}); err != nil {
		t.Fatalf("AddEdges: %v", err)
	}
	if _, err := b.Finish(); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	return b
}

// relationshipTypes3265 runs CALL db.relationshipTypes() and returns the sorted
// type names.
func relationshipTypes3265(t *testing.T, eng *cypher.Engine) []string {
	t.Helper()
	res, err := eng.Run(context.Background(), `CALL db.relationshipTypes() YIELD relationshipType`, nil)
	if err != nil {
		t.Fatalf("CALL db.relationshipTypes(): %v", err)
	}
	rows := collectProc(t, res)
	got := make([]string, 0, len(rows))
	for _, row := range rows {
		got = append(got, row["relationshipType"])
	}
	sort.Strings(got)
	return got
}

func assertRelTypes3265(t *testing.T, got []string) {
	t.Helper()
	if len(got) != len(relTypes3265) {
		t.Fatalf("db.relationshipTypes() = %v, want %v", got, relTypes3265)
	}
	for i := range got {
		if got[i] != relTypes3265[i] {
			t.Fatalf("db.relationshipTypes() = %v, want %v", got, relTypes3265)
		}
	}
}

// TestProcDbRelationshipTypes_BulkImportedMemory_3265: the in-memory engine
// over a bulk-imported graph lists its three types. Before the fix: no rows.
func TestProcDbRelationshipTypes_BulkImportedMemory_3265(t *testing.T) {
	t.Parallel()
	assertRelTypes3265(t, relationshipTypes3265(t, cypher.NewEngine(bulkBuilder3265(t).Graph())))
}

// TestProcDbRelationshipTypes_BulkImportedStore_3265: a bulk-imported graph
// published as a store and reopened with legacystore.Open lists its three types on
// the store-backed engine. Before the fix: no rows.
func TestProcDbRelationshipTypes_BulkImportedStore_3265(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "store")
	if _, err := bulkimport.Publish(context.Background(), dir, bulkBuilder3265(t)); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	o, err := legacystore.Open(dir, legacyOptions())
	if err != nil {
		t.Fatalf("legacystore.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := o.Close(); err != nil && !errors.Is(err, wal.ErrWriterClosed) {
			t.Errorf("store.Close: %v", err)
		}
	})
	assertRelTypes3265(t, relationshipTypes3265(t, legacyEngine(o)))
}

// TestProcDbRelationshipTypes_CypherCreated_3265: the same types created by
// Cypher are listed once each.
func TestProcDbRelationshipTypes_CypherCreated_3265(t *testing.T) {
	t.Parallel()
	eng := cypher.NewEngine(newProcTestGraph())
	res, err := eng.RunInTx(context.Background(),
		`CREATE (p1:Person)-[:KNOWS]->(p2:Person), (p2)-[:KNOWS]->(p1), (p1)-[:IS_LOCATED_IN]->(:City), (p2)-[:WORK_AT]->(:Company)`, nil)
	if err != nil {
		t.Fatalf("CREATE: %v", err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertRelTypes3265(t, relationshipTypes3265(t, eng))
}
