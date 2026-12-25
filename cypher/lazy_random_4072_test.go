package cypher

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// A carrier puts the list `xs` of nodes or relationships into a value, and gets a list out of it.
type carrier4072 struct{ put, get string }

var carriers4072 = []carrier4072{
	{"xs", "c"},
	{"[xs]", "c[0]"},
	{"[1, [xs, null]]", "c[1][0]"},
	{"{a: xs}", "c.a"},
	{"{a: {b: [xs]}}", "c.a.b[0]"},
	{"[x IN xs | {n: x}]", "[m IN c | m.n]"},
	{"[x IN xs | [x, null]]", "[m IN c | m[0]]"},
	{"xs[1..4]", "c"},
	{"reverse(xs)", "c"},
	{"tail(xs)", "c"},
	{"xs + [null]", "c"},
	{"[head(xs), last(xs)]", "c"},
	{"[[x IN xs WHERE x.i > 2]]", "c[0]"},
}

// The same for a list of paths; the entities are their first nodes.
var pathCarriers4072 = []carrier4072{
	{"xs", "[q IN c | nodes(q)[0]]"},
	{"[null, xs]", "[q IN c[1] | nodes(q)[0]]"},
	{"{a: {b: xs}}", "[q IN c.a.b | nodes(q)[0]]"},
}

// Readers of a list @ of entities; each makes a list of strings.
var readers4072 = []string{
	"[y IN @ | coalesce(toString(y.c), '-')]",
	"[y IN @ | coalesce(toString(y['d']), '-')]",
	"[y IN @ | toString(size(keys(y)))]",
	"[y IN @ | coalesce(toString(properties(y).c), '-')]",
	"[y IN @ | coalesce(toString(y {.c, .d}.d), '-')]",
	"[y IN @ WHERE y.c > 3 | toString(y.i)]",
	"[reduce(s = 0, y IN @ | s + coalesce(y.c, 0))]",
	"[toString(any(y IN @ WHERE y.d IS NULL)), toString(@[0].c)]",
	"[y IN @ | CASE WHEN y.d IS NULL THEN 'none' ELSE toString(y.d + y.c) END]",
}

var nodeReaders4072 = append(slices.Clone(readers4072),
	"[y IN @ | toString(size(labels(y)))]",
	"[y IN @ WHERE y:X | toString(y.i)]",
	"[y IN @ | toString(COUNT { (y)-[:R]->() })]",
)

// Writes to the entities E that MATCH binds to x; # is a small number.
var writes4072 = []string{
	"SET x.c = x.c + #", "SET x.d = #", "REMOVE x.d", "SET x += {c: #, d: null}", "SET x = {i: x.i, c: #}",
}

var nodeWrites4072 = append(slices.Clone(writes4072), "SET x:X", "REMOVE x:X", "SET x:X:Y, x.c = #")

type shape4072 struct {
	match, reader, put, get, write string
	ordered, path                  bool
}

func drawShape4072(r *rand.Rand, rel bool) *shape4072 {
	c := carriers4072[r.IntN(len(carriers4072))]
	s := &shape4072{match: "MATCH (x:N)", put: c.put, get: c.get}
	readers, writes := nodeReaders4072, nodeWrites4072
	if rel {
		s.match, readers, writes = "MATCH (:N)-[x:R]->()", readers4072, writes4072
	}
	// A node that passes a sort is collected whole, one straight from its scan lazily. The scan
	// of a label gives the nodes in the order of i.
	s.ordered = rel || r.IntN(4) == 0
	if !rel && r.IntN(5) == 0 {
		s.path = true
		c = pathCarriers4072[r.IntN(len(pathCarriers4072))]
		s.put, s.get = c.put, c.get
	}
	s.reader = readers[r.IntN(len(readers))]
	s.write = fmt.Sprintf("WHERE x.i %% %d = 0 %s", 1+r.IntN(3), writes[r.IntN(len(writes))])
	return s
}

// read is the reader over what the carrier c holds.
func (s *shape4072) read() string { return strings.ReplaceAll(s.reader, "@", "("+s.get+")") }

// text4072 makes one string of a list of strings, which a property can hold.
func text4072(list string) string {
	return "reduce(s = '', e IN " + list + " | s + ',' + coalesce(e, 'null'))"
}

// carry makes c, and leaves c and also in scope.
func (s *shape4072) carry(also string) string {
	q, item := s.match, "x"
	if s.path {
		q, item = "MATCH p = (x:N)-[:R]->()", "p"
	}
	if s.ordered || s.path {
		q += " WITH " + also + item + ", x ORDER BY x.i"
		q = strings.Replace(q, "x, x ORDER", "x ORDER", 1)
	}
	return q + " WITH " + also + "collect(" + item + ") AS xs WITH " + also + s.put + " AS c "
}

