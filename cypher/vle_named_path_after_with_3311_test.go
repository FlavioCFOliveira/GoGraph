package cypher_test

// vle_named_path_after_with_3311_test.go — rmp #3311: a named variable-length
// path bound in a MATCH that follows a projection boundary came back corrupted
// (`p` null, `length(p)` the size of the raw hop list, `nodes(p)` of size 0 or
// 1). Two independent causes:
//
//   - correlated shape (`MATCH (m) WITH m MATCH p = (m)-[*]-(x)`): the source
//     cell carried across the WITH is a NodeValue, and VarLengthExpand copied it
//     verbatim into slot 0 of the hop list, which every decoder reads as a
//     NodeID;
//   - uncorrelated shape (`WITH 1 AS one MATCH p = (m)-[*]-(x)`): the plain
//     Apply rebase shifted the path's legacy list column but not the segment
//     columns the decoder reads.
//
// Every case runs on a Cypher-created graph and on the same graph bulk-imported
// through store/bulkimport, and is checked against the value the same pattern
// yields with no projection boundary in front of it.
//
// Layer: short.

import (
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/bulkimport"
)

// The fixture: an undirected-reachable chain a <-R- x -R-> b <-R- y -R-> c
// (x, y are :C, the rest :E) and a directed chain d -S-> e -S-> f -S-> g. Every
// relationship carries a distinct integer i so relationships(p) is checkable.
const create3311 = "CREATE (a:E {k:'a'}), (b:E {k:'b'}), (c:E {k:'c'}), (x:C {k:'x'}), (y:C {k:'y'}), " +
	"(d:E {k:'d'}), (e:E {k:'e'}), (f:E {k:'f'}), (g:E {k:'g'}), " +
	"(x)-[:R {i: 1}]->(a), (x)-[:R {i: 2}]->(b), (y)-[:R {i: 3}]->(b), (y)-[:R {i: 4}]->(c), " +
	"(d)-[:S {i: 10}]->(e), (e)-[:S {i: 11}]->(f), (f)-[:S {i: 12}]->(g)"

func engines3311(t *testing.T) map[string]*cypher.Engine {
	t.Helper()
	cy := newEngine3040()
	mustRun3040(t, cy, create3311)

	b := bulkimport.New[float64](bulkimport.Options{})
	nodes := make([]bulkimport.Node, 0, 9)
	for _, k := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		nodes = append(nodes, bulkimport.Node{Key: k, Labels: []string{"E"}, Properties: map[string]lpg.PropertyValue{"k": lpg.StringValue(k)}})
	}
	for _, k := range []string{"x", "y"} {
		nodes = append(nodes, bulkimport.Node{Key: k, Labels: []string{"C"}, Properties: map[string]lpg.PropertyValue{"k": lpg.StringValue(k)}})
	}
	if err := b.AddNodes(nodes); err != nil {
		t.Fatalf("AddNodes: %v", err)
	}
	edge := func(s, d, typ string, i int64) bulkimport.Edge[float64] {
		return bulkimport.Edge[float64]{Src: s, Dst: d, Type: typ, Properties: map[string]lpg.PropertyValue{"i": lpg.Int64Value(i)}}
	}
	if err := b.AddEdges([]bulkimport.Edge[float64]{
		edge("x", "a", "R", 1), edge("x", "b", "R", 2), edge("y", "b", "R", 3), edge("y", "c", "R", 4),
		edge("d", "e", "S", 10), edge("e", "f", "S", 11), edge("f", "g", "S", 12),
	}); err != nil {
		t.Fatalf("AddEdges: %v", err)
	}
	if _, err := b.Finish(); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	return map[string]*cypher.Engine{"cypher": cy, "bulk": cypher.NewEngine(b.Graph())}
}

// tail3311 is the projection every query ends with. It exposes the path, its
// length, its node keys and its relationship ids, each derived from p.
const tail3311 = " RETURN p, length(p) AS l, size(nodes(p)) AS n, " +
	"[v IN nodes(p) | v.k] AS ns, [r IN relationships(p) | r.i] AS rs"

