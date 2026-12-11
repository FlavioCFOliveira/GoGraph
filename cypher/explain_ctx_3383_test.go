package cypher_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestExplainLogicalAndTableCtx_HonourContext is the regression gate for rmp
// #3383: Engine.ExplainLogical and Engine.ExplainTable planned under
// context.Background(), so they could be neither cancelled nor bounded by a
// deadline. Their Ctx variants must return an error matching ctx.Err() and no
// plan when ctx is done — on a plan-cache miss and on a hit, for a read, a write
// and DDL, and when the context ends during planning — and with a live ctx must
// render exactly what the context-free methods render.
func TestExplainLogicalAndTableCtx_HonourContext(t *testing.T) {
	t.Parallel()
	g := lpg.New[string, float64](adjlist.Config{})
	eng := cypher.NewEngine(g)
	t.Cleanup(func() { _ = eng.Close() })
	if _, err := eng.RunInTx(context.Background(), "CREATE (:P {age: 1})-[:R]->(:P {age: 2})", nil); err != nil {
		t.Fatalf("seed: %v", err)
	}

	type explainFn struct {
		name  string
		plain func(string) (string, error)
		ctx   func(context.Context, string) (string, error)
	}
	fns := []explainFn{
		{
			"ExplainLogical",
			func(q string) (string, error) { return eng.ExplainLogical(q, nil) },
			func(ctx context.Context, q string) (string, error) { return eng.ExplainLogicalCtx(ctx, q, nil) },
		},
		{
			"ExplainTable",
			func(q string) (string, error) { return eng.ExplainTable(q, nil) },
			func(ctx context.Context, q string) (string, error) { return eng.ExplainTableCtx(ctx, q, nil) },
		},
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()

	for i, fn := range fns {
		// Distinct query texts per function so each one meets its own cache miss.
		read := "MATCH (a:P)-[:R]->(b:P) WHERE a.age < b.age RETURN b.age"
		write := "MATCH (a:P) SET a.age = a.age + 1"
		if i == 1 {
			read += " AS age"
			write = "MATCH (a:P) SET a.age = a.age + 2"
		}

		for _, tc := range []struct {
			name  string
			ctx   context.Context //nolint:containedctx // a table of contexts under test
			query string
			want  error
		}{
			{"cancelled read, cache miss", cancelled, read, context.Canceled},
			{"expired write, cache miss", expired, write, context.DeadlineExceeded},
			{"cancelled DDL", cancelled, "CREATE INDEX FOR (n:P) ON (n.age)", context.Canceled},
		} {
			if s, err := fn.ctx(tc.ctx, tc.query); !errors.Is(err, tc.want) || s != "" {
				t.Errorf("%s, %s: (%q, %v), want (\"\", %v)", fn.name, tc.name, s, err, tc.want)
			}
		}

		for _, q := range []string{read, write} {
			want, err := fn.plain(q)
			if err != nil {
				t.Fatalf("%s(%q): %v", fn.name, q, err)
			}
			got, err := fn.ctx(context.Background(), q)
			if err != nil || got != want {
				t.Errorf("%sCtx(live, %q) = (%q, %v), want (%q, nil)", fn.name, q, got, err, want)
			}
			if s, err := fn.ctx(cancelled, q); !errors.Is(err, context.Canceled) || s != "" {
				t.Errorf("%sCtx(cancelled, cache hit, %q) = (%q, %v), want (\"\", %v)", fn.name, q, s, err, context.Canceled)
			}
			// cancelAfterFirstErr (explain_ctx_3380_test.go) is live for the
			// entry check and cancelled afterwards, i.e. while planning.
			mid := &cancelAfterFirstErr{}
			if s, err := fn.ctx(mid, q); !errors.Is(err, context.Canceled) || s != "" {
				t.Errorf("%sCtx(cancelled during planning, %q) = (%q, %v), want (\"\", %v)", fn.name, q, s, err, context.Canceled)
			}
		}
	}
}
