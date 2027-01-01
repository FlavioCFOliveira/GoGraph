package cypher

// rewrite_memo_4248_test.go — a text that is repeated as it is is rewritten once (rmp #4248).
//
// Layer: short.

import (
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestRewriteMemo_SameResult: the memo gives for every text what the parser gives, the first time and later, for many
// more texts than it has slots, from several goroutines. A text comes to be kept only when it is repeated.
func TestRewriteMemo_SameResult(t *testing.T) {
	testfw.Begin(t)
	m := newRewriteMemo()
	kept := func() (n int) {
		for i := range m.slots {
			if m.slots[i].kept.Load() != nil {
				n++
			}
		}
		return n
	}
	text := func(i int) string {
		return []string{
			fmt.Sprintf("MATCH (n:N) WHERE n.k = -%d AND n.f = %d.5 RETURN n", i, i),
			fmt.Sprintf("MATCH (n:N%d) WHERE n.s = 'a%d' RETURN n", i, i),
			fmt.Sprintf("MATCH (n:N%d) WHERE n.k = $x RETURN n", i),
			fmt.Sprintf("RETURN 'open%d", i),
			"RETURN 1 AS x" + strings.Repeat(" ", rewriteMaxText+i),
		}[i%5]
	}
	check := func(i int) {
		q := text(i)
		stripped, lits, ok := m.strip(q)
		want, params, wantOK := parser.StripLiterals(q)
		if stripped != want || ok != wantOK || fmt.Sprint(lits.params) != fmt.Sprint(params) {
			t.Errorf("%s: %q %v %v, want %q %v %v", q, stripped, lits.params, ok, want, params, wantOK)
		}
		for _, user := range []map[string]expr.Value{nil, {"x": expr.IntegerValue(1)}} {
			got, want := mergeAutoParams(user, lits), mergeAutoParams(user, hoistedLiterals{params: params})
			if !maps.EqualFunc(got, want, func(a, b expr.Value) bool { return a == b }) || len(user) > 1 {
				t.Errorf("%s: %v, want %v", q, got, want)
			}
		}
	}
	const texts = 5 * rewriteSlots
	for i := range texts {
		check(i)
	}
	if n := kept(); n != 0 {
		t.Errorf("%d texts are kept that came once", n)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for i := range texts {
				check(i % 50)
				check(i % 50)
				check(i)
			}
		})
	}
	wg.Wait()
	if n := kept(); n < 20 || n > rewriteSlots {
		t.Errorf("%d texts are kept of those that were repeated", n)
	}
}

// TestRewriteMemo_SharedValues: executions of one text share the map of its values, and none writes to it.
func TestRewriteMemo_SharedValues(t *testing.T) {
	testfw.Begin(t)
	e := indexed4215(t, 200)
	const q = "MATCH (n:N) WHERE n.k >= 5 AND n.k < 7 AND n.f <> -1.5 RETURN n.v + 0 AS v"
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for i := range 20 {
				var p map[string]expr.Value
				if i%4 == 3 {
					p = map[string]expr.Value{"unused": expr.IntegerValue(i)}
				}
				rows, err := drain4171(e.Run(t.Context(), q, p))
				if err != nil || fmt.Sprint(rows) != "[[expr.IntegerValue:5] [expr.IntegerValue:6]]" {
					t.Errorf("%v (%v)", rows, err)
				}
			}
		})
	}
	wg.Wait()
	_, lits, ok := e.rewrites.strip(q)
	if !ok || len(lits.values) != 3 || fmt.Sprint(lits.values) != fmt.Sprint(lits.bindFresh()) {
		t.Errorf("%v, want the three literals %v", lits.values, lits.params)
	}
}

// bindFresh returns a new map of the literals.
func (l hoistedLiterals) bindFresh() map[string]expr.Value {
	return hoistedLiterals{params: l.params}.bind(nil)
}
