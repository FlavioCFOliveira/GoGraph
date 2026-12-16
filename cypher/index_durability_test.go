package cypher_test

// index_durability_test.go — regression gate for task #1343.
//
// CREATE INDEX / DROP INDEX used to write nothing to the WAL: the index was
// registered in-memory only, so recovery.Open surfaced no index definitions
// and the engine rebuilt none on reopen.  A user-created index silently
// vanished after a restart (a scan-fallback divergence — correct results, but
// the planner's NodeByIndexSeek rewrite was no longer available), and
// res.Graph.IndexManager().ListIndexes() nil-dereferenced before an Engine was
// attached.
//
// On the paged engine CREATE INDEX / DROP INDEX are durable store operations,
// and an engine over a reopened store re-registers every recovered index. The
// assertions below (the catalogue lists the recovered index with its kind, the
// planned seek returns the indexed node, a dropped index stays dropped) pin
// that.
//
// Layer: short.  Goroutine-leak coverage is the package-level
// goleak.VerifyTestMain in testmain_test.go (every store/WAL here is local and
// closed); per-test goleak.VerifyNone is intentionally omitted so the tests can
// run with t.Parallel(), matching constraint_durability_test.go.

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// ─── helpers ────────────────────────────────────────────────────────────────

// idxCycle opens the paged store in dir (creating it when absent; recovery
// re-registers the durable index definitions), runs every query through the
// engine over it, then closes it cleanly. The last query's error is returned.
func idxCycle(t *testing.T, dir string, queries ...string) error {
	t.Helper()
	o, eng := portDOpen(t, dir)
	defer portDClose(t, o, eng)
	var lastErr error
	for _, q := range queries {
		lastErr = idxRunOne(t, eng, q)
	}
	return lastErr
}

// idxRunOne runs a write-capable query and returns its terminal error.
func idxRunOne(t *testing.T, eng *cypher.Engine, q string) error {
	t.Helper()
	ctx := context.Background()
	r, err := eng.RunInTxAny(ctx, q, nil)
	if err != nil {
		return err
	}
	for r.Next() { // drain to commit write
	}
	rerr := r.Err()
	if cerr := r.Close(); cerr != nil && rerr == nil {
		rerr = cerr
	}
	return rerr
}

// idxQuery runs a read-only query and returns the result rows as
// []map[string]any.  The test fails if the query itself errors.
func idxQuery(t *testing.T, eng *cypher.Engine, q string) []map[string]any {
	t.Helper()
	ctx := context.Background()
	r, err := eng.Run(ctx, q, nil)
	if err != nil {
		t.Fatalf("Run(%q): %v", q, err)
	}
	defer func() {
		if cerr := r.Close(); cerr != nil {
			t.Errorf("Result.Close: %v", cerr)
		}
	}()
	var rows []map[string]any
	for r.Next() {
		rec := r.Record()
		row := make(map[string]any, len(rec))
		for k, v := range rec {
			row[k] = v
		}
		rows = append(rows, row)
	}
	if err := r.Err(); err != nil {
		t.Fatalf("Result.Err after drain: %v", err)
	}
	return rows
}

// ─── 1. nil-manager ListIndexes must not panic ───────────────────────────────

// TestIndexDurability_ListIndexesOnFreshRecovery guards the nil-deref: the
// catalogue of an engine over a freshly created and reopened store must be
// readable and empty.
func TestIndexDurability_ListIndexesOnFreshRecovery(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "store")
	if err := idxCycle(t, dir); err != nil {
		t.Fatalf("cycle 1: %v", err)
	}
	_, eng, _ := portIOpenDir(t, dir)
	if names := eng.ListIndexes(); len(names) != 0 {
		t.Fatalf("expected empty index list on a fresh store, got %v", names)
	}
}

// ─── 2. Hash index survives a plain WAL reopen ───────────────────────────────

// idxRequireRecovered reopens dir and requires its catalogue to hold name with
// the given kind; it returns the engine, closed at cleanup.
func idxRequireRecovered(t *testing.T, dir, name, kind string) *cypher.Engine {
	t.Helper()
	_, eng, _ := portIOpenDir(t, dir)
	info, err := portICatalog(t, eng).GetIndex(name)
	if err != nil {
		t.Fatalf("index %q not recovered: %v", name, err)
	}
	if info.Kind() != kind {
		t.Fatalf("recovered index %q has kind %q, want %q", name, info.Kind(), kind)
	}
	return eng
}

