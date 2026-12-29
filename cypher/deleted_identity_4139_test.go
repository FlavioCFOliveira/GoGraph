package cypher_test

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestDeletedEntityKeepsItsIdentity_4139: whatever compares, groups or orders entities by their
// identity gives the same answer when the statement has deleted one of them, or all: each
// statement is compared with itself without the deletion.
func TestDeletedEntityKeepsItsIdentity_4139(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	r := env.Rand()
	usesKept := regexp.MustCompile(`\b[lm]\b`)
	const graph = "CREATE (x:A {i: 1}), (y:A {i: 2}), (x)-[:R]->(x), (x)-[:R]->(y), (y)-[:S]->(x)"
	// l and m hold b from before the deletion.
	const kept = " WITH a, b, [b] AS l, {k: b} AS m"
	binds := []struct {
		bind string
		dels []string
	}{
		{"", []string{"DETACH DELETE a", "DETACH DELETE b", "DETACH DELETE a, b", "DETACH DELETE b DETACH DELETE a", "FOREACH (z IN [a] | DETACH DELETE z)",
			"FOREACH (z IN l | DETACH DELETE z)", "CALL { WITH a DETACH DELETE a }", "DETACH DELETE m.k", "DETACH DELETE COLLECT { MATCH (z:A) RETURN z ORDER BY z.i }[0]"}},
		{"rel", []string{"DELETE a", "DELETE b", "DELETE a, b", "DELETE b DELETE a", "FOREACH (z IN [a] | DELETE z)", "FOREACH (z IN l | DELETE z)",
			"CALL { WITH b DELETE b }", "DELETE m.k", "DETACH DELETE COLLECT { MATCH (z:A) RETURN z ORDER BY z.i }[0]"}},
	}
	matches := map[string][]string{
		"":    {"MATCH (a), (b)", "MATCH (a)-->(b)", "MATCH p = (a)-[*0..1]->(b)", "MATCH p = (a)<-[r]-(b)", "MATCH (a) WITH a, a AS b", "MATCH (a:A) OPTIONAL MATCH (a)-[:S]->(b)"},
		"rel": {"MATCH ()-[a]->() MATCH ()-[b]->()", "MATCH ()-[a]-() MATCH p = ()-[b]->()", "MATCH ()-[a]->() WITH a, a AS b"},
	}
	reads := []string{
		"RETURN a = b", "RETURN b = a", "RETURN a <> b", "RETURN NOT a = b", "RETURN a = b OR a <> b, a = b AND b = a", "RETURN a = a, b = b",
		"RETURN l[0] = b, b = l[0], l[0] = a, m.k = b, m.k = a, l[0] = m.k", "RETURN a IN [b], b IN [a], b IN l, a IN l, a IN [1, b], NOT a IN [b]",
		"RETURN [a] = [b], [b] = l, {k: a} = {k: b}, {k: b} = m, [[a]] = [l]", "RETURN CASE a WHEN b THEN 1 ELSE 0 END, CASE WHEN a = b THEN 1 ELSE 0 END, CASE b WHEN l[0] THEN 1 END",
		"RETURN any(z IN [a] WHERE z = b), none(z IN l WHERE z = a), size([z IN [a, b] WHERE z = b])", "RETURN coalesce(a, b) = b, [a, b][1] = a, head([a]) = b",
		"RETURN id(a) = id(b), a IS NULL, b IS NULL",
		"WITH a, b WHERE a = b RETURN count(*)", "WITH a, b WHERE a <> b RETURN count(*)", "WITH a, l WHERE a IN l RETURN count(*)", "WITH a, m WHERE m.k = a RETURN count(*)",
		"UNWIND [a, b, l[0], m.k] AS z RETURN count(DISTINCT z)", "UNWIND [a, b, l[0]] AS z WITH DISTINCT z RETURN count(*)", "UNWIND [a, b, l[0]] AS z RETURN size(collect(DISTINCT z))",
		"UNWIND [a, b, l[0]] AS z WITH z, count(*) AS c RETURN c", "UNWIND [[a], [b], l] AS z WITH DISTINCT z RETURN count(*)", "UNWIND [{k: a}, m] AS z WITH z, count(*) AS c RETURN c",
		"WITH DISTINCT a, b RETURN count(*)", "WITH a, count(*) AS c RETURN c", "WITH b, count(*) AS c RETURN c", "WITH a, b, count(*) AS c RETURN c", "RETURN count(DISTINCT a), count(DISTINCT b), count(a), count(b)",
		"WITH collect(DISTINCT a) AS v, collect(DISTINCT b) AS w RETURN size(v), size(w), size([z IN v WHERE z IN w])",
		"CALL { WITH a, b RETURN a AS z UNION WITH a, b RETURN b AS z } RETURN count(*)", "CALL { WITH a, b RETURN a AS z UNION ALL WITH a, b RETURN b AS z } RETURN count(DISTINCT z)",
		"CALL { WITH a, b WITH a, b WHERE a = b RETURN count(*) AS c } RETURN c", "RETURN COUNT { UNWIND [1] AS u WITH u, a, b WHERE a = b RETURN u }", "RETURN EXISTS { UNWIND [a] AS u WITH u, b WHERE u = b RETURN u }",
		"WITH a, b ORDER BY a, b RETURN collect([id(a), id(b)])", "WITH a, b ORDER BY b DESC, a RETURN collect([id(a), id(b)])", "WITH a, b, l ORDER BY l, a RETURN collect([id(a), id(b)])",
		"WITH collect(a) AS v, collect(b) AS w UNWIND v AS x UNWIND w AS y WITH x, y WHERE x = y RETURN count(*)", "WITH a, b WITH a AS b, b AS a RETURN a = b",
		"RETURN count(CASE WHEN a = b THEN 1 END), sum(CASE a WHEN b THEN 1 ELSE 0 END)", "RETURN reduce(s = 0, z IN [a, b] | s + CASE WHEN z = b THEN 1 ELSE 0 END)",
	}
	paths := []string{
		"RETURN p = p, p <> p, [p] = [p]", "WITH p, a, b WHERE p = p RETURN count(*)", "WITH DISTINCT p RETURN count(*)", "WITH p, count(*) AS c RETURN c", "RETURN count(DISTINCT p)",
		"UNWIND [p, p] AS z RETURN count(DISTINCT z)", "WITH collect(p) AS v RETURN size([z IN v WHERE z IN v])", "RETURN a IN nodes(p), b IN nodes(p), a IN relationships(p), b IN relationships(p)",
		"RETURN nodes(p)[0] = a, nodes(p)[0] = b, last(nodes(p)) = b, l[0] IN nodes(p)", "WITH p ORDER BY p RETURN count(*)",
	}
	for _, o := range []cypher.EngineOptions{{}, {ParallelScanThreshold: 1}} {
		eng := cypher.NewEngineWithOptions(lpgtest.StringFloat64(t), o)
		mustRun3040(t, eng, graph)
		answer := func(q string) string {
			tx, err := eng.BeginTx(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			rows, err := rows4139(tx.Exec(q, nil))
			if err = errors.Join(err, tx.Rollback()); err != nil {
				return "error: " + err.Error()
			}
			return rows
		}
		for _, b := range binds {
			for _, match := range matches[b.bind] {
				all, carry := reads, kept
				if strings.Contains(match, "p =") {
					all, carry = append(append([]string{}, reads...), paths...), strings.Replace(kept, "a, b,", "a, b, p,", 1)
				}
				kept := carry
				for _, read := range all {
					carry := kept
					// Without the WITH the variables stay as the MATCH binds them, which is another way
					// to read them.
					if !usesKept.MatchString(read) {
						carry = testfw.Pick(r, []string{"", carry})
					}
					want := answer(match + carry + " " + read)
					if strings.HasPrefix(want, "error") || want == "" {
						t.Fatalf("%s %s: %q", match, read, want)
					}
					// One way to delete shows a fault of the read; the others take turns.
					for _, del := range []string{b.dels[r.IntN(2)], testfw.Pick(r, b.dels)} {
						if carry == "" && usesKept.MatchString(del) {
							continue
						}
						for _, with := range []string{" ", " WITH * "} {
							if with == " " && !strings.HasPrefix(read, "RETURN") && !strings.HasPrefix(read, "WITH") {
								continue // an updating clause needs a WITH before such a clause
							}
							q := match + carry + " " + del + with + read
							if got := answer(q); got != want {
								t.Errorf("%s\n got %s\nwant %s", q, got, want)
							}
						}
					}
				}
			}
		}
	}
}

// TestDeletedInTransactionsKeepsItsIdentity_4139: the same after `CALL { … } IN TRANSACTIONS`.
func TestDeletedInTransactionsKeepsItsIdentity_4139(t *testing.T) {
	testfw.Begin(t)
	eng := newEngine3040(t)
	for _, bind := range []string{"MATCH (a:A), (b:A)", "MATCH ()-[a]->() MATCH ()-[b]->()"} {
		del := "DETACH DELETE a"
		if strings.Contains(bind, "[a]") {
			del = "DELETE a"
		}
		for _, read := range []string{
			"RETURN sum(CASE WHEN a = b THEN 1 ELSE 0 END)", "WITH a, b WHERE a = b RETURN count(*)", "WITH a, b WHERE a <> b RETURN count(*)",
			"UNWIND [a, b] AS z RETURN count(DISTINCT z)", "WITH a, count(*) AS c RETURN c", "WITH a, b WHERE a IN [b] RETURN count(*)",
		} {
			answers := make([]string, 0, 2)
			for _, call := range []string{" ", " CALL { WITH a " + del + " } IN TRANSACTIONS OF 1 ROWS WITH a, b "} {
				mustRun3040(t, eng, "MATCH (n) DETACH DELETE n")
				mustRun3040(t, eng, "CREATE (x:A {i: 1}), (y:A {i: 2}), (x)-[:R]->(x), (x)-[:R]->(y)")
				got, err := rows4139(eng.RunInTx(t.Context(), bind+call+read, nil))
				if err != nil {
					t.Fatalf("%s%s%s: %v", bind, call, read, err)
				}
				answers = append(answers, got)
			}
			if answers[0] != answers[1] {
				t.Errorf("%s, %s: %s, want %s", bind, read, answers[1], answers[0])
			}
		}
	}
}
