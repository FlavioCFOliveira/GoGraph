package cypher_test

// aggregate_types_3919_test.go: sum() and avg() take numbers or durations, the
// standard deviations and the percentiles take numbers, and every other value but
// null is an error, on every path an aggregation can take (rmp #3919). The expected
// values and errors are those of Neo4j 5.26.35.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// aggregateTypeCases3919 lists the result of an aggregate, written with x for its
// argument, over values. want is the value; err, when set, a part of the error.
var aggregateTypeCases3919 = []struct {
	agg    string
	values []string
	want   string
	err    string
}{
	{"sum(x)", []string{"duration('P1D')", "duration('P1D')"}, "P2D", ""},
	{"sum(x)", []string{"duration('P1D')", "duration('PT1H')"}, "P1DT1H", ""},
	{"sum(x)", []string{"duration('P1D')", "null"}, "P1D", ""},
	{"sum(x)", []string{"duration('P1D')", "duration('P-1D')"}, "PT0S", ""},
	{"sum(x)", []string{"1", "2.5", "null"}, "3.5", ""},
	{"sum(x)", []string{"1", "2"}, "3", ""},
	{"sum(x)", []string{"null", "null"}, "0", ""},
	{"sum(x)", []string{"duration('P1D')", "1"}, "", "InvalidArgumentType: sum() cannot mix numbers and durations"},
	{"sum(x)", []string{"duration('P1D')", "1.5"}, "", "InvalidArgumentType: sum() cannot mix numbers and durations"},
	{"sum(x)", []string{"'a'", "1"}, "", "InvalidArgumentType: sum() accepts numbers or durations, got String"},
	{"sum(x)", []string{"'a'", "null"}, "", "InvalidArgumentType: sum() accepts numbers or durations, got String"},
	{"sum(x)", []string{"'a'", "duration('P1D')"}, "", "InvalidArgumentType: sum() accepts numbers or durations, got String"},
	{"sum(x)", []string{"true", "1"}, "", "InvalidArgumentType: sum() accepts numbers or durations, got Bool"},
	{"sum(x)", []string{"date('2020-01-01')"}, "", "InvalidArgumentType: sum() accepts numbers or durations, got Date"},
	{"sum(x)", []string{"[1]"}, "", "InvalidArgumentType: sum() accepts numbers or durations, got List"},
	{"sum(x)", []string{"duration({days: 100000000000000})", "duration({days: 100000000000000})"}, "", "ArithmeticOverflow: sum() of durations"},
	{"avg(x)", []string{"duration({days: 100000000000000})", "duration({days: 100000000000000})"}, "P100000000000000D", ""},
	{"sum(x)", []string{"duration({seconds: 9000000000000000000})", "duration({seconds: 9000000000000000000})"}, "", "ArithmeticOverflow: sum() of durations"},
	{"avg(x)", []string{"duration({seconds: 9000000000000000000})", "duration({seconds: 9000000000000000000})"}, "", "ArithmeticOverflow: avg() of durations"},
	{"avg(x)", []string{"duration('P1D')", "duration('P1D')"}, "P1D", ""},
	{"avg(x)", []string{"duration('P1D')", "duration('PT1H')", "null"}, "PT12H30M", ""},
	{"avg(x)", []string{"duration('P1M')", "duration('P1D')"}, "P15DT17H14M33S", ""},
	{"avg(x)", []string{"1", "2.0", "null"}, "1.5", ""},
	{"avg(x)", []string{"null"}, "null", ""},
	{"avg(x)", []string{"duration('P1D')", "1"}, "", "InvalidArgumentType: avg() cannot mix numbers and durations"},
	{"avg(x)", []string{"duration('P1D')", "1.5"}, "", "InvalidArgumentType: avg() cannot mix numbers and durations"},
	{"avg(x)", []string{"'a'", "1"}, "", "InvalidArgumentType: avg() accepts numbers or durations, got String"},
	{"avg(x)", []string{"true"}, "", "InvalidArgumentType: avg() accepts numbers or durations, got Bool"},
	{"stDev(x)", []string{"1", "3", "null"}, "1.4142135623730951", ""},
	{"stDev(x)", []string{"5"}, "0", ""},
	{"stDev(x)", []string{"5", "null"}, "0", ""},
	{"stDev(x)", []string{"null"}, "null", ""},
	{"stDev(x)", []string{"'a'", "1"}, "", "InvalidArgumentType: stDev() accepts numbers, got String"},
	{"stDev(x)", []string{"duration('P1D')"}, "", "InvalidArgumentType: stDev() accepts numbers, got Duration"},
	{"stDevP(x)", []string{"1", "3", "null"}, "1", ""},
	{"stDevP(x)", []string{"5"}, "0", ""},
	{"stDevP(x)", []string{"0.0 / 0.0"}, "0", ""},
	{"stDevP(x)", []string{"null"}, "null", ""},
	{"stDevP(x)", []string{"'a'", "1"}, "", "InvalidArgumentType: stDevP() accepts numbers, got String"},
	{"stDevP(x)", []string{"duration('P1D')"}, "", "InvalidArgumentType: stDevP() accepts numbers, got Duration"},
	{"percentileCont(x, 0.5)", []string{"1", "2", "null"}, "1.5", ""},
	{"percentileCont(x, 0.5)", []string{"'a'", "1"}, "", "InvalidArgumentType: percentileCont() accepts numbers, got String"},
	{"percentileCont(x, 0.5)", []string{"duration('P1D')"}, "", "InvalidArgumentType: percentileCont() accepts numbers, got Duration"},
	{"percentileDisc(x, 0.5)", []string{"1", "2", "null"}, "1", ""},
	{"percentileDisc(x, 0.5)", []string{"'a'", "1"}, "", "InvalidArgumentType: percentileDisc() accepts numbers, got String"},
	{"percentileDisc(x, 0.5)", []string{"duration('P1D')"}, "", "InvalidArgumentType: percentileDisc() accepts numbers, got Duration"},
	// The aggregates that accept every type.
	{"count(x)", []string{"1", "'a'", "duration('P1D')", "null"}, "3", ""},
	{"min(x)", []string{"1", "'a'", "null"}, `"a"`, ""},
	{"max(x)", []string{"1", "'a'", "null"}, "1", ""},
	{"size(collect(x))", []string{"1", "'a'", "duration('P1D')", "null"}, "3", ""},
}

