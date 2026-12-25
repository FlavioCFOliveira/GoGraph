package cypher_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestRegexLimitOption pins the option, its error on a read and a write, and that the
// compilation counts for the memory of the statement.
func TestRegexLimitOption(t *testing.T) {
	testfw.Begin(t).Parallel()
	for name, tc := range map[string]struct {
		opts  cypher.EngineOptions
		words int // of five letters, one after the other
		want  error
	}{
		"default":           {cypher.EngineOptions{}, 3000, nil},
		"over the default":  {cypher.EngineOptions{}, 5000, cypher.ErrRegexTooLarge},
		"negative":          {cypher.EngineOptions{MaxRegexSize: -1}, 5000, cypher.ErrRegexTooLarge},
		"lower":             {cypher.EngineOptions{MaxRegexSize: 100}, 50, cypher.ErrRegexTooLarge},
		"within lower":      {cypher.EngineOptions{MaxRegexSize: 100}, 10, nil},
		"higher":            {cypher.EngineOptions{MaxRegexSize: 100_000}, 10_000, nil},
		"above the ceiling": {cypher.EngineOptions{MaxRegexSize: 1 << 40}, 50_000, cypher.ErrRegexTooLarge},
		"statement memory":  {cypher.EngineOptions{MaxStatementMemory: 4 << 20}, 3001, cypher.ErrStatementMemoryExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := cypher.NewEngineWithOptions(lpgtest.StringFloat64(t), tc.opts)
			params := map[string]expr.Value{"p": expr.StringValue("a+|" + strings.Repeat("abcde", tc.words))}
			for _, q := range []string{
				"RETURN 'aaaa' =~ $p AS x",
				"UNWIND ['aaaa'] AS s WITH s WHERE s =~ $p RETURN s AS x",
				"CREATE (:N {x: 'aaaa' =~ $p})",
				"RETURN EXISTS { UNWIND ['aaaa'] AS s WITH s WHERE s =~ $p RETURN s } AS x",
			} {
				if err := finishShape(e.RunInTx(t.Context(), q, params)); !errors.Is(err, tc.want) || (err == nil) != (tc.want == nil) {
					t.Errorf("%s: %v, want %v", q, err, tc.want)
				}
			}
		})
	}
}

// TestRegexMatchEndsAtTheDeadline pins that a match looks at the context of its
// statement. It took 4.5 s for 64 KiB, and in proportion for more.
func TestRegexMatchEndsAtTheDeadline(t *testing.T) {
	testfw.Begin(t)
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	params := map[string]expr.Value{
		"p": expr.StringValue(strings.Repeat("(?:a*b?)", 2000) + "c"),
		"s": expr.StringValue(strings.Repeat("a", 1<<20)),
		"w": expr.StringValue(strings.Repeat("a", 100)),
	}
	for name, q := range map[string]string{
		"one long subject":    "RETURN $s =~ $p AS x",
		"many short subjects": "RETURN size([i IN range(1, 1000000) WHERE $w =~ $p]) AS x",
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		start := time.Now()
		err := finishShape(e.Run(ctx, q, params))
		cancel()
		if took := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || took > 3*time.Second {
			t.Errorf("%s: %v after %v, want the deadline of 200 ms", name, err, took)
		}
	}
}
