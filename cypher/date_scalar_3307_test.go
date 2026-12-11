package cypher_test

// date_scalar_3307_test.go — the unboxed property filler converts a Date carried
// by the box-free read (rmp #3307) exactly as the boxed row path does, on narrow,
// wide (> 8 properties) and map-tier nodes.

import (
	"fmt"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func TestColumnarAggArgument_DateOnEveryBagTier(t *testing.T) {
	t.Parallel()
	day := time.Date(2013, 5, 17, 0, 0, 0, 0, time.UTC)
	g := lpg.New[string, float64](adjlist.Config{})
	for i := range 9 {
		k := fmt.Sprintf("n%d", i)
		if err := g.AddNode(k); err != nil {
			t.Fatal(err)
		}
		set := func(key string, v lpg.PropertyValue) {
			t.Helper()
			if err := g.SetNodeProperty(k, key, v); err != nil {
				t.Fatalf("SetNodeProperty %s.%s: %v", k, key, err)
			}
		}
		set("g", lpg.Int64Value(int64(i%2)))
		switch i % 3 {
		case 1: // wide: more than 8 properties, so the bag carries its offset index
			for j := range 12 {
				set(fmt.Sprintf("p%02d", j), lpg.Int64Value(int64(j)))
			}
		case 2: // map tier: a bytes value is not streamed
			set("raw", lpg.BytesValue([]byte{1, 2, 3}))
		}
		set("v", lpg.DateValue(day.AddDate(0, 0, i*37-100)))
	}

	for _, agg := range []struct{ template, col string }{
		{"min(%s) AS a", "a"},
		{"max(%s) AS a", "a"},
		{"collect(%s) AS a", "a"},
		{"count(DISTINCT %s) AS a", "a"},
	} {
		assertArgColumnarMatchesFallback(t, g, "v", "n.g AS g, ", agg.template, "g", agg.col)
	}

	// Both arms could agree on a wrong answer; pin the global extremes too.
	got := assertArgColumnarMatchesFallback(t, g, "v", "", "min(%s) AS a", "a")
	if want := fmt.Sprintf("[a=%v ]", day.AddDate(0, 0, -100).Format("2006-01-02")); fmt.Sprint(got) != want {
		t.Fatalf("min date = %v, want %v", got, want)
	}
}