// aggregatePaths3919 are the statements that reach each aggregation path. {agg} is
// the aggregate over x, {prop} the same over the stored property n.p, and {list} the
// list of the values. Every one returns the aggregate in its only row, as r.
var aggregatePaths3919 = []struct{ name, setup, stmt string }{
	{"global", "", "UNWIND {list} AS x RETURN {agg} AS r"},
	{"grouped", "", "UNWIND {list} AS x WITH 1 AS g, x RETURN g, {agg} AS r"},
	{"with", "", "UNWIND {list} AS x WITH {agg} AS s RETURN s AS r"},
	{"order by", "", "UNWIND {list} AS x WITH 1 AS g, x RETURN g, {agg} AS r ORDER BY {agg}"},
	{"subquery", "", "CALL { UNWIND {list} AS x RETURN {agg} AS s } RETURN s AS r"},
	{"collect subquery", "", "RETURN COLLECT { UNWIND {list} AS x RETURN {agg} AS s }[0] AS r"},
	{"stored global", storedValues3919, "MATCH (n:V) RETURN {prop} AS r"},
	{"stored grouped", storedValues3919, "MATCH (n:V) RETURN n.g AS g, {prop} AS r"},
	{"stored with a count", storedValues3919, "MATCH (n:V) RETURN count(n) AS c, {prop} AS r"},
	{"stored, index", storedValues3919 + "; CREATE INDEX FOR (n:V) ON (n.p) OPTIONS {indexType: 'bsi'}", "MATCH (n:V) RETURN {prop} AS r"},
}

// storedValues3919 stores each value on a node, a null one as a missing property.
const storedValues3919 = "UNWIND {list} AS x CREATE (:V {g: 1, p: x})"

// TestAggregateTypes_3919 runs every case over every path, with the values in both
// orders, as a read and as a write transaction.
func TestAggregateTypes_3919(t *testing.T) {
	testfw.Begin(t).Parallel()
	for _, p := range aggregatePaths3919 {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			empty := newEngine3040(t) // for the paths that store nothing
			for _, c := range aggregateTypeCases3919 {
				backwards := make([]string, 0, len(c.values))
				for i := len(c.values) - 1; i >= 0; i-- {
					backwards = append(backwards, c.values[i])
				}
				for _, values := range [][]string{c.values, backwards} {
					fill := strings.NewReplacer(
						"{list}", "["+strings.Join(values, ", ")+"]",
						"{agg}", c.agg,
						"{prop}", strings.Replace(c.agg, "(x", "(n.p", 1))
					eng, part := empty, cypher.NewScope(t)
					if p.setup != "" {
						eng = newEngine3040(part)
						for _, stmt := range strings.Split(p.setup, "; ") {
							mustRun3040(t, eng, fill.Replace(stmt))
						}
					}
					stmt := fill.Replace(p.stmt)
					for name, run := range map[string]func(*testing.T, *cypher.Engine, string) (string, error){
						"write": writeResult3919, "read": readResult3919,
					} {
						got, err := run(t, eng, stmt)
						switch {
						case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
							t.Errorf("%s over %v (%s): got %s, error %v; want error %s", stmt, values, name, got, err, c.err)
						case c.err == "" && (err != nil || got != c.want):
							t.Errorf("%s over %v (%s): got %s, error %v; want %s", stmt, values, name, got, err, c.want)
						}
					}
					part.End()
				}
			}
		})
	}
}

