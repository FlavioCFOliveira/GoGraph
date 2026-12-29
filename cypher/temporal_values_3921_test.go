package cypher_test

// temporal_values_3921_test.go — a temporal function refuses a value that does not
// exist and a string that is none, and gives what Neo4j gives for the others
// (rmp #3921); a duration is divided and multiplied exactly (rmp #3924).
//
// Layer: short.

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// checkTemporalTable compares every expression of a table under testdata with its result.
func checkTemporalTable(t *testing.T, name string, atLeast int) {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name)) //nolint:gosec // G304: a table of this package
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }() // read only
	eng := deletedRelEngine(t, "")
	rows := 0
	for sc := bufio.NewScanner(f); sc.Scan(); {
		line := sc.Text()
		if strings.HasPrefix(line, "#") {
			continue
		}
		cols := strings.Split(line, "\t")
		if len(cols) < 2 {
			t.Fatalf("%s: malformed line %q", name, line)
		}
		rows++
		got := ""
		msg, vals := evalErrorOf(t, eng, "RETURN toString("+cols[0]+") AS v")
		switch {
		case msg != "":
			got = "ERR"
		case len(vals) == 1:
			got = strings.Trim(vals[0], `"`)
		}
		if got != cols[1] {
			t.Errorf("%s = %s (error %q), want %s", cols[0], got, msg, cols[1])
		}
	}
	if rows < atLeast {
		t.Fatalf("%s: %d rows, want at least %d", name, rows, atLeast)
	}
}

func TestTemporalValues_3921(t *testing.T) {
	testfw.Begin(t).Parallel()
	checkTemporalTable(t, "temporal_values.tsv", 1500)
}

func TestDurationScaling_3924(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	checkTemporalTable(t, "temporal_scaling.tsv", 300)
	r := env.Rand()
	for range testfw.AtLeast(r, 500) {
		k := r.Int64N(1_000_000) + 1
		if r.IntN(2) == 0 {
			k = -k
		}
		d := expr.NewDuration(r.Int64N(1e6)-5e5, r.Int64N(1e8)-5e7, r.Int64N(1e12)-5e11, int32(r.Int32N(1e9)))
		if got := expr.DivDurationFloat(expr.MulDuration(d, k), float64(k)); got != d {
			t.Fatalf("(%v * %d) / %d = %v", d, k, k, got)
		}
		if got, want := expr.MulDurationFloat(d, float64(k)), expr.MulDuration(d, k); got != want {
			t.Fatalf("%v * %d.0 = %v, want %v", d, k, got, want)
		}
	}
}

// TestTemporalErrorNamesTheField_3921 pins the messages: the function, the field, its
// range and the value.
func TestTemporalErrorNamesTheField_3921(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, "")
	const prefix = "ArgumentError: InvalidArgumentValue: "
	for _, c := range [][2]string{
		{"date('garbage')", `date(): text cannot be parsed to a Date: "garbage"`},
		{"date('2021-02-29')", `date(): invalid date "2021-02-29": day must be from 1 to 28 in month 2 of year 2021, got 29`},
		{"localtime('99:99')", `localtime(): invalid time "99:99": hour must be from 0 to 23, got 99`},
		{"date({year: 2020, month: 13})", "date(): month must be from 1 to 12, got 13"},
		{"datetime({year: 2020, timezone: 'EST'})", `datetime(): unknown time zone "EST"`},
		{"datetime({year: 2020, timezone: null})", "datetime(): timezone must be a String, got Null"},
		{"date.truncate('day', date('2020-01-01'), {month: 0})", "date.truncate(): month must be from 1 to 12, got 0"},
		{"localtime({hour: '1'})", "localtime(): hour must be an Integer, got String"},
		{"duration('P')", `duration(): text cannot be parsed to a Duration: "P"`},
	} {
		if msg, rows := evalErrorOf(t, eng, "RETURN "+c[0]+" AS v"); msg != prefix+c[1] {
			t.Errorf("%s\n\tgot  error %q, rows %v\n\twant error %q", c[0], msg, rows, prefix+c[1])
		}
	}
}

