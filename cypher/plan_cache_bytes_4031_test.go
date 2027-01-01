package cypher_test

import (
	"runtime"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestPlanCacheEntryBytes measures what the plan cache keeps of every shape of long
// statement, run twice, against what it counts for it.
func TestPlanCacheEntryBytes(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	if !cypher.InOwnProcess(t) {
		return
	}
	live := func() int64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	g := lpgtest.StringFloat64(t)
	r := env.Rand()
	first, every := r.IntN(4), 4
	if testfw.Layer() == testfw.Nightly {
		first, every = 0, 1
	}
	for i := first; i < len(statementShapes); i += every {
		s := statementShapes[i]
		for _, bytes := range []int{3000, 12_000} {
			n := 1
			for len(s.text(n)) < bytes && n < 1000 {
				n *= 2
			}
			if s.most > 0 {
				n = min(n, s.most)
			}
			q := s.text(n)
			run := func() *cypher.Engine {
				e := cypher.NewEngine(g)
				// A run adds what the plan remembers of it; the texts that are errors, or
				// that write, stop before.
				_ = finishShape(e.Run(t.Context(), q, nil))
				_ = finishShape(e.Run(t.Context(), q, nil))
				return e
			}
			run() // what the process keeps
			before := live()
			e := run()
			held := live() - before
			counted := cypher.PlanCacheBytes(e)
			runtime.KeepAlive(e)
			// Less what an engine takes without the plan. A part of the cache takes its memory with its
			// first entry, so this one keeps a small plan.
			before = live()
			other := cypher.NewEngine(g)
			_ = finishShape(other.Run(t.Context(), "RETURN 1", nil))
			held -= live() - before
			runtime.KeepAlive(other)
			t.Logf("%s ×%d: %d bytes of text, held %d, counted %d", s.name, n, len(q), held, counted)
			if counted > 2*int64(len(q)) && held > counted { // a long text that compiled
				t.Errorf("%s ×%d: the cache keeps %d bytes and counts %d", s.name, n, held, counted)
			}
		}
	}
}
