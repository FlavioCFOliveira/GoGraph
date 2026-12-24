package cypher_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestCommittedStatementReportsNoError ends the context of an autocommit statement
// after its commit, while the commit waits for an earlier one to become visible. The
// statement must report success: a caller that saw an error would run it again
// (rmp #4002). A commit timestamp taken from the clock stands for the earlier commit.
func TestCommittedStatementReportsNoError(t *testing.T) {
	for _, tc := range []struct{ name, stmt, check, want string }{
		{"write", `MATCH (c:C) SET c.n = c.n + 1`, `MATCH (c:C) RETURN c.n AS v`, "2"},
		{"write with rows", `MATCH (c:C) SET c.n = c.n + 1 RETURN c.n AS v`, `MATCH (c:C) RETURN c.n AS v`, "2"},
		{"drop index", `DROP INDEX ix`, `SHOW INDEXES YIELD name AS v`, ""},
		{"drop constraint", `DROP CONSTRAINT k`, `SHOW CONSTRAINTS YIELD name AS v`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			g := lpgtest.New[string, float64](t, lpg.Config{}, codec.String(), codec.Float64Weight())
			e := cypher.NewEngine(g)
			run := func(ctx context.Context, q string) (string, error) {
				f := e.RunInTxAny
				if q == tc.check {
					f = e.RunAny
				}
				res, err := f(ctx, q, nil)
				if err != nil {
					return "", err
				}
				var v string
				for res.Next() {
					if r := res.Record(); r["v"] != nil {
						v = fmt.Sprint(r["v"])
					}
				}
				return v, errors.Join(res.Err(), res.Close())
			}
			setup := []string{`CREATE (:C {n: 1})`}
			switch tc.name {
			case "drop index":
				setup = append(setup, `CREATE INDEX ix FOR (c:C) ON (c.n)`)
			case "drop constraint":
				setup = append(setup, `CREATE CONSTRAINT k FOR (c:C) REQUIRE c.n IS UNIQUE`)
			}
			for _, q := range setup {
				if _, err := run(t.Context(), q); err != nil {
					t.Fatal(err)
				}
			}
			pg, ok := g.Backend().(*paged.Graph[string, float64])
			if !ok {
				t.Fatal("not a paged graph")
			}
			clock := pg.Components().Clock
			held := clock.NextCommitTS()
			release := sync.OnceFunc(func() { clock.AbandonCommitTS(held) })
			defer release()
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { _, err := run(ctx, tc.stmt); done <- err }()
			for clock.AwaitingVisible() == 0 { // until the statement has committed and waits
				select {
				case err := <-done:
					t.Fatalf("the statement ended before it waited: %v", err)
				default:
					runtime.Gosched()
				}
			}
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("a committed statement returned %v", err)
				}
			case <-time.After(20 * time.Millisecond): // it waits for the earlier commit, as it should
				release()
				if err := <-done; err != nil {
					t.Errorf("a committed statement returned %v", err)
				}
			}
			release()
			if v, err := run(t.Context(), tc.check); err != nil || v != tc.want {
				t.Errorf("after the statement: %q, %v, want %q", v, err, tc.want)
			}
		})
	}
}