// TestTemporalValuesWritten_3921 writes temporal expressions by every clause that stores
// a property. A property map has a literal path of its own; it must store what RETURN
// gives, and a statement that fails must store nothing.
func TestTemporalValuesWritten_3921(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, "")
	writes := []string{ // $ is the expression
		"CREATE (n:T {v: $})",
		"CREATE (n:T) SET n.v = $",
		"CREATE (n:T) SET n = {v: $}",
		"CREATE (n:T) SET n += {v: $}",
		"MERGE (n:T {v: $})",
		"MERGE (n:T {k: 1}) ON CREATE SET n.v = $",
		"CREATE (:T {v: 1}) MERGE (n:T {v: 1}) ON MATCH SET n.v = $",
		"UNWIND [1] AS x CREATE (n:T {v: $})",
		"CREATE (:T)-[:R {v: $}]->(:U)",
		"MERGE (:T)-[:R {v: $}]->(:U)",
		"CREATE (n:T {v: [$][0]})",
	}
	for _, bad := range []string{
		"date('garbage')", "date('2021-02-29')", "localtime('24:00')", "time('12:30+19:00')",
		"localdatetime('2020-01-01T12:60')", "datetime('2020-01-01T12:30[Nowhere/Land]')", "duration('P1M1Y')",
		"date({year: 2020, month: 13})", "datetime({year: 2020, hour: 24})", "time({hour: 1, timezone: null})",
	} {
		for _, w := range writes {
			stmt := strings.ReplaceAll(w, "$", bad)
			if msg, rows := evalErrorOf(t, eng, stmt); !strings.HasPrefix(msg, "ArgumentError: ") {
				t.Errorf("%s: error %q, rows %v", stmt, msg, rows)
			}
			if _, rows := evalErrorOf(t, eng, "MATCH (n) RETURN count(n) AS c"); fmt.Sprint(rows) != "[0]" {
				t.Fatalf("%s failed and left %v nodes", stmt, rows)
			}
		}
	}
	for _, good := range []string{
		"date('2020-1-5')", "date({year: 2020, week: 5})", "date({year: 2020, quarter: 2})", "date({year: 2020, ordinalDay: 60})",
		"localtime({hour: 1, minute: 2, second: 3, millisecond: 4})", "datetime('2020-03-08T02:30[America/New_York]')",
		"datetime({year: 2020, month: 11, day: 1, hour: 1, timezone: 'America/New_York'})", "duration('-P1D')",
		"duration({weeks: 1, quarters: 1})", "time('12:30:15,5+01:00')", "localdatetime('2020-Q1-05T0')",
	} {
		_, want := evalErrorOf(t, eng, "RETURN "+good+" AS v")
		for _, w := range writes {
			stmt := strings.ReplaceAll(w, "$", good)
			msg, _ := evalErrorOf(t, eng, stmt)
			_, got := evalErrorOf(t, eng, "MATCH (n:T) OPTIONAL MATCH (n)-[r]->() RETURN coalesce(r.v, n.v) AS v")
			if msg != "" || fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("%s: stored %v, error %q, want %v", stmt, got, msg, want)
			}
			if msg, _ := evalErrorOf(t, eng, "MATCH (n) DETACH DELETE n"); msg != "" {
				t.Fatal(msg)
			}
		}
	}
}

// TestTemporalConversionOfRows_3921: a value from a row, a parameter list and a null.
func TestTemporalConversionOfRows_3921(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, "")
	for _, c := range [][3]string{ // statement, rows, error
		{"UNWIND ['2020-01-01', null, '2020-1-2'] AS s RETURN date(s) AS d", "[2020-01-01 null 2020-01-02]", ""},
		{"UNWIND ['2020-01-01', '2020-02-30'] AS s RETURN date(s) AS d", "[]", "day must be from 1 to 29"},
		{"UNWIND [] AS s RETURN date('garbage') AS d", "[]", ""},
		{"RETURN CASE WHEN false THEN date('garbage') ELSE 1 END AS d", "[1]", ""},
		{"UNWIND [{year: 2020}, {year: 2020, month: 13}] AS m RETURN date(m) AS d", "[]", "month must be from 1 to 12"},
	} {
		msg, rows := evalErrorOf(t, eng, c[0])
		if fmt.Sprint(rows) != c[1] || (c[2] == "") != (msg == "") || !strings.Contains(msg, c[2]) {
			t.Errorf("%s: rows %v, error %q, want %s, %q", c[0], rows, msg, c[1], c[2])
		}
	}
}
