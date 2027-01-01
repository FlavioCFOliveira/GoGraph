package cypher

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// These tests pin plan-cache literal extraction (rmp #2399,
// docs/design-plan-cache-literal-extraction.md). They live in package cypher
// because the properties asserted include the size of the unexported plan
// cache. Every sharing assertion is paired with a rows assertion: a cache-size
// check alone passes on an engine that shares a plan and answers every query
// with the first literal's rows.

// litOutcome is everything a caller can observe of one statement: its columns,
// its rows in order, and its error.
type litOutcome struct {
	cols []string
	rows []string
	err  error
}

func (o litOutcome) String() string {
	return fmt.Sprintf("cols=%q rows=%q err=%v", o.cols, o.rows, o.err)
}

// litRun executes q to completion and records its outcome. Writes are routed by
// RunAny exactly as a caller's would be.
func litRun(ctx context.Context, e *Engine, q string, params map[string]any) litOutcome {
	res, err := e.RunAny(ctx, q, params)
	if err != nil {
		return litOutcome{err: err}
	}
	defer func() { _ = res.Close() }()
	o := litOutcome{cols: res.Columns()}
	for res.Next() {
		rec := res.Record()
		parts := make([]string, len(o.cols))
		for i, c := range o.cols {
			parts[i] = litCanon(rec[c])
		}
		o.rows = append(o.rows, strings.Join(parts, "|"))
	}
	o.err = res.Err()
	return o
}

// litCanon renders a result value with map keys sorted, so two runs that build
// the same map in a different iteration order render identically.
func litCanon(v any) string {
	switch x := v.(type) {
	case expr.MapValue:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = k + ": " + litCanon(x[k])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case expr.ListValue:
		parts := make([]string, len(x))
		for i, el := range x {
			parts[i] = litCanon(el)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return fmt.Sprintf("%v", v)
}

// litEngine returns an engine over a small :Account graph: ids 0..7, names
// 'a0'..'a7', with an outgoing :T chain 0->1->...->7.
func litEngine(t testing.TB, extraction bool) *Engine {
	t.Helper()
	e := NewEngine(lpgtest.StringFloat64(t))
	e.literalExtractionOff = !extraction
	var b strings.Builder
	b.WriteString("CREATE ")
	for i := range 8 {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "(a%d:Account {id: %d, name: 'a%d', tag: 't%d'})", i, i, i, i%3)
	}
	for i := range 7 {
		fmt.Fprintf(&b, ", (a%d)-[:T {w: %d}]->(a%d)", i, i, i+1)
	}
	if o := litRun(context.Background(), e, b.String(), nil); o.err != nil {
		t.Fatalf("seed: %v", o.err)
	}
	e.ClearPlanCache()
	return e
}

// TestLiteralExtraction_SharesOneEntry is AC3's first half: statements that
// differ only in a hoistable literal share ONE plan-cache entry, and each still
// returns its own rows.
func TestLiteralExtraction_SharesOneEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := litEngine(t, true)
	for id := range 8 {
		o := litRun(ctx, e, fmt.Sprintf("MATCH (n:Account {id: %d}) WHERE n.name <> 'zz' RETURN n.name AS name", id), nil)
		if o.err != nil || len(o.rows) != 1 || o.rows[0] != fmt.Sprintf("%q", fmt.Sprintf("a%d", id)) {
			t.Fatalf("id %d: %v", id, o)
		}
	}
	if n := e.cache.Len(); n != 1 {
		t.Fatalf("8 statements differing only in literals made %d plan-cache entries, want 1", n)
	}
	for _, q := range []string{
		"MATCH (n:Account) WHERE n.id IN [1, 3] RETURN n.id AS id ORDER BY id",
		"MATCH (n:Account) WHERE n.id IN [2, 5] RETURN n.id AS id ORDER BY id",
	} {
		_ = litRun(ctx, e, q, nil)
	}
	if n := e.cache.Len(); n != 2 {
		t.Fatalf("two IN lists of the same length made %d entries in total, want 2", n)
	}
}

