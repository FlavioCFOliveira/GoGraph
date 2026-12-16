package cypher_test

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// edgeStateDump renders every relationship's handle-keyed type and properties,
// every pair's union surfaces, and the query-visible relationships, so two
// graphs can be compared edge by edge.
func edgeStateDump(t *testing.T, g *lpg.Graph[string, float64]) string {
	t.Helper()
	p := lpgtest.Project(t, g)
	var rows []string
	portIWalk(t, g, func(_ graph.NodeID, s string) bool {
		seen := map[string]bool{}
		for d := range p.Neighbours(s) {
			if seen[d] {
				continue
			}
			seen[d] = true
			for _, h := range portIHandles(t, g, s, d) {
				labels := g.EdgeLabelsByHandle(s, d, h)
				sort.Strings(labels)
				rows = append(rows, fmt.Sprintf("handle %s->%s#%d labels=%v props=%s",
					s, d, h, labels, propString(g.EdgePropertiesByHandle(s, d, h))))
				pair := g.EdgeLabels(s, d)
				sort.Strings(pair)
				rows = append(rows, fmt.Sprintf("pair %s->%s labels=%v props=%s", s, d, pair, propString(g.EdgeProperties(s, d))))
			}
		}
		return true
	})
	sort.Strings(rows)
	r, err := cypher.NewEngine(g).Run(context.Background(),
		"MATCH (a)-[r]->(b) RETURN a.id AS a, b.id AS b, type(r) AS t, properties(r) AS p ORDER BY a, b, t", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for r.Next() {
		rows = append(rows, fmt.Sprint(r.Record()))
	}
	return strings.Join(rows, "\n")
}

func propString(m map[string]lpg.PropertyValue) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := ""
	for _, k := range keys {
		out += fmt.Sprintf("%s:%v;", k, m[k])
	}
	return out
}

// TestDurableEdgeInstanceWrites_SurviveRecovery pins rmp
// #2968. The durable engine's SetEdgeLabelAt, SetEdgePropertyAt and
// RemoveEdgeInstance used to write the per-CREATE-ordinal edge side store, which
// has no WAL frame: the effect lived in memory only, and a deleted
// relationship's ordinal entry outlived it. The store is retired on the durable
// path; every relationship's type and properties live in the handle store, which
// is WAL-described. Checked: after recovery every relationship's labels and
// properties — by handle, per pair, and as a query sees them — equal the
// acknowledged state, on parallel and on single-relationship pairs. (The
// ordinal side store does not exist on the paged engine, rmp #3532.)
func TestDurableEdgeInstanceWrites_SurviveRecovery(t *testing.T) {
	shapes := []struct {
		name string
		qs   []string
	}{
		{"parallel pairs", []string{
			"CREATE (:A {id:1}), (:B {id:2})",
			"MATCH (a:A),(b:B) CREATE (a)-[:T {p:1}]->(b)",
			"MATCH (a:A),(b:B) CREATE (a)-[:U {p:2}]->(b)",
			"MATCH (a:A),(b:B) CREATE (a)-[:W {p:5}]->(b)",
			"MATCH ()-[r:U]->() SET r.q = 3 REMOVE r.p",
			"MATCH ()-[r:T]->() DELETE r",
			"MATCH (a:A),(b:B) MERGE (a)-[:V {p:4}]->(b)",
		}},
		{"single pairs", []string{
			"CREATE (:A {id:1}), (:B {id:2}), (:C {id:3})",
			"MATCH (a:A),(b:B) CREATE (a)-[:T {p:1}]->(b)",
			"MATCH (b:B),(c:C) CREATE (b)-[:U {p:2}]->(c)",
			"MATCH ()-[r:T]->() SET r.q = 3 REMOVE r.p",
			"MATCH ()-[r:U]->() DELETE r",
			"MATCH (b:B),(c:C) MERGE (b)-[:V {p:4}]->(c)",
		}},
	}
	for _, sh := range shapes {
		t.Run(sh.name, func(t *testing.T) {
			st := portINewStore(t, store.Options[string, float64]{})
			g, eng := st.Graph(), st.eng
			for _, q := range sh.qs {
				noopRunAuto(t, eng, q)
			}
			mem := edgeStateDump(t, g)
			// The control: the acknowledged state carries every operation's effect,
			// so an empty dump cannot make the comparison below pass.
			for _, want := range []string{`t:"V"`, "q: 3", "handle "} {
				if !strings.Contains(mem, want) {
					t.Fatalf("the acknowledged state lacks %q:\n%s", want, mem)
				}
			}
			st.Reopen()
			if rec := edgeStateDump(t, st.Graph()); rec != mem {
				t.Errorf("recovered relationships differ from the acknowledged state\n--- memory\n%s\n--- recovered\n%s", mem, rec)
			}
		})
	}
}
