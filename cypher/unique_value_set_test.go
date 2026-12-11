package cypher_test

// unique_value_set_test.go — UNIQUE enforcement through the engine once the
// value set grows past its first table (rmp #3359).
//
// The other UNIQUE tests hold a handful of values, which never leaves the
// pointer-free set's minimum table. This one holds hundreds, written by
// concurrent conflicting writers, then drained, so growth, tombstones, shrink
// and arena compaction all run under real enforcement.
//
// Layer: short. Race-clean.

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// uvsWrite runs one autocommit write with params and returns its error.
func uvsWrite(eng *cypher.Engine, q string, params map[string]expr.Value) error {
	res, err := eng.RunInTx(context.Background(), q, params)
	if err != nil {
		return err
	}
	for res.Next() {
	}
	rerr := res.Err()
	if cerr := res.Close(); cerr != nil && rerr == nil {
		rerr = cerr
	}
	return rerr
}

// uvsCount returns the integer in the single row of q.
func uvsCount(t *testing.T, eng *cypher.Engine, q string) int64 {
	t.Helper()
	res, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = res.Close() }()
	if !res.Next() {
		t.Fatalf("%s: no row (err %v)", q, res.Err())
	}
	n, ok := res.ValueAt(0).(expr.IntegerValue)
	if !ok {
		t.Fatalf("%s: %T is not an integer", q, res.ValueAt(0))
	}
	return int64(n)
}

func uvsKey(i int) map[string]expr.Value {
	return map[string]expr.Value{"k": expr.StringValue("user-" + strconv.Itoa(i) + "@example.com")}
}

func TestUniqueValueSet_GrowDrainUnderConcurrentWriters(t *testing.T) {
	t.Parallel()
	eng := newConstraintEngine(t, "U", "k")
	const values, writers = 300, 4

	// Every writer tries every value, each from a different starting point, so
	// every value is contested by all writers. Exactly one must win.
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	wins := make([][]bool, writers)
	for w := 0; w < writers; w++ {
		wins[w] = make([]bool, values)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < values; j++ {
				i := (j + w*values/writers) % values
				err := uvsWrite(eng, `CREATE (:U {k: $k})`, uvsKey(i))
				switch {
				case err == nil:
					wins[w][i] = true
				case !errors.Is(err, exec.ErrConstraintViolation):
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("a contested CREATE failed with a non-constraint error: %v", err)
	}
	for i := 0; i < values; i++ {
		n := 0
		for w := range wins {
			if wins[w][i] {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("value %d: %d writers won, want exactly 1", i, n)
		}
	}
	if got := uvsCount(t, eng, `MATCH (n:U) RETURN count(DISTINCT n.k)`); got != values {
		t.Fatalf("distinct values = %d, want %d", got, values)
	}

	// Drain all but two: the set shrinks and compacts. The survivors must still
	// be refused and the deleted values accepted again.
	if err := uvsWrite(eng, `MATCH (n:U) WHERE NOT n.k IN ['user-0@example.com', 'user-1@example.com'] DETACH DELETE n`, nil); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if left := uvsCount(t, eng, `MATCH (n:U) RETURN count(n)`); left != 2 {
		t.Fatalf("delete left %d nodes, want 2", left)
	}
	if err := uvsWrite(eng, `CREATE (:U {k: $k})`, uvsKey(1)); !errors.Is(err, exec.ErrConstraintViolation) {
		t.Fatalf("duplicate of a surviving value: err = %v, want a constraint violation", err)
	}
	if err := uvsWrite(eng, `CREATE (:U {k: $k})`, uvsKey(250)); err != nil {
		t.Fatalf("reinsert of a deleted value: %v", err)
	}

	// Update: SET to a taken value is refused; SET to a free value releases the
	// old one.
	err := uvsWrite(eng, `MATCH (n:U {k: 'user-1@example.com'}) SET n.k = 'user-250@example.com'`, nil)
	if !errors.Is(err, exec.ErrConstraintViolation) {
		t.Fatalf("SET to a taken value: err = %v, want a constraint violation", err)
	}
	if err := uvsWrite(eng, `MATCH (n:U {k: 'user-1@example.com'}) SET n.k = 'moved'`, nil); err != nil {
		t.Fatalf("SET to a free value: %v", err)
	}
	if err := uvsWrite(eng, `CREATE (:U {k: $k})`, uvsKey(1)); err != nil {
		t.Fatalf("value released by SET not reusable: %v", err)
	}

	// Rollback: a value created in a rolled-back transaction stays free.
	tx, err := eng.BeginTx(context.Background())
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.Exec(`CREATE (:U {k: 'rolled-back'})`, nil); err != nil {
		_ = tx.Rollback()
		t.Fatalf("Exec: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if err := uvsWrite(eng, `CREATE (:U {k: 'rolled-back'})`, nil); err != nil {
		t.Fatalf("value of a rolled-back CREATE not reusable: %v", err)
	}
}
