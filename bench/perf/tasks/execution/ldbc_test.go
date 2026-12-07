package execution

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// ldbcRelationships are the relationship types each reference query
// (ldbc_snb_interactive_v1_impls commit 11db98cc, cypher/queries) traverses,
// less the hops an adaptation drops as its file states (IC1: STUDY_AT and the
// company IS_LOCATED_IN Country; IC11: the company IS_LOCATED_IN Country;
// IC14: the reply-interaction weight).
var ldbcRelationships = map[string][]string{
	"ic1":  {"KNOWS", "IS_LOCATED_IN", "WORK_AT"},
	"ic2":  {"KNOWS", "HAS_CREATOR"},
	"ic3":  {"IS_PART_OF", "KNOWS", "IS_LOCATED_IN", "HAS_CREATOR"},
	"ic4":  {"KNOWS", "HAS_CREATOR", "HAS_TAG"},
	"ic5":  {"KNOWS", "HAS_MEMBER", "HAS_CREATOR", "CONTAINER_OF"},
	"ic6":  {"KNOWS", "HAS_CREATOR", "HAS_TAG"},
	"ic7":  {"HAS_CREATOR", "LIKES", "KNOWS"},
	"ic8":  {"HAS_CREATOR", "REPLY_OF"},
	"ic9":  {"KNOWS", "HAS_CREATOR"},
	"ic10": {"KNOWS", "IS_LOCATED_IN", "HAS_CREATOR", "HAS_TAG", "HAS_INTEREST"},
	"ic11": {"KNOWS", "WORK_AT"},
	"ic12": {"HAS_TYPE|IS_SUBCLASS_OF", "KNOWS", "HAS_CREATOR", "REPLY_OF", "HAS_TAG"},
	"ic13": {"KNOWS"},
	"ic14": {"KNOWS"},
}

// TestReadQueriesAreLDBCShapes guards the read set (rmp #3278, F6): it holds
// the fourteen LDBC SNB Interactive complex reads, every query is distinct,
// names the LDBC query it takes, starts from the drawn person, traverses
// every relationship type of its reference shape (ldbcRelationships),
// references only parameters the feed binds, and every bound parameter is used
// by some query. The set it replaced held label scans named after LDBC
// queries, two identical files, and a drawn parameter no query referenced.
func TestReadQueriesAreLDBCShapes(t *testing.T) {
	t.Parallel()
	qs, err := loadQueries(DefaultReadQueryDir, DefaultReadQueries)
	if err != nil {
		t.Fatal(err)
	}
	if len(qs) != len(ldbcRelationships) {
		t.Fatalf("%d read queries, want the %d IC queries", len(qs), len(ldbcRelationships))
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
			t.Errorf("%s does not start from the drawn person", q.Name)
		}
		rels, ok := ldbcRelationships[q.Name]
		if !ok {
			t.Errorf("%s is not an IC query", q.Name)
		}
		for _, r := range rels {
			if !strings.Contains(q.Text, "[:"+r) && !strings.Contains(q.Text, ":"+r+"]") {
				t.Errorf("%s does not traverse %s", q.Name, r)
			}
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
			tup := make([]int64, readParamCount)
			tup[0], tup[1], tup[6], tup[7] = a, b, a, b
			p := readParams(tup)
			if p["person"] == p["person2"] {
				t.Fatalf("draw (%d, %d) binds the same person twice", a, b)
			}
			if p["countryXName"] == p["countryYName"] {
				t.Fatalf("draw (%d, %d) binds the same country twice", a, b)
			}
			seen[p["person2"].String()] = true
		}
		if len(seen) != persons-1 {
			t.Fatalf("first person %d: %d distinct second persons, want %d", a, len(seen), persons-1)
		}
	}
}
