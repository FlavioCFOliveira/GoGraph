package execution

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestReadQueriesAreLDBCShapes guards the read set (rmp #3278, F6): every
// query is distinct, names the LDBC SNB Interactive query it adapts, starts
// from the drawn $person and expands relationships, references only
// parameters the feed binds, and every bound parameter is used by some query.
// The set it replaced held label scans named after LDBC queries, two
// identical files, and a drawn parameter no query referenced.
func TestReadQueriesAreLDBCShapes(t *testing.T) {
	t.Parallel()
	qs, err := loadQueries(DefaultReadQueryDir, DefaultReadQueries)
	if err != nil {
		t.Fatal(err)
	}
	bound := readParams(make([]int64, readParamCount))
	used := map[string]bool{}
	param := regexp.MustCompile(`\$(\w+)`)
	texts := map[string]string{}
	for _, q := range qs {
		if prev, dup := texts[q.Text]; dup {
			t.Errorf("%s and %s are the same query", prev, q.Name)
		}
		texts[q.Text] = q.Name
		if want := "LDBC SNB Interactive IC" + strings.TrimPrefix(q.Name, "ic") + ","; !strings.Contains(q.Text, want) {
			t.Errorf("%s does not name its LDBC source %q", q.Name, want)
		}
		if !strings.Contains(q.Text, "$person") {
			t.Errorf("%s does not start from the drawn $person", q.Name)
		}
		if !strings.Contains(q.Text, "-[:KNOWS") {
			t.Errorf("%s expands no KNOWS relationship", q.Name)
		}
		for _, m := range param.FindAllStringSubmatch(q.Text, -1) {
			if _, ok := bound[m[1]]; !ok {
				t.Errorf("%s references $%s, which the feed does not bind", q.Name, m[1])
			}
			used[m[1]] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(bound)) {
		if !used[name] {
			t.Errorf("the feed binds $%s, which no query references", name)
		}
	}
}

// TestReadParamsDistinctPersons: the second person is never the first, for
// every first person and every draw of the second.
func TestReadParamsDistinctPersons(t *testing.T) {
	t.Parallel()
	const persons = 5
	for a := range int64(persons) {
		seen := map[string]bool{}
		for b := range int64(persons - 1) {
			p := readParams([]int64{a, b, 0, 0})
			if p["person"] == p["person2"] {
				t.Fatalf("draw (%d, %d) binds the same person twice", a, b)
			}
			seen[p["person2"].String()] = true
		}
		if len(seen) != persons-1 {
			t.Fatalf("first person %d: %d distinct second persons, want %d", a, len(seen), persons-1)
		}
	}
}
