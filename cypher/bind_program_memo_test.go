package cypher

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// TestBindProgramMemo_CachedMatchesRebuilt pins rmp #3098: executions whose
// binding programs come from the plan-cache entry return exactly what a fresh
// build returns, the Filter and Projection sites reuse a stored program, and an
// execution where a swap gate fired never consults the program memo.
func TestBindProgramMemo_CachedMatchesRebuilt(t *testing.T) {
	t.Parallel()
	cached := layoutMemoEngine(t)
	for i, tc := range layoutMemoShapes {
		t.Run(tc.q, func(t *testing.T) {
			want := layoutMemoRows(t, layoutMemoEngine(t), tc.q, tc.params, tc.ordered)
			entry, _, err := cached.parseAndAnalyse(tc.q)
			if err != nil {
				t.Fatal(err)
			}
			for n := 0; n < 3; n++ {
				if got := layoutMemoRows(t, cached, tc.q, tc.params, tc.ordered); got != want {
					t.Fatalf("execution %d differs from a rebuilt plan:\ngot:\n%s\nwant:\n%s", n, got, want)
				}
			}
			hits, misses := entry.layouts.progHits.Load(), entry.layouts.progMisses.Load()
			if tc.swap {
				if hits != 0 || misses != 0 {
					t.Fatalf("a swap-firing execution consulted the program memo: hits=%d misses=%d", hits, misses)
				}
				return
			}
			// The first two shapes are the Filter and general-path Projection
			// sites the memo exists for; both must be answered from it.
			if i < 2 && hits == 0 {
				t.Fatalf("program memo never hit (misses=%d): the cached path is not exercised", misses)
			}
		})
	}
}