func seed4072(t *testing.T, e *Engine) {
	t.Helper()
	for _, q := range []string{
		"UNWIND range(1, 6) AS i CREATE (:N {i: i, c: i, d: 10 * i})",
		"MATCH (a:N), (b:N) WHERE b.i = a.i % 6 + 1 CREATE (a)-[:R {i: a.i, c: a.i, d: 10 * a.i}]->(b)",
	} {
		rows4072(t, q)(e.RunInTx(context.Background(), q, nil))
	}
}

func rows4072(t *testing.T, q string) func(*Result, error) []string {
	return func(r *Result, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		defer func() { _ = r.Close() }()
		var out []string
		for r.Next() {
			var b strings.Builder
			for i := range r.Columns() {
				renderLazyListValue(&b, r.ValueAt(i))
				b.WriteByte('|')
			}
			out = append(out, b.String())
		}
		if r.Err() != nil {
			t.Fatalf("%s: %v", q, r.Err())
		}
		return out
	}
}

func tries4072() int {
	if testfw.Layer() != testfw.Short {
		return 5000
	}
	return 150
}

// TestCarriedEntitiesInBatches_4072: what a batch reads through a value of its outer row equals
// what it reads through the entities it matches itself, whatever the batches before it wrote.
func TestCarriedEntitiesInBatches_4072(t *testing.T) {
	env := testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	seed4072(t, e)
	for n := range tries4072() {
		s := drawShape4072(env.Rand(), n%3 == 0)
		q := s.carry("") + "UNWIND [1, 2, 3, 4] AS i CALL { WITH c, i WITH " + text4072(s.read()) + " AS seen, i " +
			s.carry("seen, i, ") + "CREATE (:G {k: i, seen: seen, want: " + text4072(s.read()) + "}) WITH i " +
			s.match + " " + strings.ReplaceAll(s.write, "#", "i") + " } IN TRANSACTIONS OF " + fmt.Sprint(1+env.Rand().IntN(2)) + " ROWS"
		rows4072(t, q)(e.RunInTx(t.Context(), q, nil))
		const bad = "MATCH (g:G) WHERE g.seen <> g.want OR (g.seen IS NULL) <> (g.want IS NULL) RETURN g.k, g.seen, g.want ORDER BY g.k"
		if got := rows4072(t, bad)(e.Run(t.Context(), bad, nil)); len(got) > 0 {
			t.Errorf("WRONG: %s\n (batch, seen, want) %v", q, got)
		}
		count := "MATCH (g:G) RETURN count(g)"
		if got := rows4072(t, count)(e.Run(t.Context(), count, nil)); !slices.Equal(got, []string{"expr.IntegerValue:4|"}) {
			t.Errorf("%s: %v batches wrote", q, got)
		}
		clear := "MATCH (g:G) DELETE g"
		rows4072(t, clear)(e.RunInTx(t.Context(), clear, nil))
	}
}

// TestCarriedEntitiesAfterWrites_4072: a value made before a write of the same statement and read
// after it shows the write, in every way to run a statement: it equals what the next statement of
// the same transaction reads.
func TestCarriedEntitiesAfterWrites_4072(t *testing.T) {
	env := testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	seed4072(t, e)
	r := env.Rand()
	for n := range tries4072() {
		s := drawShape4072(r, n%3 == 0)
		write := strings.ReplaceAll(s.write, "#", fmt.Sprint(r.IntN(9)))
		q := s.carry("")
		if where, set, _ := strings.Cut(write, " 0 "); r.IntN(2) == 0 {
			// FOREACH writes through the carried value itself, null included.
			q += "FOREACH (x IN [y IN (" + s.get + ") WHERE y IS NOT NULL AND " + strings.ReplaceAll(strings.TrimPrefix(where, "WHERE "), "x.", "y.") + " 0] | " + set + ") WITH c "
		} else {
			q += s.match + " " + write + " WITH c, count(*) AS k "
		}
		// One more carrying step: after a grouping, a sort or as it is.
		q += []string{"", "WITH collect(c) AS cs WITH cs[0] AS c ", "WITH c ORDER BY 1 LIMIT 1 ", "WITH DISTINCT c "}[r.IntN(4)]
		q += "RETURN " + s.read() + ", c"
		next := s.carry("") + "RETURN " + s.read() + ", c"
		var got, want []string
		switch r.IntN(3) {
		case 0:
			got, want = rows4072(t, q)(e.RunInTx(t.Context(), q, nil)), rows4072(t, next)(e.Run(t.Context(), next, nil))
		case 1:
			got, want = rows4072(t, q)(e.RunAny(t.Context(), q, nil)), rows4072(t, next)(e.Run(t.Context(), next, nil))
		default:
			tx, err := e.BeginTx(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }() //nolint:gocritic // ends it after a failure only
			got, want = rows4072(t, q)(tx.Exec(q, nil)), rows4072(t, next)(tx.Exec(next, nil))
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("WRONG: %s\n got %v\nwant %v", q, got, want)
		}
	}
}

