package cypher_test

// constraint_ddl_serialisation_test.go — regression coverage for #1341
// (CREATE CONSTRAINT validate→register TOCTOU and non-durable registration
// divergence).
//
// (a) TOCTOU: runCreateConstraint used to scan → validate → register → seed
// with no writer exclusion, so a duplicate committed by a concurrent writer
// between scanLabelProperty and SeedUniqueValues left a UNIQUE constraint
// active over already-violating data, with the duplicate absent from the
// value-set and therefore never detected. The fix runs the whole sequence
// under the writer serialisation (the store's single-writer transaction for a
// WAL-backed engine, Engine.writeMu for a store-less one), so the concurrent
// duplicate either commits before the validation scan (CREATE CONSTRAINT is
// rejected) or is itself rejected by the enforced constraint.
//
// (b) Non-durable divergence (a failed WAL append of the constraint op): the
// old engine's in-memory unwind test was deleted with that engine (rmp #3532);
// on the paged store the constraint is created inside one durable transaction.
//
// Layer: the two ConcurrentDuplicate stress tests are soak-gated (#1460).
// goleak-clean (engines and stores are local and closed).

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

// csCountProp returns the number of :T nodes whose prop equals "dup".
// It projects the property and counts client-side so the function remains
// correct regardless of which plan (NodeByIndexSeek or NodeByLabelScan)
// the engine selects — the equality-seek path is separately exercised in
// constraint_index_seek_test.go (task #1407).
func csCountProp(t *testing.T, eng *cypher.Engine, prop string) int {
	t.Helper()
	q := fmt.Sprintf(`MATCH (n:T) RETURN n.%s AS v`, prop)
	res, err := eng.RunAny(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("count query: %v", err)
	}
	defer func() {
		if cerr := res.Close(); cerr != nil {
			t.Errorf("count query Close: %v", cerr)
		}
	}()
	n := 0
	for res.Next() {
		if v, ok := res.Record()["v"].(expr.StringValue); ok && string(v) == "dup" {
			n++
		}
	}
	if rerr := res.Err(); rerr != nil {
		t.Fatalf("count query drain: %v", rerr)
	}
	return n
}

// runCreateConstraintTOCTOU races a duplicate-committing writer against
// CREATE CONSTRAINT for iters rounds and asserts the #1341 (a) invariant on
// every round: when the constraint ends up active, exactly one node carries
// the duplicated value (the racing duplicate was either observed by the
// validation scan — rejecting the CREATE — or rejected by the enforced
// constraint). Before the fix the writer could commit inside the
// scan→register→seed window, leaving the constraint active over two
// duplicates that the value-set never saw.
//
// bulkSeed is the number of filler :T nodes created before the race loop.
// A larger bulkSeed widens the validation scan (O(N) over the label) so the
// pre-fix race window is wide enough to hit reliably. The correctness
// invariant is timing-independent so smaller values still prove correctness;
// they are used under testing.Short to keep CI runtime bounded.
func runCreateConstraintTOCTOU(t *testing.T, eng *cypher.Engine, iters, bulkSeed int) {
	t.Helper()
	seedQ := fmt.Sprintf(`UNWIND range(1, %d) AS x CREATE (:T {filler: x})`, bulkSeed)
	if err := cdRunOne(t, eng, seedQ); err != nil {
		t.Fatalf("bulk seed: %v", err)
	}
	for i := 0; i < iters; i++ {
		prop := fmt.Sprintf("p%d", i)
		seed := fmt.Sprintf(`CREATE (:T {%s: 'dup'})`, prop)
		if err := cdRunOne(t, eng, seed); err != nil {
			t.Fatalf("iter %d: seed: %v", i, err)
		}

		// Race a second, duplicate-value writer against CREATE CONSTRAINT.
		// The deterministic stagger sprays the writer's commit across the
		// DDL's scan→register→seed window over the iterations.
		var wg sync.WaitGroup
		var dupErr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(i%8) * 150 * time.Microsecond)
			dupErr = cdRunOne(t, eng, seed)
		}()
		createErr := cdRunOne(t, eng,
			fmt.Sprintf(`CREATE CONSTRAINT u%d ON (n:T) ASSERT n.%s IS UNIQUE`, i, prop))
		wg.Wait()

		if createErr != nil {
			// The duplicate landed before the validation scan: CREATE
			// CONSTRAINT must reject cleanly with a constraint violation.
			if !errors.Is(createErr, exec.ErrConstraintViolation) {
				t.Fatalf("iter %d: CREATE CONSTRAINT failed with %v; want a clean exec.ErrConstraintViolation rejection", i, createErr)
			}
			continue
		}
		// The constraint is active: the graph must hold exactly ONE node with
		// the constrained value. Two nodes means the racing duplicate slipped
		// through the scan→seed window — a UNIQUE constraint enforced over
		// already-violating data (the #1341 (a) corruption).
		if n := csCountProp(t, eng, prop); n != 1 {
			t.Fatalf("iter %d: UNIQUE constraint is active over %d nodes with the same value (writer err: %v); validate→register→seed raced a concurrent writer", i, n, dupErr)
		}
	}
}

// TestCreateConstraint_ConcurrentDuplicate_InMemory is the #1341 (a) gate on
// a store-less engine: the writer serialisation is Engine.writeMu.
//
// The full 80-iteration run widens the scan window via a 4 000-node bulk seed
// to reliably expose the TOCTOU window on slow hardware. Under testing.Short
// (e.g. make smoke, or CI with -short) the seed is reduced to 200 nodes and
// only 10 iterations are executed — enough to exercise the correctness
// invariant without saturating a 2-CPU GitHub runner under the race detector.
func TestCreateConstraint_ConcurrentDuplicate_InMemory(t *testing.T) {
	testlayers.RequireSoak(t) // concurrency stress → soak layer (short-layer per-package budget, #1460)
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngine(g)
	iters, seed := 80, 4_000
	if testing.Short() {
		iters, seed = 10, 200
	}
	runCreateConstraintTOCTOU(t, eng, iters, seed)
}

// TestCreateConstraint_ConcurrentDuplicate_WALBacked is the #1341 (a) gate on
// a WAL-backed engine: the writer serialisation is the store's single-writer
// transaction, which the durable constraint op commits on.
func TestCreateConstraint_ConcurrentDuplicate_WALBacked(t *testing.T) {
	testlayers.RequireSoak(t) // concurrency stress → soak layer (short-layer per-package budget, #1460)
	t.Parallel()
	_, eng := portIOpenTemp(t, synclatency.ForTest(t))
	iters, seed := 25, 4_000
	if testing.Short() {
		iters, seed = 5, 200
	}
	runCreateConstraintTOCTOU(t, eng, iters, seed)
}
