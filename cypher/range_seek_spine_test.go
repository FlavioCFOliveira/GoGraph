package cypher_test

// range_seek_spine_test.go — rmp #2245: a range predicate with any number of
// conjuncts on one indexed property keeps the B+tree range seek, and the shapes
// whose bounds would not be necessary conditions still decline.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

const spinePop = 3000

// spineEngine seeds :R nodes with name "name%05d", age i and an unindexed note
// equal to the name, and creates btrees on name and age; disableRange turns the
// range seek off for the differential arm.
func spineEngine(t *testing.T, disableRange bool) *cypher.Engine {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	for i := 0; i < spinePop; i++ {
		key := fmt.Sprintf("r%05d", i)
		name := fmt.Sprintf("name%05d", i)
		if err := g.AddNode(key); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeLabel(key, "R"); err != nil {
			t.Fatal(err)
		}
		for k, v := range map[string]lpg.PropertyValue{
			"name": lpg.StringValue(name), "note": lpg.StringValue(name), "age": lpg.Int64Value(int64(i)),
		} {
			if err := g.SetNodeProperty(key, k, v); err != nil {
				t.Fatal(err)
			}
		}
	}
	eng := cypher.NewEngineWithOptions(g, cypher.EngineOptions{
		DisableRangeIndexSeek: disableRange,
		MaxResultRows:         cypher.MaxResultRowsUnlimited,
	})
	for _, q := range []string{
		`CREATE INDEX FOR (n:R) ON (n.name) OPTIONS {indexType:'btree'}`,
		`CREATE INDEX FOR (n:R) ON (n.age) OPTIONS {indexType:'btree'}`,
	} {
		if _, err := eng.Run(context.Background(), q, nil); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return eng
}

// spineRows runs q and returns column nm as sorted strings.
func spineRows(t *testing.T, eng *cypher.Engine, q string) []string {
	t.Helper()
	res, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	var out []string
	for res.Next() {
		out = append(out, fmt.Sprint(res.Record()["nm"]))
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	_ = res.Close()
	sort.Strings(out)
	return out
}

// spineOracle is the absolute answer: the quoted names of the nodes i for which
// keep holds, computed in Go from the fixture's definition.
func spineOracle(keep func(i int, name string) bool) []string {
	var out []string
	for i := 0; i < spinePop; i++ {
		name := fmt.Sprintf("name%05d", i)
		if keep(i, name) {
			out = append(out, fmt.Sprintf("%q", name))
		}
	}
	sort.Strings(out)
	return out
}

func TestRangeSeekSpine(t *testing.T) {
	t.Parallel()
	on, off := spineEngine(t, false), spineEngine(t, true)
	const pre = `MATCH (p:R) WHERE `
	const post = ` RETURN p.name AS nm`
	for _, tc := range []struct {
		name, where string
		wantSeek    bool
		keep        func(i int, s string) bool
	}{
		{"three conjuncts", `p.name >= "name00100" AND p.name < "name00200" AND p.name <> "zzz"`, true,
			func(_ int, s string) bool { return s >= "name00100" && s < "name00200" }},
		{"residual inequality removes a row", `p.name >= "name00100" AND p.name < "name00200" AND p.name <> "name00150"`, true,
			func(_ int, s string) bool { return s >= "name00100" && s < "name00200" && s != "name00150" }},
		{"tightest of several bounds", `p.name > "name00050" AND p.name >= "name00100" AND p.name < "name00200" AND p.name <= "name00300"`, true,
			func(_ int, s string) bool { return s >= "name00100" && s < "name00200" }},
		{"nested AND spine", `(p.name >= "name00100" AND p.note IS NOT NULL) AND (p.name < "name00200" AND p.name <> "zzz")`, true,
			func(_ int, s string) bool { return s >= "name00100" && s < "name00200" }},
		{"prefix with extra conjuncts", `p.name STARTS WITH "name001" AND p.name <> "name00105" AND p.name < "name00150"`, true,
			func(_ int, s string) bool {
				return strings.HasPrefix(s, "name001") && s != "name00105" && s < "name00150"
			}},
		{"numeric three conjuncts", `p.age >= 100 AND p.age < 200 AND p.age <> 150`, true,
			func(i int, _ string) bool { return i >= 100 && i < 200 && i != 150 }},
		{"inverted bounds are empty", `p.name >= "name00200" AND p.name < "name00100" AND p.name <> "zzz"`, true,
			func(int, string) bool { return false }},

		// Negatives: refusal by default.
		{"NOT of a range", `NOT (p.name >= "name00100" AND p.name < "name02900")`, false,
			func(_ int, s string) bool { return s < "name00100" || s >= "name02900" }},
		{"OR of ranges", `p.name >= "name02990" OR p.name < "name00010"`, false,
			func(_ int, s string) bool { return s >= "name02990" || s < "name00010" }},

		// One condition of a conjunction finds the nodes, whatever the others are (rmp #4256).
		{"NOT on the spine", `p.name >= "name00100" AND p.name < "name00200" AND NOT p.name = "name00150"`, true,
			func(_ int, s string) bool { return s >= "name00100" && s < "name00200" && s != "name00150" }},
		{"OR on the spine", `p.name >= "name00100" AND p.name < "name00200" AND (p.name = "name00150" OR p.age = 160)`, true,
			func(i int, s string) bool {
				return s >= "name00100" && s < "name00200" && (s == "name00150" || i == 160)
			}},
		{"mixed-property string", `p.name >= "name00100" AND p.name < "name00200" AND p.note < "name00150"`, true,
			func(_ int, s string) bool { return s >= "name00100" && s < "name00150" }},
		{"mixed-property numeric", `p.age >= 100 AND p.age < 200 AND p.note < "name00150"`, true,
			func(i int, _ string) bool { return i >= 100 && i < 150 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := pre + tc.where + post
			plan, err := on.Explain(q, nil)
			if err != nil {
				t.Fatalf("Explain: %v", err)
			}
			if got := strings.Contains(plan, "NodeByIndexRangeScan"); got != tc.wantSeek {
				t.Fatalf("range seek = %v, want %v\n%s", got, tc.wantSeek, plan)
			}
			if offPlan, _ := off.Explain(q, nil); tc.wantSeek && strings.Contains(offPlan, "NodeByIndexRangeScan") {
				t.Fatalf("disabled arm seeks too; the differential is degenerate\n%s", offPlan)
			}
			want := spineOracle(tc.keep)
			gotOn, gotOff := spineRows(t, on, q), spineRows(t, off, q)
			if strings.Join(gotOn, ",") != strings.Join(want, ",") {
				t.Fatalf("enabled vs Go oracle: %d rows, want %d", len(gotOn), len(want))
			}
			if strings.Join(gotOff, ",") != strings.Join(want, ",") {
				t.Fatalf("disabled vs Go oracle: %d rows, want %d", len(gotOff), len(want))
			}
		})
	}
}
