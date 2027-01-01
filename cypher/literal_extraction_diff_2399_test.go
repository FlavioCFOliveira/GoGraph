package cypher

import (
	"context"
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/tck"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// AC2 of rmp #2399: plan-cache literal extraction is RESULT-IDENTICAL. Each test
// runs the same statements on two engines over identical graphs, one with
// extraction and one keyed on raw text, and requires the same columns, the same
// rows and the same error class from both.

// diffSeed is the graph both engines start from. It carries the labels,
// relationship types and property names the TCK corpus uses most, with integer
// and string values, so many corpus statements match rows rather than nothing.
const diffSeed = `CREATE (a:A {name: 'a', num: 1, id: 1, value: 1, prop: 'a'}),
 (b:B {name: 'b', num: 2, id: 2, value: 2, prop: 'b'}),
 (c:C {name: 'c', num: 3, id: 3, value: 3}),
 (d:A:B {name: 'd', num: 42, id: 4, x: 1, y: 'y'}),
 (p:Person {name: 'Alice', age: 30, id: 5}),
 (q:Person {name: 'Bob', age: 40, id: 6}),
 (a)-[:T {num: 1, name: 'r1'}]->(b),
 (b)-[:T {num: 2}]->(c),
 (a)-[:REL {num: 3}]->(c),
 (c)-[:KNOWS]->(d),
 (p)-[:KNOWS {since: 2001}]->(q),
 (d)-[:LIKES]->(a)`

// diffNonDeterministic matches statements whose answer legitimately differs
// between two runs: random values, wall-clock reads, and keys(), whose list
// order follows Go map iteration and is unspecified by openCypher.
var diffNonDeterministic = regexp.MustCompile(`(?i)\bkeys\(|rand\(|randomuuid|timestamp\(|\b(date|time|datetime|localtime|localdatetime)(\.\w+)?\(\s*\)|\.(statement|transaction|realtime)\(`)

// diffErrClass reduces an error to its openCypher class and the TCK error
// name: the part a client or the TCK observes as the error's identity. The
// message itself may legitimately render a placeholder (design decision D7).
var diffErrClassRE = regexp.MustCompile(`[A-Za-z]+Error\.[A-Za-z]+|[A-Za-z]+Error|INVALID_\w+|[A-Z][a-z]+[A-Z]\w*`)

func diffErrClass(err error) string {
	if err == nil {
		return ""
	}
	if m := diffErrClassRE.FindString(err.Error()); m != "" {
		return m
	}
	return "error"
}

// diffObserve is litRun with a per-statement deadline, reduced to what must be
// identical: columns, rows (entity ids renumbered by [diffNormaliseIDs], sorted
// when the statement imposes no order), and the error class.
func diffObserve(e *Engine, q string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	o := litRun(ctx, e, q, nil)
	if ctx.Err() != nil {
		return "", false // inconclusive: the host, not the engine, decided it
	}
	rows := make([]string, len(o.rows))
	for i, r := range o.rows {
		rows[i] = diffNormaliseIDs(r)
	}
	if !strings.Contains(strings.ToUpper(q), "ORDER BY") {
		slices.Sort(rows)
	}
	return fmt.Sprintf("cols=%q rows=%q err=%s", o.cols, rows, diffErrClass(o.err)), true
}

// diffEntityID matches a rendered node or relationship id.
var diffEntityID = regexp.MustCompile(`\b(node|rel)#(\d+)`)

// diffNormaliseIDs renumbers the node and relationship ids of one rendered row
// by order of first appearance within the row, per kind. Paged ids are opaque
// (allocated per page block), so two engines that run identical statements may
// assign different ids to the same entity; the renumbering removes that while
// keeping which positions in the row name the same entity.
func diffNormaliseIDs(row string) string {
	seen := map[string]int{}
	next := map[string]int{}
	return diffEntityID.ReplaceAllStringFunc(row, func(m string) string {
		sub := diffEntityID.FindStringSubmatch(m)
		n, ok := seen[m]
		if !ok {
			n = next[sub[1]]
			next[sub[1]] = n + 1
			seen[m] = n
		}
		return fmt.Sprintf("%s#%d", sub[1], n)
	})
}

// diffWrites matches a statement that may change the graph. openCypher has no
// write without one of these clauses (procedures are reached only through
// CALL), so a statement it does not match leaves the graph as it found it.
// Matching a keyword inside a string literal only costs a fresh engine pair.
var diffWrites = regexp.MustCompile(`(?i)\b(CREATE|MERGE|SET|DELETE|REMOVE|DROP|CALL|FOREACH|LOAD)\b`)

func diffEngine(t testing.TB, extraction bool) *Engine {
	t.Helper()
	e := NewEngine(lpgtest.StringFloat64(t))
	e.literalExtractionOff = !extraction
	if o := litRun(context.Background(), e, diffSeed, nil); o.err != nil {
		t.Fatalf("seed: %v", o.err)
	}
	return e
}

// TestLiteralExtraction_DifferentialTCKCorpus runs every TCK corpus query
// (Scenario Outlines expanded) on a pair of engines over the seed graph, with
// both plan caches empty, and compares them. It also reports how many
// statements were actually rewritten and shared, so a regression that silently
// turns extraction off is visible.
//
// A statement that may write (diffWrites) gets a freshly seeded pair. A
// read-only one runs on one shared pair whose caches are cleared first: its
// graph is still the seed and its plan is still compiled from nothing, as on a
// fresh pair. Building and seeding a pair per statement was 74% of this test's
// CPU under -race, and 3,423 of the 3,790 statements are read-only (rmp #3230).
func TestLiteralExtraction_DifferentialTCKCorpus(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	scenarios, err := tck.LoadScenarios()
	if err != nil {
		t.Fatal(err)
	}
	// Every scenario runs in the soak layer, a random fourth in the short one.
	every := 4
	if testfw.Layer() >= testfw.Soak {
		every = 1
	}
	first := env.Rand().IntN(every)
	var compared, rewritten, inconclusive int
	sharedOn, sharedOff := diffEngine(t, true), diffEngine(t, false)
	for i := first; i < len(scenarios); i += every {
		sc := scenarios[i]
		q := sc.Query
		if sc.SkipReason == tck.SkipPlaceholder || diffNonDeterministic.MatchString(q) {
			continue
		}
		on, off := sharedOn, sharedOff
		part := NewScope(t)
		if diffWrites.MatchString(q) {
			on, off = diffEngine(part, true), diffEngine(part, false)
		} else {
			on.cache.clear()
			off.cache.clear()
		}
		got, okOn := diffObserve(on, q)
		want, okOff := diffObserve(off, q)
		part.End()
		if !okOn || !okOff {
			inconclusive++
			continue
		}
		compared++
		if _, _, ok := parser.StripLiterals(q); ok {
			rewritten++
		}
		if got != want {
			t.Errorf("%s / %s\n  %s\n  extraction on:  %s\n  extraction off: %s", sc.File, sc.Name, q, got, want)
		}
	}
	t.Logf("TCK corpus: %d statements compared, %d rewritten by the scanner, %d inconclusive (deadline)",
		compared, rewritten, inconclusive)
	if compared < 3000/every || rewritten < 200/every {
		t.Fatalf("corpus too small to prove anything: %d compared, %d rewritten", compared, rewritten)
	}
}

// diffTemplates are statement shapes with literal holes: %[1]s and %[2]s are
// random integers, %[3]s and %[4]s random string literals (quoted). They cover
// every admitted position of a reading statement (A1-A3), the suppressed positions the scanner or the
// gate must refuse (S3, S5, S6, S8-S10, S13, S14), and the defect-1 statements.
var diffTemplates = []string{
	// A1
	"MATCH (n:A {num: %[1]s}) RETURN n.name AS v",
	"MATCH (n {name: %[3]s, num: %[2]s}) RETURN n.id AS v",
	"MATCH (a)-[r:T {num: %[1]s}]->(b) RETURN b.name AS v",
	"OPTIONAL MATCH (n:Person {age: %[1]s}) RETURN n.name AS v",
	// A2
	"MATCH (n) WHERE n.num = %[1]s OR n.name = %[3]s RETURN n.id AS v",
	"MATCH (n) WHERE n.num > %[1]s AND n.num <= %[2]s RETURN n.id AS v ORDER BY v",
	"MATCH (n) WHERE %[1]s <> n.id AND n.name CONTAINS %[3]s RETURN n.id AS v",
	"MATCH (n:Person) WHERE n.name < %[3]s RETURN count(*) AS v",
	"MATCH (n) WHERE %[1]s < n.num < %[2]s RETURN n.id AS v",
	"MATCH (n) WHERE n.num < %[1]s < n.id RETURN n.id AS v",
	"MATCH (n) WHERE COUNT { (n)-->() } = %[1]s RETURN n.id AS v",
	"MATCH (n) WHERE n.name STARTS WITH %[3]s RETURN n.id AS v",
	// A3
	"MATCH (n) WHERE n.id IN [%[1]s, %[2]s, %[3]s] RETURN n.id AS v",
	// S3 / S4 / S5 / S6
	"MATCH (n) WHERE n.num = %[1]s RETURN n.num = %[2]s, %[3]s",
	"MATCH (n) WHERE n.num >= %[1]s RETURN any(x IN [%[1]s, %[2]s] WHERE x = %[2]s)",
	"MATCH (n) RETURN n.id AS v ORDER BY v SKIP %[1]s LIMIT %[2]s",
	"MATCH (a {num: %[1]s})-[*1..%[2]s]->(b) RETURN b.id AS v",
	"MATCH (n) WITH n, %[1]s AS k WHERE n.num > k RETURN n.id AS v",
	"UNWIND [%[1]s, %[2]s] AS x MATCH (n {num: x}) RETURN n.id AS v",
	// S8 / S9 / S10 / S13 / S14
	"MATCH (n) WHERE NOT %[1]s RETURN n",
	"MATCH (n) WHERE %[3]s AND true RETURN n",
	"MATCH (n) WHERE %[1]s IN %[3]s RETURN n",
	"MATCH (n) WHERE %[3]s.foo = %[1]s RETURN n",
	"MATCH (n) WHERE properties(%[3]s) = {} RETURN n",
	"MATCH (n) WHERE none(x IN [%[3]s] WHERE x %% 2 = 0) RETURN n",
	"MATCH (n) WHERE [n.num, n.id][%[1]s] = %[2]s RETURN n.id AS v",
	"MATCH (n) WHERE n.num = -%[1]s OR n.num %% %[2]s = 0 RETURN n.id AS v",
	"MATCH (n) WHERE n.num > -%[1]s AND n.num < %[2]s.5 RETURN n.id AS v",
	"MATCH (n {num: %[2]s.0}) WHERE n.id IN [-%[1]s, %[1]s.0, %[2]s] RETURN n.id AS v",
	"MATCH (n) WHERE -%[1]s <= n.num AND n.id - %[2]s <> -%[1]s RETURN n.id AS v",
	"MATCH (n) WHERE n.num + %[1]s = %[2]s RETURN n.id AS v",
	"MATCH (n) WHERE size(%[3]s) = %[1]s RETURN n.id AS v",
}

// diffRandInt returns a small integer most of the time, so statements match
// rows, and occasionally an extreme one.
func diffRandInt(r *rand.Rand) string {
	switch r.IntN(10) {
	case 0:
		return "0"
	case 1:
		return "9223372036854775807"
	case 2:
		return fmt.Sprint(r.Int64())
	default:
		return fmt.Sprint(r.IntN(8))
	}
}

// diffRandString returns a quoted string literal, sometimes one that contains
// quotes, escapes, digits or the text of a placeholder.
func diffRandString(r *rand.Rand) string {
	pool := []string{"'a'", "'b'", "'Alice'", `"c"`, "''", `'it\'s'`, `"x\"y"`, "'42'", "'$`x`'", "'A'"}
	return pool[r.IntN(len(pool))]
}

// TestLiteralExtraction_DifferentialRandomLiterals fills every template with
// random literals, many times, on ONE pair of engines: each execution on the
// extraction engine therefore reuses an entry compiled for other literals.
func TestLiteralExtraction_DifferentialRandomLiterals(t *testing.T) {
	t.Parallel()
	on, off := diffEngine(t, true), diffEngine(t, false)
	r := rand.New(rand.NewPCG(2399, 2)) //nolint:gosec // G404: a reproducible fixture, not a secret
	const rounds = 40
	for round := range rounds {
		for _, tpl := range diffTemplates {
			q := fmt.Sprintf(tpl, diffRandInt(r), diffRandInt(r), diffRandString(r), diffRandString(r))
			got, okOn := diffObserve(on, q)
			want, okOff := diffObserve(off, q)
			if !okOn || !okOff {
				t.Fatalf("round %d: %s timed out", round, q)
			}
			if got != want {
				t.Errorf("round %d: %s\n  extraction on:  %s\n  extraction off: %s", round, q, got, want)
			}
		}
	}
	// The admitted shapes must really have been shared: a fresh literal in the
	// first template finds its rewritten text already cached, as a plan.
	stripped, _, ok := parser.StripLiterals(fmt.Sprintf(diffTemplates[0], "1234567", "0", "'z'", "'z'"))
	if !ok {
		t.Fatal("the first template is not rewritten")
	}
	if v, hit := on.cache.lookup(stripped); !hit || v.literalSensitive {
		t.Fatalf("the first template's shape is not a shared entry (hit=%v)", hit)
	}
}
