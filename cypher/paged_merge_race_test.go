package cypher_test

// paged_merge_race_test.go — rmp #3483: the concurrency guarantees of
// merge_race_test.go and of the UNIQUE constraint, proved on the paged engine
// (store.OpenPaged), with a seeded fsync latency so that commits overlap the
// way they do on a real device (internal/synclatency, rmp #3022).
//
//   - With a UNIQUE constraint, concurrent MERGE of one key leaves exactly one
//     node and every caller succeeds.
//   - Serial MERGE of one key leaves exactly one node.
//   - Concurrent CREATE of one key under a UNIQUE constraint commits exactly
//     one create; every other caller is refused with a constraint violation.
//
// Layer: short. Race-clean.

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// pagedRaceGoroutines is the fan-out of every concurrent arm: enough callers
// for their commits to overlap under the injected fsync latency.
const pagedRaceGoroutines = 8

// openPagedRaceEngine opens a durable paged store (fsync on, seeded latency)
// in a test directory and returns an engine over it, with a UNIQUE constraint
// on :Person(name) when unique is set.
func openPagedRaceEngine(t *testing.T, unique bool) *cypher.Engine {
	t.Helper()
	o, err := store.OpenPaged(filepath.Join(t.TempDir(), "db"),
		store.Options[string, float64]{Codec: txn.NewStringCodec()},
		&paged.Options{SyncLatency: synclatency.ForTest(t)})
	if err != nil {
		t.Fatalf("open paged store: %v", err)
	}
	t.Cleanup(func() {
		if err := o.CloseCtx(context.Background()); err != nil {
			t.Errorf("close paged store: %v", err)
		}
		lpgtest.ForgetCleanups(t)
	})
	eng := cypher.NewEngineWithOpened(o)
	if unique {
		pagedRaceExec(t, eng, `CREATE CONSTRAINT person_name FOR (p:Person) REQUIRE p.name IS UNIQUE`)
	}
	return eng
}

// pagedRaceExec runs q in its own transaction and fails t on any error.
func pagedRaceExec(t *testing.T, eng *cypher.Engine, q string) {
	t.Helper()
	if err := pagedRaceRun(eng, q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// pagedRaceRun runs q in its own transaction, drains it and closes it.
func pagedRaceRun(eng *cypher.Engine, q string) error {
	res, err := eng.RunInTxAny(context.Background(), q, nil)
	if err != nil {
		return err
	}
	for res.Next() {
	}
	return errors.Join(res.Err(), res.Close())
}

// pagedRaceFanOut runs q from pagedRaceGoroutines goroutines released together
// and returns each caller's error.
func pagedRaceFanOut(eng *cypher.Engine, q string) []error {
	errs := make([]error, pagedRaceGoroutines)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range errs {
		wg.Go(func() {
			<-start
			errs[i] = pagedRaceRun(eng, q)
		})
	}
	close(start)
	wg.Wait()
	return errs
}

// pagedRaceBobCount returns how many :Person {name: 'Bob'} nodes exist.
func pagedRaceBobCount(t *testing.T, eng *cypher.Engine) string {
	t.Helper()
	rows, _ := pagedFilterRows(t, eng, `MATCH (n:Person {name: 'Bob'}) RETURN count(*)`, nil)
	if len(rows) != 1 {
		t.Fatalf("count returned %d rows, want 1", len(rows))
	}
	return rows[0]
}

func TestPagedMerge_ConcurrentSameKey_Unique_3483(t *testing.T) {
	t.Parallel()
	eng := openPagedRaceEngine(t, true)
	for i, err := range pagedRaceFanOut(eng, `MERGE (n:Person {name: 'Bob'})`) {
		if err != nil {
			t.Errorf("MERGE caller %d: %v; under a UNIQUE constraint the losers must match the winner's node", i, err)
		}
	}
	if got := pagedRaceBobCount(t, eng); got != "1" {
		t.Errorf("after %d concurrent MERGE under a UNIQUE constraint: count = %s, want 1", pagedRaceGoroutines, got)
	}
}

func TestPagedMerge_SerialSameKey_3483(t *testing.T) {
	t.Parallel()
	eng := openPagedRaceEngine(t, false)
	for range pagedRaceGoroutines {
		pagedRaceExec(t, eng, `MERGE (n:Person {name: 'Bob'})`)
	}
	if got := pagedRaceBobCount(t, eng); got != "1" {
		t.Errorf("after %d serial MERGE: count = %s, want 1", pagedRaceGoroutines, got)
	}
}

func TestPagedUnique_ConcurrentCreate_3483(t *testing.T) {
	t.Parallel()
	eng := openPagedRaceEngine(t, true)
	committed := 0
	for i, err := range pagedRaceFanOut(eng, `CREATE (:Person {name: 'Bob'})`) {
		switch {
		case err == nil:
			committed++
		case !errors.Is(err, exec.ErrConstraintViolation):
			t.Errorf("CREATE caller %d: %v; want nil or exec.ErrConstraintViolation", i, err)
		}
	}
	if committed != 1 {
		t.Errorf("%d of %d conflicting CREATEs committed, want exactly 1", committed, pagedRaceGoroutines)
	}
	if got := pagedRaceBobCount(t, eng); got != "1" {
		t.Errorf("after %d conflicting CREATEs: count = %s, want 1", pagedRaceGoroutines, got)
	}
}
