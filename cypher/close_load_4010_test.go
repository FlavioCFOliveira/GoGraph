package cypher_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestStatementsWhileStoreCloses_4010: statements that run while CloseCtx gives up waiting
// end with an error that matches lpg.ErrClosed, and give no wrong row before; the read of an
// unmapped page killed the process.
func TestStatementsWhileStoreCloses_4010(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	for range testfw.AtLeast(env.Rand(), 5) {
		eng := closedEngine3999(t)
		ctx := context.Background()
		var wg sync.WaitGroup
		var done atomic.Int64
		run := func(name string, op func() error) {
			wg.Go(func() {
				for {
					err := op()
					done.Add(1)
					if err == nil || errors.Is(err, mvcc.ErrSerializationConflict) {
						continue
					}
					if !errors.Is(err, lpg.ErrClosed) {
						t.Errorf("%s: %v does not match lpg.ErrClosed", name, err)
					}
					return
				}
			})
		}
		for i, q := range reads3999[1:] {
			if i%2 == 0 {
				run(q, func() error { return drain3999(eng.Run(ctx, q, nil)) })
			} else {
				run("streamed "+q, func() error { return drain3999(eng.RunStreamed(ctx, q, nil)) })
			}
		}
		run("join", func() error {
			res, err := eng.Run(ctx, "MATCH (a:P)-[r:R]->(b:Q) RETURN a.id AS a, a.s AS s, r.w AS w, b.id AS b", nil)
			if err != nil {
				return err
			}
			for res.Next() {
				a := res.ValueAt(0)
				if res.ValueAt(1) != expr.StringValue(fmt.Sprintf("v%v", a)) || res.ValueAt(2) != a || res.ValueAt(3) != a {
					return errors.Join(fmt.Errorf("row %v, %v, %v, %v", a, res.ValueAt(1), res.ValueAt(2), res.ValueAt(3)), res.Close())
				}
			}
			return errors.Join(res.Err(), res.Close())
		})
		run("write", func() error {
			return drain3999(eng.RunInTx(ctx, "MATCH (n:Q {id: 5}) SET n.x = coalesce(n.x, 0) + 1", nil))
		})
		held, err := eng.BeginReadTx(ctx) // keeps Close waiting until its context ends
		if err != nil {
			t.Fatal(err)
		}
		for done.Load() < 30 {
			time.Sleep(time.Millisecond)
		}
		cctx, cancel := context.WithTimeout(ctx, time.Duration(env.Rand().IntN(6))*time.Millisecond)
		if err := eng.CloseCtx(cctx); !errors.Is(err, lpg.ErrTransactionsRemain) {
			t.Errorf("close under load: %v", err)
		}
		cancel()
		wg.Wait()
		if err := held.Rollback(); err != nil && !errors.Is(err, cypher.ErrTxFinished) {
			t.Error(err)
		}
	}
}
