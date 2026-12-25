package cypher_test

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// planSurfaces is every way to ask for the plan of a statement. Each returns the text it
// was given, or the one a driver prints of the plan it gets.
var planSurfaces = []struct {
	name string
	text func(ctx context.Context, e *cypher.Engine, q string) (string, error)
}{
	{"Explain", func(ctx context.Context, e *cypher.Engine, q string) (string, error) {
		return e.ExplainCtx(ctx, q, nil)
	}},
	{"ExplainLogical", func(ctx context.Context, e *cypher.Engine, q string) (string, error) {
		return e.ExplainLogicalCtx(ctx, q, nil)
	}},
	{"ExplainTable", func(ctx context.Context, e *cypher.Engine, q string) (string, error) {
		return e.ExplainTableCtx(ctx, q, nil)
	}},
	{"Profile", func(ctx context.Context, e *cypher.Engine, q string) (string, error) { return e.Profile(ctx, q, nil) }},
	{"ProfileTable", func(ctx context.Context, e *cypher.Engine, q string) (string, error) {
		return e.ProfileTable(ctx, q, nil)
	}},
	{"EXPLAIN", func(ctx context.Context, e *cypher.Engine, q string) (string, error) {
		res, err := e.RunInTx(ctx, "EXPLAIN "+q, nil)
		if err != nil {
			return "", err
		}
		text := exec.RenderPlanNode(res.Plan())
		return text, finishShape(res, nil)
	}},
}

// TestPlanTextIsLinear renders the plan of long statements in every way: twice the
// statement gives at most some twice the text.
func TestPlanTextIsLinear(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	g := lpgtest.StringFloat64(t)
	e := cypher.NewEngineWithOptions(g, cypher.EngineOptions{MemoryBudget: -1})
	r := env.Rand()
	others := testfw.AtLeast(r, 1)
	shapes := make([]statementShape, 0, 3+others)
	shapes = append(shapes, shapeNamed("path parts"), shapeNamed("delete items"), shapeNamed("named hops"))
	for range others {
		shapes = append(shapes, statementShapes[r.IntN(len(statementShapes))])
	}
	compared := 0
	for _, s := range shapes {
		n := 1
		for len(s.text(n)) < 3000 && n < 1000 {
			n *= 2
		}
		if s.most > 0 && 2*n > s.most {
			continue
		}
		for _, surface := range planSurfaces {
			once, err := surface.text(t.Context(), e, s.text(n))
			if err != nil {
				continue // it is an error, or needs a statement before it
			}
			twice, err := surface.text(t.Context(), e, s.text(2*n))
			if err != nil {
				continue
			}
			compared++
			// A short plan still gets wider: 64 KiB is more than its first 100 levels take.
			if len(twice) > len(once)*23/10+64<<10 {
				t.Errorf("%s of %s: %d bytes for %d parts, %d for twice as many", surface.name, s.name, len(once), n, len(twice))
			}
		}
	}
	if compared < 2*len(planSurfaces) {
		t.Errorf("only %d plans were compared", compared)
	}
}

// TestPlanTextMemory pins what the two logical renderings hold for the statement of the
// report, 24.6 KB of MATCH (),(),…, its compilation included: 742 MB before.
func TestPlanTextMemory(t *testing.T) {
	testfw.Begin(t)
	if !cypher.InOwnProcess(t, cypher.ExactLiveHeap) {
		return
	}
	g := lpgtest.StringFloat64(t)
	e := cypher.NewEngineWithOptions(g, cypher.EngineOptions{MemoryBudget: -1})
	for _, surface := range planSurfaces[1:3] {
		for _, n := range []int{8192, 16_384} {
			q := shapeNamed("path parts").text(n)
			var text string
			var err error
			var garbage uint64
			held := cypher.LiveHeapDuring(func() {
				garbage = allocatedBy(func() { text, err = surface.text(t.Context(), e, q) })
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%s of %d parts: %d bytes of text, %d MiB held, %d MiB allocated", surface.name, n, len(text), held>>20, garbage>>20)
			if most := int64(n) * (30 << 20) / 8192; held > most {
				t.Errorf("%s of %d parts holds %d MiB, want at most %d", surface.name, n, held>>20, most>>20)
			}
			if most := uint64(n) * (120 << 20) / 8192; garbage > most {
				t.Errorf("%s of %d parts allocates %d MiB, want at most %d", surface.name, n, garbage>>20, most>>20)
			}
		}
	}
}

// TestPlanTextIsCharged pins that a plan whose text is over the limit of a statement, or
// does not fit in the pool, is refused in every way that returns a text.
func TestPlanTextIsCharged(t *testing.T) {
	testfw.Begin(t).Parallel()
	g := lpgtest.StringFloat64(t)
	q := shapeNamed("delete items").text(1000) // below the length whose parse is counted
	for name, tc := range map[string]struct {
		opts cypher.EngineOptions
		want error
	}{
		"statement limit": {cypher.EngineOptions{MaxStatementMemory: 8 << 10}, cypher.ErrStatementMemoryExceeded},
		"pool":            {cypher.EngineOptions{MemoryBudget: 8 << 10}, cypher.ErrMemoryPoolExhausted},
		"room":            {cypher.EngineOptions{MaxStatementMemory: 1 << 30}, nil},
	} {
		e := cypher.NewEngineWithOptions(g, tc.opts)
		for _, surface := range planSurfaces[:3] {
			text, err := surface.text(t.Context(), e, q)
			if !errors.Is(err, tc.want) || (err == nil) != (text != "") {
				t.Errorf("%s with a small %s: %d bytes and %v, want %v", surface.name, name, len(text), err, tc.want)
			}
		}
	}
}
