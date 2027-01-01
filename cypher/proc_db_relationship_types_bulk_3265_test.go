package cypher_test

// proc_db_relationship_types_bulk_3265_test.go — rmp #3265: CALL
// db.relationshipTypes() lists the types of a bulk-built store
// (store/bulk.Build, rmp #3532) and of a Cypher-created graph.
//
// Layer: short.

import (
	"context"
	"slices"
	"sort"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// relTypes3265 is the type set every graph of this file holds.
var relTypes3265 = []string{"IS_LOCATED_IN", "KNOWS", "WORK_AT"}

// bulkEngine3265 bulk-builds three persons, a city and a company joined by
// KNOWS (twice), IS_LOCATED_IN and WORK_AT relationships, and returns the
// engine over the store.
func bulkEngine3265(t *testing.T) *cypher.Engine {
	t.Helper()
	return portDBulkStore(t, []portDBulkNode{
		{Key: "p1", Labels: []string{"Person"}}, {Key: "p2", Labels: []string{"Person"}},
		{Key: "city", Labels: []string{"City"}}, {Key: "co", Labels: []string{"Company"}},
	}, []portDBulkRel{
		{Src: "p1", Dst: "p2", Type: "KNOWS"}, {Src: "p2", Dst: "p1", Type: "KNOWS"},
		{Src: "p1", Dst: "city", Type: "IS_LOCATED_IN"}, {Src: "p2", Dst: "co", Type: "WORK_AT"},
	})
}

// relationshipTypes3265 runs CALL db.relationshipTypes() and returns the sorted
// type names.
func relationshipTypes3265(t *testing.T, eng *cypher.Engine) []string {
	t.Helper()
	res, err := eng.Run(context.Background(), `CALL db.relationshipTypes() YIELD relationshipType`, nil)
	if err != nil {
		t.Fatalf("CALL db.relationshipTypes(): %v", err)
	}
	rows := portDCollectStrings(t, res)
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

// TestProcDbRelationshipTypes_BulkImportedStore_3265: a bulk-built store,
// opened with store.OpenCtx, lists its three types on the store-backed engine.
// Before the fix (on the old bulk importer): no rows.
func TestProcDbRelationshipTypes_BulkImportedStore_3265(t *testing.T) {
	t.Parallel()
	assertRelTypes3265(t, relationshipTypes3265(t, bulkEngine3265(t)))
}

// TestProcDbRelationshipTypes_CypherCreated_3265: the same types created by
// Cypher are listed once each.
func TestProcDbRelationshipTypes_CypherCreated_3265(t *testing.T) {
	t.Parallel()
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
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

// TestSchemaVisualization_BulkImportedStore: db.schema.visualization() lists the types of
// a bulk-built store between the labels they join (rmp #3271).
func TestSchemaVisualization_BulkImportedStore(t *testing.T) {
	testfw.Begin(t).Parallel()
	res, err := bulkEngine3265(t).Run(t.Context(), `CALL db.schema.visualization() YIELD nodes, relationships
		UNWIND relationships AS r RETURN [n IN nodes WHERE id(n) = id(startNode(r)) | n.name][0] + '-' + type(r) + '-' +
			[n IN nodes WHERE id(n) = id(endNode(r)) | n.name][0] AS s`, nil)
	if err != nil {
		t.Fatal(err)
	}
	rows := portDCollectStrings(t, res)
	got := make([]string, 0, len(rows))
	for _, row := range rows {
		got = append(got, row["s"])
	}
	sort.Strings(got)
	if want := []string{"Person-IS_LOCATED_IN-City", "Person-KNOWS-Person", "Person-WORK_AT-Company"}; !slices.Equal(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
}
