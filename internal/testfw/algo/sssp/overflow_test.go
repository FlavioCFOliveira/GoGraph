//go:build gograph_debug

package sssp

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// panicOf returns the text of the panic f raises, "" for none.
func panicOf(f func()) (text string) {
	defer func() {
		if p := recover(); p != nil {
			text = fmt.Sprint(p)
		}
	}()
	f()
	return ""
}

// TestOverflowAssertion runs int32 graphs whose distances do not fit the weight
// type: the debug build must panic. An arc whose sum with the true distance of
// its source exceeds the type is always relaxed at that distance or, before it,
// at a larger one, so the reference in int64 predicts the panic. Graphs that
// keep the documented precondition must not panic.
func TestOverflowAssertion(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	entries := map[string]func(g *oracle.Graph[int32]) error{
		"BellmanFord": func(g *oracle.Graph[int32]) error { return second(search.BellmanFord(g.CSR(t), g.Source)) },
		"JohnsonAPSP": func(g *oracle.Graph[int32]) error { return second(search.JohnsonAPSP(g.CSR(t))) },
	}
	overflows := 0
	for range testfw.AtLeast(r, 60) {
		g := oracle.Generate[int32](r, oracle.DomainOvf, oracle.Spec{N: testfw.IntBetween(r, 3, 16)})
		exact, _ := oracle.BellmanFord(oracle.Convert[int64](g), g.Source)
		wraps := false
		for _, a := range g.Arcs {
			d, ok := exact.At(a.From)
			wraps = wraps || (ok && d+int64(a.W) > math.MaxInt32)
		}
		if !wraps {
			continue
		}
		overflows++
		for name, run := range entries {
			var err error
			if p := panicOf(func() { err = run(g) }); !strings.Contains(p, "integer distance overflow") {
				t.Errorf("%s: panic %q, error %v, want the overflow assertion on %v", name, p, err, g)
			}
		}
	}
	if overflows == 0 {
		t.Error("no input overflowed")
	}
	for _, d := range oracle.Domains[int32](oracle.DomainOvf, oracle.DomainNegCycR, oracle.DomainNegCycU) {
		g := oracle.Generate[int32](r, d, oracle.Spec{N: 16})
		for name, run := range entries {
			var err error
			if p := panicOf(func() { err = run(g) }); p != "" || err != nil {
				t.Errorf("%s on %v: panic %q, error %v", name, g, p, err)
			}
		}
	}
	t.Logf("%d overflowing inputs", overflows)
}