// TestLiteralExtraction_SemanticDifferenceGetsItsOwnEntry is AC3's second half:
// a statement that differs in kind, property, structure, or a position the gate
// refuses never shares an entry with the first one.
func TestLiteralExtraction_SemanticDifferenceGetsItsOwnEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := litEngine(t, true)
	steps := []struct {
		q        string
		rows     []string
		newEntry int // entries this statement adds
	}{
		{"MATCH (n:Account {id: 1}) RETURN n.id AS id", []string{"1"}, 1},
		{"MATCH (n:Account {id: 2}) RETURN n.id AS id", []string{"2"}, 0},
		// a string where an integer was: another kind, another key, zero rows and
		// no type error (a literal compares false; it is not a user parameter)
		{"MATCH (n:Account {id: '1'}) RETURN n.id AS id", nil, 1},
		// another property
		{"MATCH (n:Account {tag: 1}) RETURN n.id AS id", nil, 1},
		// variable-length bounds are never hoisted: one raw entry per bound
		{"MATCH (a:Account {id: 0})-[*1..2]->(b) RETURN b.id AS id ORDER BY id", []string{"1", "2"}, 1},
		{"MATCH (a:Account {id: 0})-[*1..3]->(b) RETURN b.id AS id ORDER BY id", []string{"1", "2", "3"}, 1},
		// SKIP/LIMIT are never hoisted
		{"MATCH (n:Account) RETURN n.id AS id ORDER BY id LIMIT 2", []string{"0", "1"}, 1},
		{"MATCH (n:Account) RETURN n.id AS id ORDER BY id LIMIT 3", []string{"0", "1", "2"}, 1},
	}
	for _, s := range steps {
		before := e.cache.Len()
		o := litRun(ctx, e, s.q, nil)
		if o.err != nil || fmt.Sprint(o.rows) != fmt.Sprint(s.rows) {
			t.Fatalf("%s: %v, want rows %q", s.q, o, s.rows)
		}
		if got := e.cache.Len() - before; got != s.newEntry {
			t.Fatalf("%s added %d entries, want %d", s.q, got, s.newEntry)
		}
	}
}

// TestLiteralExtraction_KeyNeverServesAnotherQuery interleaves randomly chosen
// literals over every shared shape on one engine, so each execution reuses an
// entry compiled for some OTHER literal, and checks every answer against an
// engine that keys on raw text.
func TestLiteralExtraction_KeyNeverServesAnotherQuery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	on, off := litEngine(t, true), litEngine(t, false)
	shapes := []func(r *rand.Rand) string{
		func(r *rand.Rand) string {
			return fmt.Sprintf("MATCH (n:Account {id: %d}) RETURN n.name AS v", r.IntN(10))
		},
		func(r *rand.Rand) string {
			return fmt.Sprintf("MATCH (n:Account) WHERE n.id >= %d AND n.name < 'a%d' RETURN n.id AS v ORDER BY v", r.IntN(9), r.IntN(9))
		},
		func(r *rand.Rand) string {
			return fmt.Sprintf("MATCH (n:Account) WHERE n.id IN [%d, %d] RETURN n.id AS v ORDER BY v", r.IntN(9), r.IntN(9))
		},
		func(r *rand.Rand) string {
			return fmt.Sprintf("MATCH (a:Account {id: %d})-[r:T {w: %d}]->(b) RETURN b.id AS v", r.IntN(9), r.IntN(9))
		},
	}
	r := rand.New(rand.NewPCG(2399, 1)) //nolint:gosec // G404: a reproducible fixture, not a secret
	for i := range 400 {
		q := shapes[i%len(shapes)](r)
		if got, want := litRun(ctx, on, q, nil), litRun(ctx, off, q, nil); got.String() != want.String() {
			t.Fatalf("%s\n  extraction on:  %v\n  extraction off: %v", q, got, want)
		}
	}
	if n := on.cache.Len(); n != len(shapes) {
		t.Fatalf("%d shapes made %d entries with extraction on, want %d", len(shapes), n, len(shapes))
	}
}

