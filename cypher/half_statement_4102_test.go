package cypher_test

// Test of rmp #4102 for Cypher: a statement is many writes of the storage transaction. One
// that fails between two of them inside an explicit transaction must not leave the first of
// them to a commit, whether or not the caller handled the error.
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// limitCtx4102 is a context that ends when it has been looked at n times, by Err or Done.
type limitCtx4102 struct {
	context.Context //nolint:containedctx // it is a context
	mu              sync.Mutex
	left            int
	done            chan struct{}
}

func (c *limitCtx4102) look() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.left > 0:
		c.left--
		return false
	case c.left == 0:
		c.left = -1
		close(c.done)
	}
	return true
}

func (c *limitCtx4102) Done() <-chan struct{} { c.look(); return c.done }

func (c *limitCtx4102) Err() error {
	if c.look() {
		return context.Canceled
	}
	return nil
}

// graphState4102 is every node and every relationship with its properties.
func graphState4102(t *testing.T, eng *cypher.Engine) string {
	t.Helper()
	var out []string
	for _, q := range []string{
		"MATCH (n) RETURN labels(n) AS a, properties(n) AS b, 0 AS c, 0 AS d",
		"MATCH (x)-[r]->(y) RETURN type(r) AS a, properties(r) AS b, x.k AS c, y.k AS d",
	} {
		res, err := eng.Run(t.Context(), q, nil)
		if err != nil {
			t.Fatal(err)
		}
		for res.Next() {
			r := res.Record()
			out = append(out, fmt.Sprint(r["a"], r["b"], r["c"], r["d"]))
		}
		if err := errors.Join(res.Err(), res.Close()); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

// TestInterruptedStatementNeverCommitsAPart_4102 interrupts a statement of each write
// operator at points where the engine looks at its context, ignores the error and commits.
func TestInterruptedStatementNeverCommitsAPart_4102(t *testing.T) {
	testfw.Begin(t)
	for _, q := range []string{
		"CREATE (:N {k: 10})-[:R {w: 1}]->(:N {k: 11})-[:R]->(:N {k: 12})",
		"UNWIND range(20, 23) AS i CREATE (:N {k: i})",
		"MERGE (a:N {k: 30}) ON CREATE SET a.x = 1, a:M ON MATCH SET a.x = 2",
		"MATCH (a:N {k: 1}), (b:N {k: 3}) MERGE (a)-[r:S]->(b) ON CREATE SET r.w = 1, a.x = 5",
		"MERGE (:P {k: 40})-[:R]->(:P {k: 41})",
		"MATCH (n:N) SET n.x = n.k, n:M",
		"MATCH (n:N) SET n += {x: 1, y: 2}",
		"MATCH (n:N) SET n = {k: n.k, z: 1}",
		"MATCH ()-[r:R]->() SET r.w = 9",
		"MATCH (n:N) REMOVE n.p, n:N",
		"MATCH ()-[r:R]->() DELETE r",
		"MATCH (n:N) DETACH DELETE n",
		"MATCH (n:N) WITH collect(n) AS ns FOREACH (n IN ns | SET n.x = 1 CREATE (:Q {k: n.k}))",
		"MATCH (n:N) CALL { WITH n CREATE (:C {k: n.k}) SET n.x = 1 RETURN 1 AS one } RETURN count(*)",
	} {
		t.Run(q, func(t *testing.T) {
			testfw.Begin(t)
			eng, _ := storelessEngineWithGraph(t)
			if err := runWrite(t, eng, "CREATE (a:N {k: 1, p: 1})-[:R {w: 1}]->(b:N {k: 2, p: 1})-[:R {w: 1}]->(c:N {k: 3, p: 1}), (a)-[:R {w: 1}]->(c)"); err != nil {
				t.Fatal(err)
			}
			before := graphState4102(t, eng)
			poisoned := 0
			for n := 0; ; n += 1 + n/8 {
				ctx := &limitCtx4102{Context: t.Context(), left: n, done: make(chan struct{})}
				tx, err := eng.BeginTx(ctx)
				if err != nil {
					continue
				}
				_, xerr := tx.Exec(q, nil)
				cerr := tx.Commit()
				after := graphState4102(t, eng)
				if xerr == nil {
					if cerr != nil || after == before {
						t.Fatalf("interruption %d: the statement succeeded, the commit gives %v, changed: %t", n, cerr, after != before)
					}
					break
				}
				if !errors.Is(xerr, context.Canceled) {
					t.Fatalf("interruption %d: %v, want context.Canceled", n, xerr)
				}
				if errors.Is(cerr, cypher.ErrTxPoisoned) {
					poisoned++
				}
				if after != before {
					t.Fatalf("interruption %d (%v), commit %v: the store has\n%s\nwant\n%s", n, xerr, cerr, after, before)
				}
			}
			if poisoned == 0 {
				t.Error("no interruption stopped the statement after it began")
			}
		})
	}
}
