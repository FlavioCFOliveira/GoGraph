package cypher_test

// deleted_relationship_3793_test.go — rmp #3793: type() of a relationship the
// statement deleted returns its type on every row that binds it, whichever row
// or clause deleted it, and its properties raise EntityNotFound (TCK Return2
// [14], [17]).
//
// Layer: short.

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// deletedRelEngine returns an engine over the graph setup creates.
func deletedRelEngine(t testing.TB, setup string) *cypher.Engine {
	t.Helper()
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	if setup != "" {
		projectionRows(t, eng, setup)
	}
	return eng
}

func TestDeletedRelationshipType_3793(t *testing.T) {
	testfw.Begin(t).Parallel()
	const one = "CREATE (:A)-[:R {num: 7}]->(:B)"
	const storedStart = "id(startNode(r)) = id(CASE WHEN a:A THEN a ELSE b END)"
	for _, c := range []struct {
		name, setup, stmt string
		want              []string // sorted
	}{
		{"DELETE, both rows of an undirected match", one,
			"MATCH (a)-[r]-(b) DELETE r RETURN type(r)", []string{`"R"`, `"R"`}},
		{"DELETE keeps the stored start node", one,
			"MATCH (a)-[r]-(b) DELETE r RETURN type(r), " + storedStart, []string{`"R"|true`, `"R"|true`}},
		{"DELETE of parallel relationships", "CREATE (a:A)-[:R]->(b:B), (a)-[:S]->(b)",
			"MATCH (a)-[r]-(b) DELETE r RETURN type(r)", []string{`"R"`, `"R"`, `"S"`, `"S"`}},
		{"DETACH DELETE of the start node", one,
			"MATCH (a:A)-[r]->(b) DETACH DELETE a RETURN type(r)", []string{`"R"`}},
		{"DETACH DELETE of the end node", one,
			"MATCH (a:A)-[r]->(b) DETACH DELETE b RETURN type(r)", []string{`"R"`}},
		{"DETACH DELETE, a type alternative", one,
			"MATCH (a)-[r:S|R]-(b) DETACH DELETE a RETURN type(r)", []string{`"R"`, `"R"`}},
		{"DETACH DELETE, relationships of a path", one,
			"MATCH p = (a:A)-[*1..2]->(b) DETACH DELETE a RETURN [x IN relationships(p) | type(x)]", []string{`["R"]`}},
		{"DETACH DELETE, a variable-length list", one,
			"MATCH (a:A)-[rs*1..2]->(b) DETACH DELETE a RETURN [x IN rs | type(x)]", []string{`["R"]`}},
		{"DETACH DELETE, then a write reads the type", "CREATE (a:A)-[:R]->(b:B)",
			"MATCH (a:A)-[r]->(b) DETACH DELETE a SET b.t = type(r) RETURN b.t", []string{`"R"`}},
		{"a relationship the statement created", "",
			"CREATE (:X)-[:NEW]->(:X) WITH count(*) AS c MATCH (a)-[r]-(b) DELETE r RETURN type(r)", []string{`"NEW"`, `"NEW"`}},
		{"a relationship the statement created, DETACH DELETE", "",
			"CREATE (:X)-[:NEW]->(:Y) WITH count(*) AS c MATCH (a:X)-[r]->(b) DETACH DELETE a RETURN type(r)", []string{`"NEW"`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := projectionRows(t, deletedRelEngine(t, c.setup), c.stmt)
			slices.Sort(got)
			if !slices.Equal(got, c.want) {
				t.Errorf("%s\n got %q\nwant %q", c.stmt, got, c.want)
			}
		})
	}
}

// TestDeletedRelationshipProperty_3793 checks that a property of a relationship
// that DETACH DELETE removed is an error, as after DELETE, and not null.
func TestDeletedRelationshipProperty_3793(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, "CREATE (:A)-[:R {num: 7}]->(:B)")
	const stmt = "MATCH (a:A)-[r]->(b) DETACH DELETE a RETURN r.num"
	res, err := eng.RunInTx(context.Background(), stmt, nil)
	if err == nil {
		for res.Next() {
			t.Errorf("%s returned %v", stmt, res.ValueAt(0))
		}
		err = res.Err()
		if cerr := res.Close(); err == nil {
			err = cerr
		}
	}
	if err == nil || !strings.Contains(err.Error(), "EntityNotFound") {
		t.Errorf("%s: error %v, want EntityNotFound", stmt, err)
	}
}

// TestDeletedRelationshipExplicitTx_3793 deletes, in a later statement of one
// transaction, a relationship an earlier statement of it created: the starting
// point is the deleting statement, not the transaction.
func TestDeletedRelationshipExplicitTx_3793(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, "")
	tx, err := eng.BeginTx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := tx.Rollback(); err != nil {
			t.Errorf("rollback: %v", err)
		}
	}()
	if _, err := tx.Exec("CREATE (:A)-[:R]->(:B)", nil); err != nil {
		t.Fatal(err)
	}
	res, err := tx.Exec("MATCH (a)-[r]-(b) DELETE r RETURN type(r)", nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for res.Next() {
		got = append(got, res.ValueAt(0).String())
	}
	if err := res.Err(); err != nil {
		t.Fatal(err)
	}
	if want := []string{`"R"`, `"R"`}; !slices.Equal(got, want) {
		t.Errorf("type(r) = %q, want %q", got, want)
	}
	if err := res.Close(); err != nil {
		t.Error(err)
	}
}
