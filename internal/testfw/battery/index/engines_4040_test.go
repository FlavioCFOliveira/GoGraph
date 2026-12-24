package index_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

// sharedSchema are statements that make and drop the same definitions: equal names with equal
// and with other shapes, and two constraints on one value.
var sharedSchema = []string{
	"CREATE INDEX ix IF NOT EXISTS FOR (n:D) ON (n.k)",
	"CREATE INDEX ix FOR (n:D) ON (n.k)",
	"CREATE INDEX ix FOR (n:D) ON (n.i)",
	"DROP INDEX ix IF EXISTS",
	"DROP INDEX ix",
	"CREATE CONSTRAINT c IF NOT EXISTS FOR (n:D) REQUIRE n.k IS UNIQUE",
	"CREATE CONSTRAINT c FOR (n:D) REQUIRE n.k IS UNIQUE",
	"CREATE CONSTRAINT c2 FOR (n:D) REQUIRE n.k IS UNIQUE",
	"DROP CONSTRAINT c IF EXISTS",
	"DROP CONSTRAINT c2 IF EXISTS",
}

// schemaRefusals are the texts of the errors a statement of sharedSchema may end with when
// another engine was faster.
var schemaRefusals = []string{
	"already", "no index by that name", "does not exist", "not found", "another transaction", "not in force", "invalid schema",
}

// enginesTest is a store with three engines, each with a catalogue of its own.
type enginesTest struct {
	t    *testing.T
	eng  [3]*cypher.Engine
	stop context.CancelFunc
	// mu is held shared by a schema statement and alone by a look, which so knows what is in force.
	mu            sync.RWMutex
	done, refused atomic.Int64
	violations    atomic.Int64
}

func (e *enginesTest) fail(err error) {
	e.t.Error(err)
	e.stop()
}

// write runs one transaction of up to three writes and ends it either way.
func (e *enginesTest) write(ctx context.Context, r *rand.Rand) error {
	tx, err := e.eng[r.IntN(3)].BeginTx(ctx)
	if err != nil {
		return err
	}
	for range 1 + r.IntN(3) {
		q := []string{
			"CREATE (:D {i:$i, k:$k})", "MATCH (n:D {i:$i}) SET n.k = $k", "MATCH (n:D {i:$i}) DETACH DELETE n",
			"MATCH (n:D {i:$i}) REMOVE n:D SET n:D", "MERGE (n:D {k:$k}) ON CREATE SET n.i = $i",
		}[r.IntN(5)]
		if _, err = lifeRun(tx.Exec).text(q, map[string]int64{"i": r.Int64N(40), "k": r.Int64N(60)}); err != nil {
			return errors.Join(fmt.Errorf("%s: %w", q, err), tx.Rollback())
		}
	}
	if r.IntN(2) == 0 {
		return tx.Rollback()
	}
	return tx.Commit()
}

// schema runs one schema statement through engine i.
func (e *enginesTest) schema(ctx context.Context, r *rand.Rand, i int) error {
	q := testfw.Pick(r, sharedSchema)
	e.mu.RLock()
	err := runTx(ctx, e.eng[i], q)
	e.mu.RUnlock()
	switch {
	case err == nil:
		e.done.Add(1)
	case errors.Is(err, exec.ErrConstraintViolation): // make room for the constraint
		e.violations.Add(1)
		return runTx(ctx, e.eng[i], "MATCH (n:D) DETACH DELETE n")
	case slices.ContainsFunc(schemaRefusals, func(s string) bool { return strings.Contains(err.Error(), s) }):
		e.refused.Add(1)
	default:
		return fmt.Errorf("%s: %w", q, err)
	}
	return nil
}

// look compares the engines' lists of definitions, and in one snapshot the values with the
// constraint in force and the reads by value with a scan.
func (e *enginesTest) look(ctx context.Context, r *rand.Rand) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	var defs [3]string
	for i, eng := range e.eng {
		a, err := rows(ctx, eng, "SHOW INDEXES")
		if err != nil {
			return err
		}
		b, err := rows(ctx, eng, "SHOW CONSTRAINTS")
		if err != nil {
			return err
		}
		defs[i] = strings.Join(append(a, b...), "\n")
	}
	if defs[0] != defs[1] || defs[0] != defs[2] {
		return fmt.Errorf("the engines list other definitions:\n%s", strings.Join(defs[:], "\n--\n"))
	}
	tx, err := e.eng[r.IntN(3)].BeginReadTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	run := lifeRun(func(q string, p map[string]expr.Value) (*cypher.Result, error) { return tx.Exec(q, p) })
	if strings.Contains(defs[0], "UNIQUE") {
		twice, err := run.text("MATCH (n:D) WHERE n.k IS NOT NULL WITH [n.k][0] AS k, count(*) AS c WHERE c > 1 RETURN k, c", nil)
		if err != nil {
			return err
		}
		if len(twice) > 0 {
			return fmt.Errorf("a UNIQUE constraint is in force, and values are held more than once: %v", twice)
		}
	}
	for range 4 {
		p := map[string]int64{"k": r.Int64N(60)}
		byValue, err := run.text("MATCH (n:D {k:$k}) RETURN n.i", p)
		if err != nil {
			return err
		}
		byScan, err := run.text("MATCH (n:D) WHERE [n.k][0] = $k RETURN n.i", p)
		if err != nil {
			return err
		}
		if !slices.Equal(byValue, byScan) {
			return fmt.Errorf("k = %d finds %v by value and %v by a scan", p["k"], byValue, byScan)
		}
	}
	return nil
}

// TestEnginesShareOneSchema_4040: three engines over one store create and drop the same indexes and
// constraints beside writers. Whatever the order, a write never fails for an index that is gone, a
// constraint in force holds, the engines list the same definitions, and a read by value finds
// what a scan finds. The close of the store checks the indexes against the records.
func TestEnginesShareOneSchema_4040(t *testing.T) {
	env := testfw.Begin(t)
	ctx, cancel := context.WithCancel(ctxFor(t))
	defer cancel()
	s := storetest.Open[string, float64](t, env)
	defer closeStore(ctx, t, s)
	e := &enginesTest{t: t, stop: cancel}
	for i := range e.eng {
		e.eng[i] = newEngine(t, env, s)
	}
	statements := testfw.AtLeast(env.Rand(), 40)
	over := make(chan struct{})
	var writers, others sync.WaitGroup
	for range 3 {
		r := env.Fork()
		writers.Go(func() {
			for {
				select {
				case <-over:
					return
				default:
				}
				if err := e.write(ctx, r); err != nil && !errors.Is(err, mvcc.ErrSerializationConflict) && !errors.Is(err, exec.ErrConstraintViolation) {
					e.fail(fmt.Errorf("a write: %w", err))
					return
				}
			}
		})
	}
	for i := range e.eng {
		r := env.Fork()
		others.Go(func() {
			for range statements {
				if err := e.schema(ctx, r, i); err != nil && !errors.Is(err, mvcc.ErrSerializationConflict) {
					e.fail(err)
					return
				}
				if r.IntN(4) != 0 {
					continue
				}
				if err := e.look(ctx, r); err != nil {
					e.fail(err)
					return
				}
			}
		})
	}
	others.Wait()
	close(over)
	writers.Wait()
	t.Logf("%d schema statements done, %d refused, %d refused by the data", e.done.Load(), e.refused.Load(), e.violations.Load())
	if !t.Failed() && e.done.Load() == 0 {
		t.Error("no schema statement succeeded")
	}
}