// TestBindProgramMemo_ConcurrentExecutions is the isolation gate of rmp #3098:
// 64 goroutines execute ONE cached entry with different parameter values, so a
// shared program that carried an execution's parameters, graph view or build
// options would answer one worker with another's rows, and a write to a shared
// program is reported under -race.
func TestBindProgramMemo_ConcurrentExecutions(t *testing.T) {
	t.Parallel()
	e := layoutMemoEngine(t)
	const q = "MATCH (n:Big) WHERE n.k > $lo AND n.k < $lo + 4 RETURN n.k AS k, toString(n.k) + '!' AS s"
	render := func(rows []string) string {
		sort.Strings(rows)
		var b strings.Builder
		for _, row := range rows {
			b.WriteString(row)
			b.WriteByte('\n')
		}
		return b.String()
	}
	answer := func(lo int64) string {
		rows := make([]string, 0, 3)
		for k := lo + 1; k < lo+4; k++ {
			rows = append(rows, fmt.Sprintf("%d|%q|", k, fmt.Sprintf("%d!", k)))
		}
		return render(rows)
	}
	run := func(lo int64) (string, error) {
		r, err := e.Run(context.Background(), q, map[string]expr.Value{"lo": expr.IntegerValue(lo)})
		if err != nil {
			return "", err
		}
		var rows []string
		for r.Next() {
			rows = append(rows, fmt.Sprintf("%v|%v|", r.ValueAt(0), r.ValueAt(1)))
		}
		if err := r.Err(); err != nil {
			return "", err
		}
		return render(rows), nil
	}
	// Prime the entry so every concurrent execution can reuse its programs.
	if got, err := run(10); err != nil || got != answer(10) {
		t.Fatalf("priming execution: got %q, err %v", got, err)
	}
	const workers, iters = 64, 8
	var wg sync.WaitGroup
	errs := make(chan string, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				lo := int64((w*iters + i) % 60)
				got, err := run(lo)
				if err != nil {
					errs <- err.Error()
					return
				}
				if want := answer(lo); got != want {
					errs <- fmt.Sprintf("worker %d lo=%d: got %q, want %q", w, lo, got, want)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
	entry, _, err := e.parseAndAnalyse(q)
	if err != nil {
		t.Fatal(err)
	}
	if entry.layouts.progHits.Load() == 0 {
		t.Fatal("the concurrent executions never reused a stored program")
	}
}

// TestBindProgram_ReusableForIsExact pins the reuse rule: a stored program is
// reused only when the execution's resolution would produce it. Since rmp #3338
// that includes a program with an entity binding, reused only when every
// metadata field and list it carries is equal.
func TestBindProgram_ReusableForIsExact(t *testing.T) {
	t.Parallel()
	rs := newRowSchema(map[string]int{"a": 0, "b": 1})
	stored := newRowBindPlan(rs, &buildOpts{}, nil, nil).program()
	if !stored.reusableFor(newRowBindPlan(rs, &buildOpts{}, nil, nil)) {
		t.Fatal("identical inputs and facts must reuse the stored program")
	}
	scalar := &buildOpts{scalarCols: map[string]struct{}{"b": {}}}
	if stored.reusableFor(newRowBindPlan(rs, scalar, nil, nil)) {
		t.Fatal("a scalar-column fact the stored program lacks must not reuse it")
	}
	edgeInfo := edgeVarInfo{srcCol: 0, edgeCol: 1, dstCol: 2, dirCol: -1, edgeType: "T", acceptedTypes: []string{"T", "U"}}
	edge := &buildOpts{edgeVarMeta: map[string]edgeVarInfo{"a": edgeInfo}}
	if stored.reusableFor(newRowBindPlan(rs, edge, nil, nil)) {
		t.Fatal("an entity fact the stored program lacks must not reuse it")
	}
	edgeProg := newRowBindPlan(rs, edge, nil, nil).program()
	if !edgeProg.reusableFor(newRowBindPlan(rs, edge, nil, nil)) {
		t.Fatal("identical entity metadata must reuse the stored program")
	}
	for name, mutate := range map[string]func(*edgeVarInfo){
		"edgeCol":       func(i *edgeVarInfo) { i.edgeCol = 3 },
		"dirCol":        func(i *edgeVarInfo) { i.dirCol = 4 },
		"dir":           func(i *edgeVarInfo) { i.dir = 1 },
		"edgeType":      func(i *edgeVarInfo) { i.edgeType = "U" },
		"acceptedTypes": func(i *edgeVarInfo) { i.acceptedTypes = []string{"T", "V"} },
		"fewer types":   func(i *edgeVarInfo) { i.acceptedTypes = []string{"T"} },
	} {
		info := edgeInfo
		info.acceptedTypes = append([]string(nil), edgeInfo.acceptedTypes...)
		mutate(&info)
		other := &buildOpts{edgeVarMeta: map[string]edgeVarInfo{"a": info}}
		if edgeProg.reusableFor(newRowBindPlan(rs, other, nil, nil)) {
			t.Fatalf("a different %s must not reuse the stored program", name)
		}
	}
	// The program owns its metadata: rewriting the build's list in place, as the
	// Apply-arm rebase does with path steps, does not reach it.
	chainSteps := []pathChainStep{{srcCol: 0, edgeCol: 1, dstCol: 2}}
	chain := &buildOpts{pathVarChain: map[string]pathChainInfo{"b": {steps: chainSteps, leadingCol: 0}}}
	chainProg := newRowBindPlan(rs, chain, nil, nil).program()
	chainSteps[0].edgeCol = 7
	if got := chainProg.vars[1].meta.chain.steps[0].edgeCol; got != 1 {
		t.Fatalf("program chain step edgeCol = %d after the build rewrote its list, want 1", got)
	}
	if chainProg.reusableFor(newRowBindPlan(rs, chain, nil, nil)) {
		t.Fatal("a rewritten path step must not reuse the stored program")
	}
	use := map[string]*nodeScalarUse{"a": {keys: map[string]struct{}{"k": {}}}}
	if stored.reusableFor(newRowBindPlan(rs, &buildOpts{}, nil, use)) {
		t.Fatal("a gated plan must not reuse an ungated program")
	}
	if stored.reusableFor(newRowBindPlan(newRowSchema(map[string]int{"a": 1, "b": 0}), &buildOpts{}, nil, nil)) {
		t.Fatal("a different column layout must not reuse the stored program")
	}
}
