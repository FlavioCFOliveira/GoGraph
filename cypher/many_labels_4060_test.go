package cypher_test

// Statements over nodes with many labels and relationships of many types (rmp #4060).
// Layer: short; the types of the report (70,000) in soak.

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// labels4060 returns the labels p<from> to p<to-1> as a pattern takes them.
func labels4060(p string, from, to int) string {
	var b strings.Builder
	for i := from; i < to; i++ {
		fmt.Fprintf(&b, ":%s%04d", p, i)
	}
	return b.String()
}

// one4060 returns the single integer q returns.
func one4060(t *testing.T, e *cypher.Engine, q string) string {
	t.Helper()
	res, err := e.Run(t.Context(), q, nil)
	if err != nil {
		t.Fatalf("%.80s: %v", q, err)
	}
	out := ""
	for res.Next() {
		for _, v := range res.Record() {
			out += fmt.Sprint(v)
		}
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		t.Fatalf("%.80s: %v", q, err)
	}
	return out
}

func must4060(t *testing.T, e *cypher.Engine, q string) {
	t.Helper()
	if err := finishShape(e.RunAny(t.Context(), q, nil)); err != nil {
		t.Fatalf("%.80s: %v", q, err)
	}
}

// TestManyLabels_OneStatement: a relationship between nodes with many labels costs memory in
// proportion to the labels and not to their pairs, and one statement deletes what it made.
func TestManyLabels_OneStatement(t *testing.T) {
	testfw.Begin(t)
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	peak := peakHeap(func() {
		must4060(t, e, "CREATE (n"+labels4060("L", 0, 3000)+")-[:T]->(n)")
		must4060(t, e, "MATCH (n:L0000) DETACH DELETE n")
	})
	if peak > 200<<20 {
		t.Errorf("peak heap %d MiB, want less than 200", peak>>20)
	}
	if n := one4060(t, e, "MATCH (n) RETURN count(n)"); n != "0" {
		t.Errorf("%s nodes left", n)
	}
}

// TestManyLabels_AnswersAndPlans: counting queries answer the same whether the counters know
// the relationships or not, while a node grows past the limit of 32 labels, stays there, and
// comes back; what was built in steps is deleted by one statement.
func TestManyLabels_AnswersAndPlans(t *testing.T) {
	testfw.Begin(t)
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	must4060(t, e, "CREATE (a:A:X)-[:T]->(b:B:Y), (a)-[:T]->(:B), (:A)-[:U]->(b), (a)-[:T]->(a)")
	check := func(when string) {
		t.Helper()
		for q, want := range map[string]string{
			"MATCH (:A)-[r]->() RETURN count(r)":                                            "4",
			"MATCH (:A)-[r:T]->() RETURN count(r)":                                          "3",
			"MATCH ()-[r:T]->(:B) RETURN count(r)":                                          "2",
			"MATCH (:A)-[r:T]->(:B) RETURN count(r)":                                        "2",
			"MATCH (:X)-[r:T]->(:Y) RETURN count(r)":                                        "1",
			"MATCH (:X)-[r:U]->(:Y) RETURN count(r)":                                        "0",
			"MATCH (:A)-[:T]->(b:B)<-[:U]-(:A) RETURN count(b)":                             "1",
			"MATCH (n:A) RETURN count(n)":                                                   "2",
			"CALL db.schema.visualization() YIELD relationships RETURN size(relationships)": "",
		} {
			got := one4060(t, e, q)
			if want == "" { // every pair of labels with a relationship, whatever the counters know
				want = one4060(t, e, "MATCH (a)-[r]->(b) UNWIND labels(a) AS x UNWIND labels(b) AS y RETURN count(DISTINCT [x, type(r), y])")
			}
			if got != want {
				t.Errorf("%s: %s = %s, want %s", when, q, got, want)
			}
		}
	}
	check("few labels")
	for to := 50; to <= 200; to += 50 {
		must4060(t, e, "MATCH (a:X) SET a"+labels4060("L", to-50, to))
		if to == 50 {
			check("one wide node")
		}
		must4060(t, e, "MATCH (b:Y) SET b"+labels4060("M", to-50, to))
	}
	check("two wide nodes")
	must4060(t, e, "MATCH (a:X) REMOVE a"+labels4060("L", 0, 200))
	check("one narrow again")
	must4060(t, e, "MATCH (b:Y) REMOVE b"+labels4060("M", 0, 200))
	check("both narrow again")
	must4060(t, e, "MATCH (n) SET n"+labels4060("Z", 0, 600))
	must4060(t, e, "MATCH (n) DETACH DELETE n")
	if n := one4060(t, e, "MATCH (n) RETURN count(n)"); n != "0" {
		t.Errorf("%s nodes left", n)
	}
}

// TestManyTypes_RefusedDeleteSaysWhatToDo: a delete that needs more memory for its counters
// than the statement has is refused, changes nothing, and its error names a way that works.
func TestManyTypes_RefusedDeleteSaysWhatToDo(t *testing.T) {
	testfw.Begin(t).Parallel()
	g := lpgtest.StringFloat64(t)
	types := 8000 // two counters each, one of the type and one of the dense degree
	limit := int64(1 << 20)
	if testfw.Layer() >= testfw.Soak {
		types = 70_000
	}
	build := cypher.NewEngine(g)
	fill := func() {
		must4060(t, build, "CREATE (:H)")
		for from := 0; from < types; from += 1000 {
			var b strings.Builder
			b.WriteString("MATCH (h:H) CREATE (h)-[:T]->(h)")
			for i := from; i < from+1000; i++ {
				fmt.Fprintf(&b, ", (h)-[:T%05d]->(h)", i)
			}
			must4060(t, build, b.String())
		}
	}
	fill()
	all := one4060(t, build, "MATCH ()-[r]->() RETURN count(r)")
	e := cypher.NewEngineWithOptions(g, cypher.EngineOptions{MaxStatementMemory: limit})
	err := finishShape(e.RunAny(t.Context(), "MATCH (h:H) DETACH DELETE h", nil))
	if !errors.Is(err, cypher.ErrStatementMemoryExceeded) || !strings.Contains(err.Error(), "MATCH ()-[r]->() WITH r LIMIT 10000 DELETE r") {
		t.Fatalf("delete in one statement: %v, want ErrStatementMemoryExceeded and advice", err)
	}
	if n := one4060(t, e, "MATCH ()-[r]->() RETURN count(r)"); n != all {
		t.Fatalf("%s relationships after the refusal, want %s", n, all)
	}
	for i := 0; one4060(t, e, "MATCH ()-[r]->() RETURN count(r)") != "0"; i++ {
		if i > types/500+10 {
			t.Fatal("the deletes in parts do not end")
		}
		must4060(t, e, "MATCH ()-[r]->() WITH r LIMIT 500 DELETE r")
	}
	must4060(t, e, "MATCH (h:H) DETACH DELETE h")
	if testfw.Layer() < testfw.Soak {
		return
	}
	// With the default settings one statement deletes all types.
	fill()
	peak := peakHeap(func() { must4060(t, build, "MATCH (h:H) DETACH DELETE h") })
	t.Logf("delete of %d types: peak heap %d MiB", types, peak>>20)
	if peak > 200<<20 {
		t.Errorf("peak heap %d MiB, want less than 200", peak>>20)
	}
}