// writeResult3919 returns column r of the only row of stmt, run in a write
// transaction.
func writeResult3919(t *testing.T, eng *cypher.Engine, stmt string) (string, error) {
	_, rows, err := run3040(t, eng, stmt)
	if err != nil {
		return "", err
	}
	if len(rows) != 1 {
		return "", fmt.Errorf("%d rows, want 1", len(rows))
	}
	return rows[0]["r"].String(), nil
}

// readResult3919 is [writeResult3919] for a read transaction.
func readResult3919(_ *testing.T, eng *cypher.Engine, stmt string) (r string, err error) {
	res, err := eng.Run(context.Background(), stmt, nil)
	if err != nil {
		return "", err
	}
	defer func() {
		if cerr := res.Close(); err == nil {
			err = cerr
		}
	}()
	n := 0
	for res.Next() {
		r = fmt.Sprint(res.Record()["r"])
		n++
	}
	if err := res.Err(); err != nil {
		return "", err
	}
	if n != 1 {
		return "", fmt.Errorf("%d rows, want 1", n)
	}
	return r, nil
}

// TestAggregateTypesStatements_3919 checks DISTINCT, groups of different types, and
// the use of a duration an aggregate returns.
func TestAggregateTypesStatements_3919(t *testing.T) {
	testfw.Begin(t).Parallel()
	checkScopeCases(t, []scopeCase{
		{"UNWIND [duration('P1D'), duration('P1D')] AS x RETURN sum(DISTINCT x) AS r", "P1D", ""},
		{"UNWIND [duration('P1D'), duration('P1D'), duration('PT1H')] AS x RETURN avg(DISTINCT x) AS r", "PT12H30M", ""},
		{"UNWIND [1, 1, 'a'] AS x RETURN sum(DISTINCT x) AS r", "", "InvalidArgumentType: sum() accepts"},
		{"UNWIND [1, 1, duration('P1D')] AS x RETURN avg(DISTINCT x) AS r", "", "InvalidArgumentType: avg() cannot mix"},
		{"UNWIND [1, 1, 'a'] AS x RETURN stDev(DISTINCT x) AS r", "", "InvalidArgumentType: stDev() accepts"},
		{"UNWIND [5, 5] AS x RETURN stDev(DISTINCT x) AS r", "0", ""},
		{"UNWIND [1, 1, 'a'] AS x RETURN stDevP(DISTINCT x) AS r", "", "InvalidArgumentType: stDevP() accepts"},
		{"UNWIND [1, 1, 'a'] AS x RETURN percentileCont(DISTINCT x, 0.5) AS r", "", "InvalidArgumentType: percentileCont() accepts"},
		{"UNWIND [1, 1, 'a'] AS x RETURN percentileDisc(DISTINCT x, 0.5) AS r", "", "InvalidArgumentType: percentileDisc() accepts"},
		// A number in one group and a duration in the next are no mix.
		{"UNWIND [{k: 1, x: 1}, {k: 2, x: duration('P1D')}, {k: 1, x: 2}] AS m WITH m.k AS k, sum(m.x) AS s ORDER BY k RETURN collect(s) AS r", "[3, P1D]", ""},
		{"UNWIND [{k: 1, x: 1}, {k: 2, x: duration('P1D')}, {k: 1, x: 2}] AS m WITH m.k AS k, avg(m.x) AS s ORDER BY k RETURN collect(s) AS r", "[1.5, P1D]", ""},
		// The result is a duration to the rest of the statement.
		{"UNWIND [duration('P1D')] AS x RETURN sum(x).days AS r", "1", ""},
		{"UNWIND [duration('P1D')] AS x RETURN date('2020-01-01') + sum(x) AS r", "2020-01-02", ""},
		{"UNWIND [duration('P1D')] AS x WITH avg(x) AS s RETURN date('2020-01-01') + s AS r", "2020-01-02", ""},
		{"UNWIND [duration('P1D'), duration('P3D')] AS x RETURN sum(x) / 2 AS r", "P2D", ""},
		// Graph elements and maps.
		{"MATCH (n:A) RETURN sum(n) AS r", "", "InvalidArgumentType: sum() accepts"},
		{"UNWIND [{a: 1}] AS x RETURN avg(x) AS r", "", "InvalidArgumentType: avg() accepts"},
	})
}

// TestAvgOfManyDurations_3919 divides by a count whose reciprocal is not exact in
// binary; it needs the exact division of a duration (rmp #3924).
func TestAvgOfManyDurations_3919(t *testing.T) {
	testfw.Begin(t).Parallel()
	checkScopeCases(t, []scopeCase{
		{"UNWIND range(1, 49) AS i WITH duration('P1D') AS x RETURN avg(x) AS r", "P1D", ""},
	})
}