// TestIndexDurability_HashSurvivesWALReopen is the primary acceptance criterion
// for task #1343 (hash path): a CREATE INDEX is durable, and after a reopen the
// index is registered and populated, so the planned equality seek returns the
// node.
func TestIndexDurability_HashSurvivesWALReopen(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "store")

	// Cycle 1: create the index and insert a node.
	if err := idxCycle(t, dir,
		`CREATE INDEX person_name FOR (n:Person) ON (n.name)`,
		`CREATE (:Person {name: 'Alice'})`,
	); err != nil {
		t.Fatalf("cycle 1: %v", err)
	}

	// Cycle 2: reopen. The durable definition must reappear.
	eng := idxRequireRecovered(t, dir, "person_name", "hash")

	// The index must serve the equality, and hold Alice's node: the seek reads
	// only the index, so a row proves the index is populated.
	const q = `MATCH (n:Person) WHERE n.name = 'Alice' RETURN n.name AS name`
	plan, err := eng.Explain(q, nil)
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	if !strings.Contains(plan, "Index") {
		t.Fatalf("the recovered index does not serve the equality:\n%s", plan)
	}
	rows := idxQuery(t, eng, q)
	if len(rows) != 1 {
		t.Fatalf("expected 1 row after reopen, got %d", len(rows))
	}
	got, ok := rows[0]["name"].(expr.StringValue)
	if !ok {
		t.Fatalf("expected name to be a StringValue, got %T", rows[0]["name"])
	}
	if string(got) != "Alice" {
		t.Fatalf("expected name=Alice, got %q", string(got))
	}
}

// ─── 3. BTree index survives a plain WAL reopen ──────────────────────────────

// TestIndexDurability_BTreeSurvivesWALReopen tests the btree CREATE INDEX
// durability path (task #1343).
func TestIndexDurability_BTreeSurvivesWALReopen(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "store")
	if err := idxCycle(t, dir,
		`CREATE INDEX person_age FOR (n:Person) ON (n.age) OPTIONS {indexType: 'btree'}`,
	); err != nil {
		t.Fatalf("cycle 1: %v", err)
	}
	idxRequireRecovered(t, dir, "person_age", "btree")
}

// ─── 4. DROP INDEX is durable ─────────────────────────────────────────────────

// TestIndexDurability_DropSurvivesWALReopen confirms that a DROP INDEX is
// durable too: after reopen the index must be absent.
func TestIndexDurability_DropSurvivesWALReopen(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "store")

	// Cycle 1: create then drop the index.
	if err := idxCycle(t, dir,
		`CREATE INDEX drop_me FOR (n:Thing) ON (n.val)`,
		`DROP INDEX drop_me`,
	); err != nil {
		t.Fatalf("cycle 1: %v", err)
	}
	_, eng, _ := portIOpenDir(t, dir)
	if portIHasIndex(eng, "drop_me") {
		t.Fatalf("a dropped index was recovered: %v", eng.ListIndexes())
	}
}

// ─── 5. Indexes() accessor works on store-less engine ────────────────────────

// TestIndexDurability_StorelessListIndexes guards the common case: a store-less
// Engine backed by an empty in-memory graph must return an empty list without
// panicking.
func TestIndexDurability_StorelessListIndexes(t *testing.T) {
	t.Parallel()

	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngine(g)

	names := eng.ListIndexes()
	if len(names) != 0 {
		t.Fatalf("expected empty list on fresh store-less engine, got %v", names)
	}

	// Create an index and verify it appears.
	ctx := context.Background()
	r, err := eng.Run(ctx, `CREATE INDEX x FOR (n:A) ON (n.p)`, nil)
	if err != nil {
		t.Fatalf("CREATE INDEX: %v", err)
	}
	for r.Next() { // empty-block: draining the cursor IS the work; the rows are irrelevant, only that Next runs to completion before Close is checked below
	}
	if cerr := r.Close(); cerr != nil {
		t.Fatalf("Close: %v", cerr)
	}

	// ListIndexes is the low-level introspection method: it reports EVERY
	// registered index, including the internal numeric companion, which is what
	// the companion-lifecycle tests in range_seek_numeric_test.go rely on. The
	// user-facing surfaces (SHOW INDEXES, db.indexes()) filter the suffix.
	//
	// A hash index carries a companion too since #2226 — before that only a
	// btree did, which is why this assertion used to see exactly one name. The
	// user index must be present, and nothing beyond it and its companion.
	names = eng.ListIndexes()
	var user []string
	for _, n := range names {
		if !strings.HasSuffix(n, "_btree_num") {
			user = append(user, n)
		}
	}
	if len(user) != 1 || user[0] != "x" {
		t.Fatalf("expected the user index [x], got %v (full list %v)", user, names)
	}
	if len(names) != 2 {
		t.Fatalf("expected the user index plus its numeric companion, got %v", names)
	}
}
