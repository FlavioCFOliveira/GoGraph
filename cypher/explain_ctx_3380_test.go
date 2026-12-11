package cypher_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// cancelAfterFirstErr is a context that reports itself live on its first Err call
// and cancelled on every later one. It lets a test cancel ExplainCtx after its
// entry check, i.e. during planning, without racing a goroutine against it. It
// has no deadline, no values and a nil Done channel, as context.Background does.
type cancelAfterFirstErr struct {
	calls atomic.Int32
}

func (*cancelAfterFirstErr) Deadline() (time.Time, bool) { return time.Time{}, false }

func (*cancelAfterFirstErr) Done() <-chan struct{} { return nil }

func (*cancelAfterFirstErr) Value(any) any { return nil }

func (c *cancelAfterFirstErr) Err() error {
	if c.calls.Add(1) == 1 {
		return nil
	}
	return context.Canceled
}

// TestExplainCtx_HonoursContext is the regression gate for rmp #3380
// (portalbase-results.md P10): Engine.Explain planned under
// context.Background(), so an EXPLAIN could be neither cancelled nor bounded by a
// deadline. ExplainCtx must return an error matching ctx.Err() and no plan when
// ctx is done, on a plan-cache miss and on a hit, for a read and for a write; and
// with a live ctx it must render exactly what Explain renders.
func TestExplainCtx_HonoursContext(t *testing.T) {
	t.Parallel()
	g := lpg.New[string, float64](adjlist.Config{})
	eng := cypher.NewEngine(g)
	t.Cleanup(func() { _ = eng.Close() })
	if _, err := eng.RunInTx(context.Background(), "CREATE (:P {age: 1})-[:R]->(:P {age: 2})", nil); err != nil {
		t.Fatalf("seed: %v", err)
	}
	const (
		read  = "MATCH (a:P)-[:R]->(b:P) WHERE a.age < b.age RETURN b.age"
		write = "MATCH (a:P) SET a.age = a.age + 1"
	)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()

	// Cache-miss arms run first, on queries nothing has planned yet.
	for _, tc := range []struct {
		name    string
		expired bool // the expired-deadline context; otherwise the cancelled one
		query   string
		want    error
	}{
		{"cancelled read, cache miss", false, read, context.Canceled},
		{"expired write, cache miss", true, write, context.DeadlineExceeded},
		{"cancelled DDL", false, "CREATE INDEX FOR (n:P) ON (n.age)", context.Canceled},
	} {
		ctx := cancelled
		if tc.expired {
			ctx = expired
		}
		s, err := eng.ExplainCtx(ctx, tc.query, nil)
		if !errors.Is(err, tc.want) || s != "" {
			t.Errorf("%s: ExplainCtx = (%q, %v), want (\"\", %v)", tc.name, s, err, tc.want)
		}
	}

	for _, q := range []string{read, write} {
		want, err := eng.Explain(q, nil)
		if err != nil {
			t.Fatalf("Explain(%q): %v", q, err)
		}
		got, err := eng.ExplainCtx(context.Background(), q, nil)
		if err != nil || got != want {
			t.Errorf("ExplainCtx(live, %q) = (%q, %v), want Explain's (%q, nil)", q, got, err, want)
		}

		// Cache hit: the plan is cached now, so cancellation must still be observed.
		if s, err := eng.ExplainCtx(cancelled, q, nil); !errors.Is(err, context.Canceled) || s != "" {
			t.Errorf("cancelled, cache hit, %q: ExplainCtx = (%q, %v), want (\"\", %v)",
				q, s, err, context.Canceled)
		}
		// Cancelled after the entry check, i.e. while planning.
		mid := &cancelAfterFirstErr{}
		if s, err := eng.ExplainCtx(mid, q, nil); !errors.Is(err, context.Canceled) || s != "" {
			t.Errorf("cancelled during planning, %q: ExplainCtx = (%q, %v), want (\"\", %v)",
				q, s, err, context.Canceled)
		}
	}
}