// paths3311 runs q and returns one canonical line per row, sorted. It fails the
// test unless p is a PathValue whose shape agrees with length(p), nodes(p) and
// relationships(p).
func paths3311(t *testing.T, eng *cypher.Engine, q string) []string {
	t.Helper()
	_, rows := mustRun3040(t, eng, q)
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		pv, ok := row["p"].(expr.PathValue)
		if !ok {
			t.Errorf("%s: p = %v (%T), want a path", q, row["p"], row["p"])
			continue
		}
		l, _ := row["l"].(expr.IntegerValue)
		n, _ := row["n"].(expr.IntegerValue)
		if int(l) != len(pv.Relationships) || int(n) != len(pv.Nodes) || int(n) != int(l)+1 {
			t.Errorf("%s: length(p) = %v, size(nodes(p)) = %v, p has %d nodes and %d relationships",
				q, row["l"], row["n"], len(pv.Nodes), len(pv.Relationships))
		}
		out = append(out, fmt.Sprintf("%v %v", row["ns"], row["rs"]))
	}
	slices.Sort(out)
	return out
}

func TestVLENamedPathAfterWith_3311(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// base is the pattern with no projection boundary; q the shapes under
		// test, each of which must return exactly what base returns.
		base string
		q    []string
		want []string
	}{
		{
			name: "undirected min..max",
			base: "MATCH p = (m:E {k:'a'})-[:R*2..4]-(x:E)",
			q: []string{
				"MATCH (m:E {k:'a'}) WITH m MATCH p = (m)-[:R*2..4]-(x:E)",
				"MATCH (m:E {k:'a'}) WITH DISTINCT m MATCH p = (m)-[:R*2..4]-(x:E)",
				"WITH 1 AS one MATCH p = (m:E {k:'a'})-[:R*2..4]-(x:E)",
				"MATCH (m:E {k:'a'}) WITH m, 1 AS one MATCH p = (m)-[:R*2..4]-(x:E)",
			},
			want: []string{`["a", "x", "b"] [1, 2]`, `["a", "x", "b", "y", "c"] [1, 2, 3, 4]`},
		},
		{
			name: "undirected ..max untyped",
			base: "MATCH p = (m:E {k:'a'})-[*..4]-(x:E)",
			q: []string{
				"MATCH (m:E {k:'a'}) WITH m MATCH p = (m)-[*..4]-(x:E)",
				"WITH 1 AS one MATCH p = (m:E {k:'a'})-[*..4]-(x:E)",
			},
			want: []string{`["a", "x", "b"] [1, 2]`, `["a", "x", "b", "y", "c"] [1, 2, 3, 4]`},
		},
		{
			name: "directed outgoing min..max",
			base: "MATCH p = (m:E {k:'d'})-[:S*2..3]->(x:E)",
			q: []string{
				"MATCH (m:E {k:'d'}) WITH m MATCH p = (m)-[:S*2..3]->(x:E)",
				"WITH 1 AS one MATCH p = (m:E {k:'d'})-[:S*2..3]->(x:E)",
			},
			want: []string{`["d", "e", "f", "g"] [10, 11, 12]`, `["d", "e", "f"] [10, 11]`},
		},
		{
			name: "directed outgoing ..max",
			base: "MATCH p = (m:E {k:'d'})-[:S*..2]->(x)",
			q: []string{
				"MATCH (m:E {k:'d'}) WITH m MATCH p = (m)-[:S*..2]->(x)",
				"WITH 1 AS one MATCH p = (m:E {k:'d'})-[:S*..2]->(x)",
			},
			want: []string{`["d", "e", "f"] [10, 11]`, `["d", "e"] [10]`},
		},
		{
			name: "directed incoming exact",
			base: "MATCH p = (m:E {k:'g'})<-[:S*2]-(x)",
			q: []string{
				"MATCH (m:E {k:'g'}) WITH m MATCH p = (m)<-[:S*2]-(x)",
				"WITH 1 AS one MATCH p = (m:E {k:'g'})<-[:S*2]-(x)",
			},
			want: []string{`["g", "f", "e"] [12, 11]`},
		},
		{
			name: "both endpoints bound",
			base: "MATCH p = (m:E {k:'a'})-[:R*1..4]-(z:E {k:'c'})",
			q: []string{
				"MATCH (m:E {k:'a'}), (z:E {k:'c'}) WITH m, z MATCH p = (m)-[:R*1..4]-(z)",
				"MATCH (z:E {k:'c'}) WITH z MATCH p = (m:E {k:'a'})-[:R*1..4]-(z)",
			},
			want: []string{`["a", "x", "b", "y", "c"] [1, 2, 3, 4]`},
		},
		{
			name: "zero-length lower bound",
			base: "MATCH p = (m:E {k:'d'})-[:S*0..1]->(x)",
			q: []string{
				"MATCH (m:E {k:'d'}) WITH m MATCH p = (m)-[:S*0..1]->(x)",
				"WITH 1 AS one MATCH p = (m:E {k:'d'})-[:S*0..1]->(x)",
			},
			want: []string{`["d", "e"] [10]`, `["d"] []`},
		},
		{
			// Sibling boundaries that also hand the start node to the expansion
			// as a NodeValue, or place the expansion in an Apply arm.
			name: "UNWIND, OPTIONAL MATCH and CALL subquery",
			base: "MATCH p = (m:E {k:'a'})-[:R*2..4]-(x:E)",
			q: []string{
				"MATCH (m0:E {k:'a'}) WITH collect(m0) AS ms UNWIND ms AS m MATCH p = (m)-[:R*2..4]-(x:E)",
				"UNWIND [1] AS one MATCH p = (m:E {k:'a'})-[:R*2..4]-(x:E)",
				"MATCH (m:E {k:'a'}) WITH m OPTIONAL MATCH p = (m)-[:R*2..4]-(x:E)",
				"MATCH (m:E {k:'a'}) CALL { WITH m MATCH p = (m)-[:R*2..4]-(x:E) RETURN p } WITH p",
				"MATCH (m:E {k:'a'}) WITH m MATCH p = (m)-[:R*2..4]-(x:E) WITH p",
			},
			want: []string{`["a", "x", "b"] [1, 2]`, `["a", "x", "b", "y", "c"] [1, 2, 3, 4]`},
		},
	}
	for name, eng := range engines3311(t) {
		for _, tc := range cases {
			slices.Sort(tc.want)
			if got := paths3311(t, eng, tc.base+tail3311); !slices.Equal(got, tc.want) {
				t.Fatalf("%s %s: baseline %q = %q, want %q", name, tc.name, tc.base, got, tc.want)
			}
			for _, q := range tc.q {
				if got := paths3311(t, eng, q+tail3311); !slices.Equal(got, tc.want) {
					t.Errorf("%s %s: %q = %q, want %q", name, tc.name, q, got, tc.want)
				}
			}
		}
	}
}

// TestVLENamedRelListAfterWith_3311: a named variable-length relationship
// variable decodes the same hop list. After a WITH its first relationship was
// built from node 0 instead of the start node, so startNode(r[0]) was wrong.
func TestVLENamedRelListAfterWith_3311(t *testing.T) {
	t.Parallel()
	const want = `[["x", "a", 1], ["x", "b", 2]]`
	for name, eng := range engines3311(t) {
		for _, q := range []string{
			"MATCH (m:E {k:'a'})-[r:R*2]-(x:E)",
			"MATCH (m:E {k:'a'}) WITH m MATCH (m)-[r:R*2]-(x:E)",
			"WITH 1 AS one MATCH (m:E {k:'a'})-[r:R*2]-(x:E)",
		} {
			full := q + " RETURN [e IN r | [startNode(e).k, endNode(e).k, e.i]] AS rs"
			_, rows := mustRun3040(t, eng, full)
			if len(rows) != 1 {
				t.Fatalf("%s: %q returned %d rows, want 1", name, full, len(rows))
			}
			if got := rows[0]["rs"].String(); got != want {
				t.Errorf("%s: %q = %s, want %s", name, full, got, want)
			}
		}
	}
}