// TestLazyListsAnswerAsWholeOnes_4072: a reading statement answers alike with lazy lists of nodes
// and with lists of whole nodes.
func TestLazyListsAnswerAsWholeOnes_4072(t *testing.T) {
	env := testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	lazy, whole := NewEngine(g), NewEngine(g)
	whole.disableLazyNodeListsForTest = true
	seed4072(t, lazy)
	for range tries4072() {
		s, u := drawShape4072(env.Rand(), false), drawShape4072(env.Rand(), false)
		q := s.carry("") + []string{"", "UNWIND [1, 2] AS i ", "WITH c, count(*) AS k ", "MATCH (z:N) WHERE z.i < 3 "}[env.Rand().IntN(4)] +
			"RETURN " + s.read() + ", " + strings.ReplaceAll(u.reader, "@", "("+s.get+")") + ", c"
		got, want := rows4072(t, q)(lazy.Run(t.Context(), q, nil)), rows4072(t, q)(whole.Run(t.Context(), q, nil))
		if !slices.Equal(got, want) {
			t.Errorf("WRONG: %s\n  lazy %v\n whole %v", q, got, want)
		}
	}
}

// TestDeletedNodeInLaterBatch_4072: a node that an earlier batch deleted is a deleted node in every
// value that carries it: its id answers, a read of its property or label is an error.
func TestDeletedNodeInLaterBatch_4072(t *testing.T) {
	testfw.Begin(t)
	for _, c := range [][2]string{
		{"MATCH (n:N) WITH collect(n) AS c", "c[1]"},
		{"MATCH (n:N) WITH n ORDER BY n.i WITH collect(n) AS c", "c[1]"},
		{"MATCH (n:N) WITH collect(n) AS xs WITH {a: [[xs[1], null]]} AS c", "c.a[0][0]"},
		{"MATCH p = (:N {i: 2})-[:R]->() WITH p AS c", "nodes(c)[0]"},
		{"MATCH (n:N {i: 2}) WITH n AS c", "c"},
	} {
		for read, refused := range map[string]bool{"(@).c": true, "labels(@)": true, "(@) = @": false} {
			e := NewEngine(lpgtest.StringFloat64(t))
			seed4072(t, e)
			q := c[0] + " UNWIND [1, 2] AS i CALL { WITH c, i WITH i, " + c[1] + " AS y, id(" + c[1] + ") AS id, " + strings.ReplaceAll(read, "@", c[1]) +
				" AS v CREATE (:G {i: i, id: id}) WITH i MATCH (n:N {i: 2}) DETACH DELETE n } IN TRANSACTIONS OF 1 ROWS"
			_, err := e.RunInTx(t.Context(), q, nil)
			if got := err != nil && strings.Contains(err.Error(), "EntityNotFound"); got != refused || !refused && err != nil {
				t.Errorf("%s: %v, want an error about the deleted node: %v", q, err, refused)
			}
		}
	}
}

// TestFreshRows_4072: a list that rows share is read once and stays one list, what is read counts
// against the limit and the statement's memory, and the end of the context ends it.
func TestFreshRows_4072(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	seed4072(t, e)
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	src := pagedOf(e.g.ReadAt(snap))
	var list expr.ListValue
	pagedWalkNodeIDs(src, func(id graph.NodeID) bool {
		list = append(list, expr.NewDetachedLazyNodeValue(uint64(id), pagedListNodeResolver{pagedNodeResolver{ps: src}}))
		return true
	})
	rows := make([]exec.Row, 40)
	for i := range rows {
		rows[i] = exec.Row{expr.IntegerValue(i), expr.MapValue{"l": list}}
	}
	var mem memtrack.Local
	got, err := freshRows(t.Context(), rows, src, 0, &mem)
	if err != nil {
		t.Fatal(err)
	}
	first, _ := got[0][1].(expr.MapValue)["l"].(expr.ListValue)
	last, _ := got[39][1].(expr.MapValue)["l"].(expr.ListValue)
	if len(first) != 6 || &first[0] != &last[0] {
		t.Errorf("%d nodes, one list for all rows: %v", len(first), len(last) == 6 && &first[0] == &last[0])
	}
	var size int64
	for _, v := range first {
		n, ok := v.(expr.NodeValue)
		if !ok || len(n.Properties) != 3 {
			t.Fatalf("%T %v", v, v)
		}
		size += estimateNodeSize(n)
	}
	if mem.Used() != size {
		t.Errorf("charged %d bytes for %d read once", mem.Used(), size)
	}
	if _, err := freshRows(t.Context(), rows, src, size, new(memtrack.Local)); err != nil {
		t.Errorf("at the limit: %v", err)
	}
	if _, err := freshRows(t.Context(), rows, src, size-1, new(memtrack.Local)); !errors.Is(err, ErrResultBytesExceeded) {
		t.Errorf("one byte above the limit: %v", err)
	}
	ended, end := context.WithCancel(t.Context())
	end()
	if _, err := freshRows(ended, rows, src, 0, new(memtrack.Local)); !errors.Is(err, context.Canceled) {
		t.Errorf("after the end of the context: %v", err)
	}
}
