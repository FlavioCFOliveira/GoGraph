package exec

import (
	"context"
	"testing"
	"time"
)

// slowPhaseOp is an operator whose work happens outside Next: initDelay in Init,
// hintDelay in rowCountHint. It models the morsel-parallel leaves, which walk
// their source and start their workers in Init and join them in rowCountHint.
type slowPhaseOp struct {
	initDelay, hintDelay time.Duration
}

func (o *slowPhaseOp) Init(context.Context) error { time.Sleep(o.initDelay); return nil }

func (o *slowPhaseOp) Next(*Row) (bool, error) { return false, nil }

func (o *slowPhaseOp) Close() error { return nil }

func (o *slowPhaseOp) rowCountHint() (int, bool) { time.Sleep(o.hintDelay); return 0, true }

// TestProfile_TimesInitAndRowCountHint is the regression gate for rmp #3379: the
// profiling wrapper must attribute to an operator the time spent in its Init and
// in its rowCountHint, not only in Next/FillChunk. Before the fix both calls were
// forwarded untimed, so a morsel-parallel leaf reported microseconds for a
// millisecond phase. time.Sleep guarantees a lower bound, so the assertions are
// deterministic.
func TestProfile_TimesInitAndRowCountHint(t *testing.T) {
	t.Parallel()
	const d = 5 * time.Millisecond
	for _, tc := range []struct {
		name string
		op   *slowPhaseOp
	}{
		{"Init", &slowPhaseOp{initDelay: d}},
		{"rowCountHint", &slowPhaseOp{hintDelay: d}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := NewProfiler().Wrap(tc.op)
			if err := w.Init(context.Background()); err != nil {
				t.Fatalf("Init: %v", err)
			}
			h, ok := w.(rowCountHinter)
			if !ok {
				t.Fatal("the wrapper hides rowCountHinter")
			}
			h.rowCountHint()
			var row Row
			if more, err := w.Next(&row); more || err != nil {
				t.Fatalf("Next = (%v, %v), want end of stream", more, err)
			}
			if got := PlanTree(w).Time; got < d {
				t.Errorf("profiled time = %v, want >= %v spent in %s", got, d, tc.name)
			}
		})
	}
}