// TestLiteralExtraction_Defect1_CompileErrorsKept is the D2 regression for
// defect 1 of the design (§0): a literal in a position whose openCypher
// semantics raise an error (Boolean1-4, List5 [42], Map1 [6], Graph9 [5]-[7])
// raised it only when it was NOT hoisted; in WHERE the #2412 hoisting erased it.
// On base 77051b9e every one of these returned no error on this graph. Each must
// now fail exactly as the raw text does.
func TestLiteralExtraction_Defect1_CompileErrorsKept(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	on, off := litEngine(t, true), litEngine(t, false)
	for _, q := range []string{
		"MATCH (n) WHERE NOT 'a' RETURN n",
		"MATCH (n) WHERE 'a' AND true RETURN n",
		"MATCH (n) WHERE 1 IN 'a' RETURN n",
		"MATCH (n) WHERE 'a'.foo = 1 RETURN n",
		"MATCH (n) WHERE properties('a') = {} RETURN n",
		"MATCH (n) WHERE NOT 7 RETURN n",
	} {
		want := litRun(ctx, off, q, nil)
		if want.err == nil {
			t.Fatalf("%s: the raw text raised no error; the case proves nothing", q)
		}
		for range 2 { // the second run takes the path through the marker
			if got := litRun(ctx, on, q, nil); got.String() != want.String() {
				t.Fatalf("%s:\n  extraction on:  %v\n  extraction off: %v", q, got, want)
			}
		}
	}
}

// TestLiteralExtraction_Defect2_ColumnNamedByItsOwnText is the D2 regression for
// defect 2: an unaliased projection is named by the text the user wrote (TCK
// Return4 [4]-[6]), never by the rewritten text, and two statements naming
// different columns never share an entry. On base 77051b9e the column read
// "any(x IN ['a', 'b'] WHERE x = $`  auto_0`)" for both.
func TestLiteralExtraction_Defect2_ColumnNamedByItsOwnText(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := litEngine(t, true)
	for _, q := range []string{
		"RETURN any(x IN ['a', 'b'] WHERE x = 'a')",
		"RETURN any(x IN ['a', 'b'] WHERE x = 'b')",
		"RETURN any(x IN [1, 2] WHERE x = 3)",
	} {
		o := litRun(ctx, e, q, nil)
		want := strings.TrimPrefix(q, "RETURN ")
		if o.err != nil || len(o.cols) != 1 || o.cols[0] != want {
			t.Fatalf("%s: %v, want column %q", q, o, want)
		}
	}
}

// TestLiteralExtraction_Defect3_UserParameterWithReservedName is the D2
// regression for defect 3: a backtick-quoted user parameter may carry the
// reserved prefix (openCypher 677cbafa: <parameter name> ::= <separated
// identifier>). On base 77051b9e the hoisted 'zz' literal was ALSO named
// `  auto_0` and overwrote the caller's value, so this returned no row.
func TestLiteralExtraction_Defect3_UserParameterWithReservedName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := litEngine(t, true)
	q := "MATCH (n:Account) WHERE n.name = $`" + parser.AutoParamPrefix + "0` AND n.tag <> 'zz' RETURN n.id AS id"
	o := litRun(ctx, e, q, map[string]any{parser.AutoParamPrefix + "0": "a3"})
	if o.err != nil || fmt.Sprint(o.rows) != "[3]" {
		t.Fatalf("%v, want the row of a3", o)
	}
}

