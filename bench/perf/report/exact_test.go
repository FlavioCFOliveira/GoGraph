package report

import (
	"bytes"
	"regexp"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
)

// exponent matches a number written in exponent notation (1.2e+07, 3e-10).
var exponent = regexp.MustCompile(`\d[eE][+-]\d`)

// TestViewValuesAreExactWithoutExponent pins the formatting policy of the
// views (rmp #3284): every rational statistic is exact, printed digit for
// digit when its decimal expansion terminates and otherwise as the shortest
// decimal of its nearest float64, and no cell uses exponent notation.
func TestViewValuesAreExactWithoutExponent(t *testing.T) {
	t.Parallel()
	contiguous := func(path string, count int64, alloc uint64, overlap int64, els ...int64) []perf.Record {
		recs := make([]perf.Record, 0, len(els))
		at := int64(0)
		for i, e := range els {
			recs = append(recs, perf.Record{Path: path, Task: path, Unit: "op", RunNum: int64(i), Parent: -1,
				StartNs: at, WindowNs: e, ElapsedNs: e, Count: count, AllocMeasured: true, AllocBytes: alloc, AllocObjects: 3 * alloc, Overlap: overlap})
			at += e
		}
		return recs
	}
	for _, c := range []struct {
		name string
		recs []perf.Record
		want []string
	}{{
		// Large non-terminating quotients: 'g' wrote 1.2048192771084337e+07
		// and 8.300000000033333e+10ns.
		name: "non-terminating",
		recs: contiguous("Q", 1_000_000_000, 1, 0, 83_000_000_000, 83_000_000_000, 83_000_000_001),
		want: []string{
			" 12048192.771084337 op/s ", // median of 1e18/83e9 (twice) and 1e18/(83e9+1)
			" 12048192.77103595 op/s ",  // 3e18/(249e9+1)
			" 83000000000.33333ns ",     // (249e9+1)/3
			" 1m23s ",                   // min, a whole number of ns
			" 1m23.000000001s ",         // max
			" 0.000000001 ",             // B/op: 3/3e9, 'g' wrote 1e-09
			" 0.000000003 ",             // allocs/op: 9/3e9
		},
	}, {
		// A terminating mean that float64 cannot hold (spacing 2 at 2^53).
		name: "terminating",
		recs: contiguous("T", 2, 1, 0, 1<<53+1, 1<<53+2),
		want: []string{
			" 9007199254740993.5ns ", // (2^53+1 + 2^53+2)/2 exactly; float64 held 9007199254740994
			" 0.5 ",                  // B/op: 2/4
			" 1.5 ",                  // allocs/op: 6/4
		},
	}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var b bytes.Buffer
			if err := Render(&b, c.recs, View{Kind: SumByName}, nil); err != nil {
				t.Fatal(err)
			}
			out := b.String()
			if m := exponent.FindString(out); m != "" {
				t.Errorf("exponent notation %q in:\n%s", m, out)
			}
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("missing %q in:\n%s", w, out)
				}
			}
		})
	}
}
