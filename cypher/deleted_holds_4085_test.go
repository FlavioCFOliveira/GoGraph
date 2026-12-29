package cypher

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// answers4085 runs q on the graph that seed makes and returns the different answers of its rows, sorted, or the
// error as [answer4073] spells it.
func answers4085(t *testing.T, e *Engine, seed, q string) string {
	t.Helper()
	for _, q := range []string{"MATCH (n) DETACH DELETE n", seed} {
		rows4072(t, q)(e.RunInTx(t.Context(), q, nil))
	}
	r, err := e.RunInTx(t.Context(), q, nil)
	var got []string
	if err == nil {
		defer func() { _ = r.Close() }()
		for r.Next() {
			got = append(got, r.ValueAt(0).String())
		}
		err = r.Err()
	}
	if err != nil {
		if strings.Contains(err.Error(), "EntityNotFound: DeletedEntityAccess") {
			return gone4073
		}
		return "error: " + err.Error()
	}
	slices.Sort(got)
	return strings.Join(slices.Compact(got), " and ")
}

// holds4085 are the ways for a row to hold the deleted x. @ is the pattern that binds x, # the
// clause that deletes it, $ the read.
var holds4085 = map[string]string{
	"variable":                "@ # RETURN $",
	"renamed":                 "@ # WITH x AS y WITH y AS x RETURN $",
	"other variable":          "@ WITH x AS y, x # WITH y AS x RETURN $",
	"other variable deleted":  "@ WITH x AS y, x WITH y AS x, x AS y # WITH y AS x RETURN $",
	"list made before":        "@ WITH x, [x] AS l # WITH l[0] AS x RETURN $",
	"list made after":         "@ # WITH [x] AS l WITH l[0] AS x RETURN $",
	"list, not taken out":     "@ WITH x, [1, x] AS l # RETURN [x IN tail(l) | $][0]",
	"map made before":         "@ WITH x, {k: x} AS m # WITH m.k AS x RETURN $",
	"map made after":          "@ # WITH {k: [x]} AS m WITH m.k[0] AS x RETURN $",
	"collected after":         "@ # WITH collect(x) AS l UNWIND l AS x RETURN $",
	"collected before":        "@ WITH collect(x) AS l UNWIND l AS x # WITH l UNWIND l AS x RETURN $",
	"sorted after":            "@ # WITH x ORDER BY id(x) RETURN $",
	"distinct after":          "@ # WITH DISTINCT x RETURN $",
	"grouped after":           "@ # WITH x, count(*) AS c RETURN $",
	"second row":              "@ WITH x UNWIND [1, 2] AS w # RETURN $",
	"second row, list before": "@ WITH x, [x] AS l UNWIND [1, 2] AS w # WITH l[0] AS x RETURN $",
	"twice":                   "@ # # RETURN $",
	"foreach over a list":     "@ WITH x, [x] AS l FOREACH (x IN l | #) WITH l[0] AS x RETURN $",
	"foreach over itself":     "@ FOREACH (y IN [1] | #) RETURN $",
	"call":                    "@ WITH x CALL { WITH x # } RETURN $",
	"call that returns it":    "@ WITH x CALL { WITH x # RETURN x AS y } WITH y AS x RETURN $",
	"case":                    "@ # WITH CASE WHEN true THEN x END AS x RETURN $",
	"where":                   "@ # WITH x, 1 AS one WHERE x IS NOT NULL RETURN $",
}

// TestReadsOfDeletedHoldNoDifference_4085: a read of a deleted entity gives one answer, however
// the row holds the entity, and in every row.
func TestReadsOfDeletedHoldNoDifference_4085(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	// Every read meets every way to hold the entity in the soak layer. The short one takes a
	// random third, in which every read and every way still meets every delete.
	every := 3
	if testfw.Layer() >= testfw.Soak {
		every = 1
	}
	shift := env.Rand().IntN(every)
	const seed = "CREATE (:U:V {i: 1, c: 2}), (:U:V {i: 2, c: 2}), (:A)-[:R {c: 7}]->(:B), (:A)-[:R {c: 7}]->(:B)"
	props := map[string]string{
		"x IS NULL": "false", "x = x": "true", "x.c": gone4073, "x['c']": gone4073, "x {.c}": gone4073, "x {.*}": gone4073,
		"properties(x)": gone4073, "keys(x)": gone4073, "x.c IS NULL": gone4073, "x.missing": gone4073,
	}
	node := map[string]string{"x:U": "false", "x:U:V": "false", "NOT x:U": "true", "x:W": "false", "labels(x)": gone4073, "size([y IN [x] WHERE y:U])": "0"}
	rel := map[string]string{"x:R": "true", "x:W": "false", "type(x)": `"R"`, "id(startNode(x)) IS NULL": "false"}
	paths := map[string]string{
		"path":             " # WITH nodes(p)[0] AS x RETURN $",
		"path, in place":   " # RETURN [x IN nodes(p) | $][0]",
		"path in a list":   " WITH x, [p] AS l # WITH nodes(l[0])[0] AS x RETURN $",
		"path, second row": " UNWIND [1, 2] AS w # WITH nodes(p)[0] AS x RETURN $",
		"path, other name": " WITH p, x AS y, x # WITH y AS x RETURN $",
	}
	for _, c := range []struct {
		bind, path string
		dels       []string
		reads      map[string]string
	}{
		{"MATCH (x:U)", "MATCH p = (x:U)", []string{"DELETE x", "DETACH DELETE x"}, node},
		{"UNWIND [1, 2, 3] AS k MERGE (x:U:V {i: 1})", "", []string{"DELETE x", "DETACH DELETE x"}, node},
		{"CREATE (x:U:V {c: 3})", "", []string{"DELETE x", "DETACH DELETE x"}, node},
		{"MATCH (:A)-[x:R]->()", "MATCH p = (:A)-[x:R]->()", []string{"DELETE x"}, rel},
		{"MATCH (:A)-[x]->()", "", []string{"DELETE x"}, rel},
	} {
		e := NewEngine(lpgtest.StringFloat64(t))
		forms := map[string]string{}
		for hold, form := range holds4085 {
			forms[hold] = strings.ReplaceAll(form, "@", c.bind)
		}
		for hold, form := range paths {
			if len(c.dels) == 1 {
				form = strings.ReplaceAll(form, "nodes(", "relationships(")
			}
			if c.path != "" {
				forms[hold] = c.path + form
			}
		}
		for _, reads := range []map[string]string{props, c.reads} {
			for i, read := range slices.Sorted(maps.Keys(reads)) {
				want := reads[read]
				for j, hold := range slices.Sorted(maps.Keys(forms)) {
					form := forms[hold]
					for k, del := range c.dels {
						if (i+j+k+shift)%every != 0 {
							continue
						}
						q := strings.NewReplacer("#", del, "$", read).Replace(form)
						if got := answers4085(t, e, seed, q); got != want {
							t.Errorf("%s, %s: %s, want %s\n%s", read, hold, got, want, q)
						}
					}
				}
			}
		}
	}
}
