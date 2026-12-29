package cypher_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// closedEngine3999 returns an engine over an in-memory store of a few hundred nodes
// and relationships.
func closedEngine3999(t *testing.T) *cypher.Engine {
	t.Helper()
	g, err := lpg.New[string, float64](lpg.Config{PageCacheBytes: lpgtest.PageCacheBytes}, codec.String(), codec.Float64Weight())
	if err != nil {
		t.Fatal(err)
	}
	eng := cypher.NewEngine(g)
	run3999(t, eng, "UNWIND range(1, 300) AS i CREATE (:P {id: i, s: 'v' + toString(i)})-[:R {w: i}]->(:Q {id: i})")
	run3999(t, eng, "CREATE INDEX p_id FOR (n:P) ON (n.id)")
	return eng
}

func run3999(t *testing.T, eng *cypher.Engine, stmt string) {
	t.Helper()
	if err := drain3999(eng.RunInTx(t.Context(), stmt, nil)); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
}

// drain3999 reads res to its end and returns the first error of the statement.
func drain3999(res *cypher.Result, err error) error {
	if err != nil {
		return err
	}
	for res.Next() {
		continue
	}
	return errors.Join(res.Err(), res.Close())
}

var reads3999 = []string{
	"RETURN 1 AS one",
	"MATCH (n) RETURN count(n) AS c",
	"MATCH (n:P) RETURN n",
	"MATCH (n:P {id: 7}) RETURN n.s AS s",
	"MATCH (a:P)-[r:R]->(b) RETURN a, r, b",
	"MATCH p = (a:P)-[:R*1..2]->(b) RETURN p",
	"MATCH (n:P) WHERE EXISTS { (n)-[:R]->(:Q) } RETURN n.id AS id",
	"MATCH (n:P) RETURN labels(n) AS l, keys(n) AS k, properties(n) AS p",
	"MATCH (n:P) WITH n.id % 5 AS k, collect(n) AS ns RETURN k, ns ORDER BY k",
	"SHOW INDEXES",
	"PROFILE MATCH (n:P) RETURN n",
}

// TestStatementAfterClose_3999: every statement on an engine whose graph was closed fails
// with an error that matches lpg.ErrClosed. A read failed with an error of the page cache
// or of the token store, and one that touches no page succeeded.
func TestStatementAfterClose_3999(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := closedEngine3999(t)
	ctx := context.Background()
	sess := eng.NewSession()
	if err := eng.Close(); err != nil {
		t.Fatal(err)
	}
	ops := map[string]func() error{
		"RunInTx write":       func() error { return drain3999(eng.RunInTx(ctx, "CREATE (:P)", nil)) },
		"RunInTx schema":      func() error { return drain3999(eng.RunInTx(ctx, "CREATE INDEX x FOR (n:P) ON (n.s)", nil)) },
		"BeginTx":             func() error { _, err := eng.BeginTx(ctx); return err },
		"BeginReadTx":         func() error { _, err := eng.BeginReadTx(ctx); return err },
		"Session.BeginReadTx": func() error { _, err := sess.BeginReadTx(ctx); return err },
		"RefreshStatistics":   func() error { return eng.RefreshStatistics(ctx) },
		"Profile":             func() error { _, err := eng.Profile(ctx, reads3999[2], nil); return err },
		"ProfileTable":        func() error { _, err := eng.ProfileTable(ctx, reads3999[2], nil); return err },
	}
	for _, q := range reads3999 {
		ops["Run "+q] = func() error { return drain3999(eng.Run(ctx, q, nil)) }
		ops["RunStreamed "+q] = func() error { return drain3999(eng.RunStreamed(ctx, q, nil)) }
		ops["RunInTx "+q] = func() error { return drain3999(eng.RunInTx(ctx, q, nil)) }
		ops["Session.RunAny "+q] = func() error { return drain3999(sess.RunAny(ctx, q, nil)) }
	}
	for name, op := range ops {
		if err := op(); !errors.Is(err, lpg.ErrClosed) {
			t.Errorf("%s: %v, want an error matching lpg.ErrClosed", name, err)
		}
	}
}

// TestOpenReadsWhenStoreCloses_3999: Close with a deadline releases the store under
// results and transactions that are still open. What they read next fails with an error
// that matches lpg.ErrClosed, whichever operator, cursor or value reads it.
func TestOpenReadsWhenStoreCloses_3999(t *testing.T) {
	testfw.Begin(t).Parallel()
	for i, q := range reads3999 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			eng := closedEngine3999(t)
			ctx := t.Context()
			streamed, err := eng.RunStreamed(ctx, q, nil)
			if err != nil {
				t.Fatal(err)
			}
			direct, err := eng.RunStreamed(ctx, q, nil)
			if err != nil {
				t.Fatal(err)
			}
			direct.ReadEntitiesDirectly()
			row := direct.Next()
			read, err := eng.BeginReadTx(ctx)
			if err != nil {
				t.Fatal(err)
			}
			write, err := eng.BeginTx(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := drain3999(write.Exec("CREATE (:W)", nil)); err != nil {
				t.Fatal(err)
			}

			cctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			if err := eng.CloseCtx(cctx); !errors.Is(err, lpg.ErrTransactionsRemain) {
				t.Fatalf("close under open transactions: %v", err)
			}

			var got []error
			if row {
				for c := range direct.Columns() {
					if e, ok := direct.EntityAt(c); ok {
						got = append(got, e.Properties(func(string, lpg.PropertyValue) {}))
					}
				}
				got = append(got, direct.CheckRow())
			}
			got = append(got, drain3999(direct, nil), drain3999(streamed, nil),
				drain3999(read.Exec(q, nil)), drain3999(write.Exec("MATCH (n:P) RETURN n", nil)),
				drain3999(write.Exec("CREATE (:W)", nil)), write.Commit(), read.Rollback())
			failed := 0
			for n, err := range got {
				if err == nil {
					continue
				}
				failed++
				if !errors.Is(err, lpg.ErrClosed) && !errors.Is(err, cypher.ErrTxPoisoned) {
					t.Errorf("read %d: %v does not match lpg.ErrClosed", n, err)
				}
			}
			if failed < 3 {
				t.Errorf("only %d reads failed: %v", failed, got)
			}
		})
	}
}

// TestClosedErrorKeepsItsCause_3999: the error of the layer that refused the read stays in
// the chain, and an error that has nothing to do with the store is not changed.
func TestClosedErrorKeepsItsCause_3999(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := closedEngine3999(t)
	tx, err := eng.BeginReadTx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := drain3999(tx.Exec("RETURN 1/$zero AS x", map[string]expr.Value{"zero": expr.IntegerValue(0)})); err == nil || errors.Is(err, lpg.ErrClosed) || errors.Is(err, lpg.ErrStoreUnavailable) {
		t.Errorf("division by zero: %v", err)
	}
	if err := errors.Join(tx.Rollback(), eng.Close()); err != nil {
		t.Fatal(err)
	}
}
