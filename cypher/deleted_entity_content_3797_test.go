package cypher_test

// deleted_entity_content_3797_test.go — rmp #3797: properties(), keys() and
// labels() of an entity the statement has deleted raise EntityNotFound:
// DeletedEntityAccess, as a property read does (TCK Return2 [15] to [17]). So do a
// subscript and a map projection of it (rmp #3811).
//
// Layer: short.

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestDeletedEntityContent_3797(t *testing.T) {
	testfw.Begin(t).Parallel()
	const setup = "CREATE (:A {id: 1})-[:R {num: 7}]->(:B {id: 2}), (:Lone {id: 3})"
	node := []string{"properties(x)", "keys(x)", "size(keys(x))", "x['id']", "x[toLower('NUM')]", "x {.id}", "x {.*}", "x {k: 1, .num}", "labels(x)"}
	rel := node[:len(node)-1]
	for _, c := range []struct {
		name, stmt string
		reads      []string
	}{
		{"node, DELETE", "MATCH (x:Lone) DELETE x", node},
		{"node, DETACH DELETE", "MATCH (x:A) DETACH DELETE x", node},
		{"node, deleted on another row", "MATCH (a)--(x) DETACH DELETE a", node},
		{"relationship, DELETE", "MATCH (:A)-[x]->() DELETE x", rel},
		{"relationship, deleted on another row", "MATCH ()-[x]-() DELETE x", rel},
		{"relationship, DETACH DELETE of its node", "MATCH (a:A)-[x]->() DETACH DELETE a", rel},
	} {
		for _, read := range c.reads {
			t.Run(c.name+", "+read, func(t *testing.T) {
				t.Parallel()
				eng := deletedRelEngine(t, setup)
				stmt := c.stmt + " RETURN " + read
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
				if err == nil || !strings.Contains(err.Error(), "EntityNotFound: DeletedEntityAccess") {
					t.Errorf("%s: error %v, want EntityNotFound: DeletedEntityAccess", stmt, err)
				}
			})
		}
	}
	// An entity the statement leaves in place is still read.
	eng := deletedRelEngine(t, setup)
	const kept = "MATCH (a:A)-[r]->(b) DELETE r RETURN keys(a), properties(b), labels(b)"
	if got, want := projectionRows(t, eng, kept), []string{`["id"]|{id: 2}|["B"]`}; !slices.Equal(got, want) {
		t.Errorf("%s = %v, want %v", kept, got, want)
	}
}
