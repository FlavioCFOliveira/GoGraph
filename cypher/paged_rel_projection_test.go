package cypher_test

// paged_rel_projection_test.go — rmp #3483: on the paged engine a relationship
// variable projected bare (`RETURN r`, `WITH r RETURN r`, OPTIONAL MATCH)
// lost its type and its properties, and a multi-type pattern reported the
// first declared type for every relationship. The projection's edge-variable
// path resolved the row's endpoints through the old engine's mapper, which is
// empty on a paged store, so it never read the relationship record. Found by
// the openCypher TCK run on the paged engine (27 scenarios, Match2/3/7,
// MatchWhere1/6, Remove3, Return3, Set1/2/6, With1/3/4, Graph5).

import (
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// pagedRelCell is the observable shape of one relationship cell.
type pagedRelCell struct {
	typ   string
	props string // rendered property map
	start uint64
	end   uint64
}

func TestPagedRelProjection_3483(t *testing.T) {
	t.Parallel()
	eng := openPagedFilterEngine(t, []string{
		`CREATE (:A {n: 1})-[:T {id: 7}]->(:B {n: 2}), (:A {n: 3})-[:U {w: 'x'}]->(:B {n: 4})`,
	})
	t7 := pagedRelCell{typ: "T", props: "{id: 7}"}
	ux := pagedRelCell{typ: "U", props: `{w: "x"}`}
	cases := []struct {
		name  string
		query string
		want  []pagedRelCell // sorted by type, endpoints ignored
	}{
		{"bare", `MATCH ()-[r]->() RETURN r`, []pagedRelCell{t7, ux}},
		{"with endpoints", `MATCH (a)-[r]->(b) RETURN r`, []pagedRelCell{t7, ux}},
		{"typed", `MATCH ()-[r:T]->() RETURN r`, []pagedRelCell{t7}},
		{"multi type", `MATCH ()-[r:T|U]->() RETURN r`, []pagedRelCell{t7, ux}},
		{"undirected", `MATCH ()-[r]-() RETURN r`, []pagedRelCell{t7, t7, ux, ux}},
		{"incoming", `MATCH (b:B)<-[r]-() RETURN r`, []pagedRelCell{t7, ux}},
		{"with forward", `MATCH ()-[r]->() WITH r RETURN r`, []pagedRelCell{t7, ux}},
		{"optional", `OPTIONAL MATCH (:A)-[r]->() RETURN r`, []pagedRelCell{t7, ux}},
		{"filtered", `MATCH ()-[r]->() WHERE r.id = 7 RETURN r`, []pagedRelCell{t7}},
	}
	for _, tc := range cases {
		for _, direct := range []bool{false, true} {
			name := tc.name + "/boxed"
			if direct {
				name = tc.name + "/direct"
			}
			t.Run(name, func(t *testing.T) {
				got := pagedRelCells(t, eng, tc.query, direct)
				if !slices.Equal(got, tc.want) {
					t.Fatalf("%s: got %+v, want %+v", tc.query, got, tc.want)
				}
			})
		}
	}
}

// pagedRelCells runs q, whose single column is a relationship, and returns its
// cells sorted by type then properties, with the endpoints zeroed after they
// are checked to be non-zero. direct reads them through [cypher.Entity]
// on a streamed Result (Engine.RunStreamed and Result.ReadEntitiesDirectly,
// the Bolt path), otherwise through ValueAt of an Engine.RunAny Result.
func pagedRelCells(t *testing.T, eng *cypher.Engine, q string, direct bool) []pagedRelCell {
	t.Helper()
	var (
		res *cypher.Result
		err error
	)
	if direct {
		res, err = eng.RunStreamed(t.Context(), q, nil)
	} else {
		res, err = eng.RunAny(t.Context(), q, nil)
	}
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() {
		if err := res.Close(); err != nil {
			t.Errorf("%s: close: %v", q, err)
		}
	}()
	if direct && !res.ReadEntitiesDirectly() {
		t.Fatalf("%s: result refused direct entity reads", q)
	}
	var out []pagedRelCell
	for res.Next() {
		var c pagedRelCell
		// A relationship forwarded through WITH is already boxed upstream and is
		// not an entity cell; a direct reader (Bolt) then reads ValueAt.
		e, isEntity := res.EntityAt(0)
		if direct && isEntity {
			if !e.IsRelationship() {
				t.Fatalf("%s: column 0 is a node entity", q)
			}
			props := expr.MapValue{}
			if err := e.Properties(func(k string, v lpg.PropertyValue) {
				props[k] = cypher.PropertyToValue(v)
			}); err != nil {
				t.Fatalf("%s: properties: %v", q, err)
			}
			c = pagedRelCell{typ: e.Type(), props: props.String(), start: e.StartID(), end: e.EndID()}
			if err := res.CheckRow(); err != nil {
				t.Fatalf("%s: check row: %v", q, err)
			}
		} else {
			rv, ok := res.ValueAt(0).(expr.RelationshipValue)
			if !ok {
				t.Fatalf("%s: column 0 is %T, want expr.RelationshipValue", q, res.ValueAt(0))
			}
			props := rv.Properties
			if props == nil {
				props = expr.MapValue{}
			}
			c = pagedRelCell{typ: rv.Type, props: props.String(), start: rv.StartID, end: rv.EndID}
		}
		if c.start == 0 || c.end == 0 || c.start == c.end {
			t.Fatalf("%s: relationship endpoints (%d, %d), want two distinct node ids", q, c.start, c.end)
		}
		c.start, c.end = 0, 0
		out = append(out, c)
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%s: rows: %v", q, err)
	}
	slices.SortFunc(out, func(a, b pagedRelCell) int {
		if a.typ != b.typ {
			return strings.Compare(a.typ, b.typ)
		}
		return strings.Compare(a.props, b.props)
	})
	return out
}
