package cypher_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestOpenCypherDetails_4120 pins five details of openCypher (rmp #4120): a line break in a
// string, the sign plus, the names of UTC, the message of a relationship that cannot be
// written, and rand() inside an aggregate in ORDER BY.
func TestOpenCypherDetails_4120(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	first := func(q string) (string, error) {
		res, err := eng.RunAny(t.Context(), q, nil)
		if err != nil {
			return "", err
		}
		defer func() { _ = res.Close() }()
		var got string
		if res.Next() {
			got = fmt.Sprint(res.Record()["x"])
		}
		return got, res.Err()
	}
	zoned := func(zone string) string {
		return "RETURN toString(datetime({year: 2020, timezone: '" + zone + "'})) AS x"
	}
	for _, c := range []struct{ query, want, err string }{
		{query: "RETURN 'a\nb' AS x", want: `"a\nb"`},
		{query: "RETURN \"a\r\nb\" AS x", want: `"a\r\nb"`},
		{query: "WITH 1 AS i RETURN '\n' + i + '\n' AS x", want: `"\n1\n"`},
		{query: "CREATE (n:Q {s: 'a\nb'}) RETURN n.s AS x", want: `"a\nb"`},
		{query: "MATCH (n:Q) WHERE n.s = 'a\nb' // '\nRETURN count(*) AS x", want: "1"},
		{query: "RETURN 'a\nb AS x", err: "unterminated string literal"},
		{query: "RETURN 'a\\\nb' AS x", err: "invalid escape sequence"},
		{query: "RETURN 'a\nb' AS x,\n  ~", err: `"~" at 3:2`},

		{query: "RETURN +1 AS x", want: "1"},
		{query: "WITH 1.5 AS f RETURN + + f AS x", want: "1.5"},
		{query: "WITH 2 AS i RETURN +-+i AS x", want: "-2"},
		{query: "RETURN +null AS x", want: "null"},
		{query: "RETURN 1 +'a' AS x", want: `"1a"`},
		{query: "RETURN +'a' AS x", err: `operator "+" expects a number, got String`},
		{query: "WITH [1] AS l RETURN +l AS x", err: `operator "+" expects a number, got List`},
		{query: "RETURN +(NOT true) AS x", err: `operator "+" expects a number, got Bool`},
		{query: "RETURN -+'a' AS x", err: `expects a number, got String`},

		{query: zoned("GMT"), want: `"2020-01-01T00:00Z[GMT]"`},
		{query: zoned("zulu"), want: `"2020-01-01T00:00Z[Zulu]"`},
		{query: zoned("Etc/GMT+0"), want: `"2020-01-01T00:00Z[Etc/GMT+0]"`},
		{query: zoned("UTC"), want: `"2020-01-01T00:00Z"`},
		{query: zoned("GMT+0"), err: `time zone "GMT+0"`},
		{query: "RETURN toString(datetime('2020-01-01T00:00Z[Greenwich]')) AS x", want: `"2020-01-01T00:00Z[Greenwich]"`},
		{query: "RETURN datetime('2020-01-01T00:00[Zulu]').timezone AS x", want: `"Zulu"`},
		{query: "CREATE (n:Z {at: datetime('2020-01-01T00:00[GMT]')})", want: ""},
		{query: "MATCH (n:Z) RETURN toString(n.at) AS x", want: `"2020-01-01T00:00Z[GMT]"`},
		{query: "MATCH (n:Z {at: datetime('2020-01-01T00:00Z')}) RETURN count(n) AS x", want: "1"},

		{query: "CREATE (a)<-[:R]->(b)", err: "a relationship to write must have one direction"},
		{query: "CREATE (a)-[:R]-(b)", err: "a relationship to write must have one direction"},
		{query: "CREATE (a)-[:R|S]->(b)", err: "a relationship to write must have exactly one type"},
		{query: "MERGE (a)-[:R*2]->(b)", err: "a relationship to write must not have a variable length"},

		{query: "UNWIND [1] AS i RETURN count(rand()) AS x", err: "cannot be used inside an aggregate"},
		{query: "UNWIND [1] AS i RETURN count(i) AS x ORDER BY sum(rand())", err: "cannot be used inside an aggregate"},
		{query: "UNWIND [1] AS i RETURN *, count(*) AS x ORDER BY sum(rand())", err: "cannot be used inside an aggregate"},
		{query: "UNWIND [1] AS i WITH *, count(*) AS x ORDER BY max(randomUUID()) RETURN x", err: "cannot be used inside an aggregate"},
		{query: "WITH sum(rand()) AS x RETURN x", err: "cannot be used inside an aggregate"},
		{query: "UNWIND [1] AS i WITH i, count(*) AS x ORDER BY max(i * rand()) RETURN x", err: "cannot be used inside an aggregate"},
		{query: "UNWIND [1] AS x RETURN x ORDER BY rand()", want: "1"},
	} {
		got, err := first(c.query)
		switch {
		case c.err == "" && (err != nil || got != c.want):
			t.Errorf("%q: %s, %v; want %s", c.query, got, err, c.want)
		case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
			t.Errorf("%q: %s, %v; want an error with %q", c.query, got, err, c.err)
		}
	}
}