// TestLiteralExtraction_RefusedShapeIsDecidedOnce covers the literalSensitive
// marker: a shape the gate refuses stores one marker under its rewritten text,
// and every statement of that shape is then keyed on its raw text.
func TestLiteralExtraction_RefusedShapeIsDecidedOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := litEngine(t, true)
	// `n.l[1]` is a subscript (S13): refused by the gate.
	for i, want := range []int{2, 3, 4} { // marker + one raw entry per distinct text
		q := fmt.Sprintf("MATCH (n:Account) WHERE n.id = %d AND [n.id][0] = n.id RETURN n.id AS id", i)
		o := litRun(ctx, e, q, nil)
		if o.err != nil || fmt.Sprint(o.rows) != fmt.Sprintf("[%d]", i) {
			t.Fatalf("%s: %v", q, o)
		}
		if n := e.cache.Len(); n != want {
			t.Fatalf("after %d statements: %d entries, want %d", i+1, n, want)
		}
	}
	stripped, _, ok := parser.StripLiterals("MATCH (n:Account) WHERE n.id = 0 AND [n.id][0] = n.id RETURN n.id AS id")
	if !ok {
		t.Fatal("not rewritten")
	}
	if v, hit := e.cache.lookup(stripped); !hit || !v.literalSensitive {
		t.Fatalf("no literalSensitive marker under the rewritten text (hit=%v)", hit)
	}
}

// TestLiteralExtraction_CompileErrorMarker covers the marker stored when a
// rewrite does not compile: the statement still runs on its raw text, and a
// caller whose query IS the marker's text gets the compile error back.
func TestLiteralExtraction_CompileErrorMarker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := litEngine(t, true)
	q := "MATCH (n:Account {id: 5}) RETURN n.id AS id"
	stripped, _, ok := parser.StripLiterals(q)
	if !ok {
		t.Fatal("not rewritten")
	}
	sentinel := errors.New("rewrite did not compile")
	e.cache.loadOrStore(stripped, &planCacheEntry{literalSensitive: true, compileErr: sentinel})
	if o := litRun(ctx, e, q, nil); o.err != nil || fmt.Sprint(o.rows) != "[5]" {
		t.Fatalf("raw fallback: %v", o)
	}
	if _, _, err := e.parseAndAnalyse(stripped); !errors.Is(err, sentinel) {
		t.Fatalf("a query equal to the marker's text got %v, want the stored compile error", err)
	}
}

// TestLiteralExtraction_MergeBindsTypedValues pins mergeAutoParams: integers bind
// as IntegerValue and strings as StringValue, and the caller's map is untouched.
func TestLiteralExtraction_MergeBindsTypedValues(t *testing.T) {
	t.Parallel()
	user := map[string]expr.Value{"u": expr.IntegerValue(1)}
	_, auto, ok := parser.StripLiterals("MATCH (n {a: 'x', b: 42}) RETURN n")
	if !ok {
		t.Fatal("not rewritten")
	}
	got := mergeAutoParams(user, hoistedLiterals{params: auto})
	if len(user) != 1 || len(got) != 3 {
		t.Fatalf("user %v, merged %v", user, got)
	}
	keys := make([]string, 0, len(got))
	for k := range got {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if got[auto[0].Name] != expr.StringValue("x") || got[auto[1].Name] != expr.IntegerValue(42) {
		t.Fatalf("merged %v (keys %q)", got, keys)
	}
}

// TestPlanCacheLiteralMissArmSharesOneEntry pins what AC4 measures: the 2048
// texts of BenchmarkPlanCacheMiss_InlinedLiteral share ONE entry with extraction
// on, and are separate keys without it.
func TestPlanCacheLiteralMissArmSharesOneEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, extraction := range []bool{true, false} {
		e := litEngine(t, extraction)
		for i := range 2048 {
			q := fmt.Sprintf("MATCH (n:Account {id: %d}) WHERE n.id <> %d RETURN n.id", i%8, 64+i)
			if o := litRun(ctx, e, q, nil); o.err != nil || fmt.Sprint(o.rows) != fmt.Sprintf("[%d]", i%8) {
				t.Fatalf("%s: %v", q, o)
			}
		}
		n := e.cache.Len()
		if extraction && n != 1 {
			t.Fatalf("with extraction the miss arm made %d entries, want 1", n)
		}
		// Raw-keyed, the 2048 texts are 2048 keys. S3-FIFO admits each into its
		// small queue and evicts it unseen, so the count is not the capacity; it
		// only has to show the texts were NOT shared.
		if !extraction && n <= 1 {
			t.Fatalf("without extraction the miss arm made %d entries: the texts were shared", n)
		}
	}
}
