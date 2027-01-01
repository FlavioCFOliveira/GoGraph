package cypher

// rel_index_test.go — relationship-property and LOOKUP indexes (rmp #2166):
// DDL and SHOW, the planner's access paths against the scan they replace under
// every relationship write and after a backfill, a Go-API relationship beside
// indexed ones, concurrent readers, and durability with exact parity across a
// reopen of the paged store.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func riRun(t *testing.T, eng *Engine, q string) error {
	t.Helper()
	r, err := eng.RunInTxAny(context.Background(), q, nil)
	if err != nil {
		return err
	}
	for r.Next() {
	}
	rerr := r.Err()
	if cerr := r.Close(); cerr != nil && rerr == nil {
		rerr = cerr
	}
	return rerr
}

func riMust(t *testing.T, eng *Engine, q string) {
	t.Helper()
	if err := riRun(t, eng, q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// riRows returns the rows of a read query as sorted strings.
func riRows(t *testing.T, eng *Engine, q string) []string {
	t.Helper()
	r, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = r.Close() }()
	var out []string
	n := len(r.Columns())
	for r.Next() {
		var b strings.Builder
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, "%v|", r.ValueAt(i))
		}
		out = append(out, b.String())
	}
	if err := r.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	sort.Strings(out)
	return out
}

func TestRelIndex_DDLAndShow(t *testing.T) {
	t.Parallel()
	eng := NewEngine(lpgtest.StringFloat64(t))
	riMust(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w) OPTIONS {indexType: 'btree'}")
	riMust(t, eng, "CREATE INDEX IF NOT EXISTS FOR ()<-[r:`My T`]-() ON (r.`x y`)")
	riMust(t, eng, "CREATE LOOKUP INDEX lk IF NOT EXISTS FOR ()-[r]->() ON EACH type(r)")
	riMust(t, eng, "CREATE INDEX tw IF NOT EXISTS FOR ()-[r:T]-() ON (r.w)")
	if err := riRun(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w)"); !errors.Is(err, index.ErrIndexExists) {
		t.Fatalf("duplicate name: %v", err)
	}
	for _, q := range []string{
		"CREATE INDEX FOR ()-[r:A|B]-() ON (r.w)",
		"CREATE INDEX FOR ()-[r]-() ON (r.w)",
		"CREATE INDEX FOR ()<-[r:T]->() ON (r.w)",
		"CREATE LOOKUP INDEX FOR (n) ON EACH labels(n)",
		"CREATE LOOKUP INDEX FOR ()-[r:T]-() ON EACH type(r)",
	} {
		if err := riRun(t, eng, q); err == nil {
			t.Errorf("%s: expected an error", q)
		}
	}
	rows := riRows(t, eng, "SHOW INDEXES YIELD name, type, entityType, labelsOrTypes, properties")
	want := []string{
		`"lk"|"lookup"|"RELATIONSHIP"|null|null|`,
		`"my t_x y_rel_hash"|"hash"|"RELATIONSHIP"|["My T"]|["x y"]|`,
		`"tw"|"btree"|"RELATIONSHIP"|["T"]|["w"]|`,
	}
	if !slices.Equal(rows, want) {
		t.Fatalf("SHOW INDEXES:\n%s\nwant\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
	riMust(t, eng, "DROP INDEX tw")
	riMust(t, eng, "DROP INDEX lk")
	if rows := riRows(t, eng, "SHOW INDEXES YIELD name"); len(rows) != 1 {
		t.Fatalf("after DROP: %v", rows)
	}
}

// relQueries are the probes the differential compares, each also asserting
// whether the index access path must fire.
var relQueries = []struct {
	q    string
	want int // 1: the access path must fire; -1: it must not; 0: not asserted
}{
	{"MATCH (a)-[r:T]->(b) WHERE r.w = 3 RETURN id(a), id(r), id(b), r.w", 1},
	{"MATCH (a)<-[r:T]-(b) WHERE r.w = 3.0 RETURN id(a), id(r), id(b)", 1},
	{"MATCH (a)-[r:T {w: 'k2'}]->(b) RETURN id(a), id(r), id(b)", 1},
	{"MATCH (a:L)-[r:T]->(b) WHERE r.w = 4 RETURN id(a), id(r), id(b)", 1},
	{"MATCH (a)-[r:T]->(b:L) WHERE r.w = 4 AND b.n > 2 RETURN id(a), id(r), id(b)", 0},
	{"MATCH (a)-[r:T]->(b) WHERE r.w = 999 RETURN id(r)", 1},
	{"MATCH (a)-[r:T]->(b) WHERE r.w = true RETURN id(r)", 0}, // no property seek; the LOOKUP scan may serve it
	{"MATCH (a)-[r:T]->(b) WHERE r.w > 1 AND r.w <= 2 RETURN id(r), r.w", 0},
	{"MATCH (a)-[r:T]->(b) WHERE r.w >= 'k8' RETURN id(r), r.w", 0},
	{"MATCH (a)-[r:U]->(b) WHERE r.w = 3 RETURN id(r)", 0},
	{"MATCH (a)-[r:U]->(b) WHERE b.n > 0 RETURN id(r)", 1}, // LOOKUP type scan
	{"MATCH (a)-[r:T]-(b) WHERE r.w = 3 RETURN id(a), id(r), id(b)", -1},
}

// relWorkload applies one random batch of relationship writes.
func relWorkload(t *testing.T, eng *Engine, rng *rand.Rand, nodes int) {
	t.Helper()
	val := func() string {
		switch rng.IntN(6) {
		case 0:
			return fmt.Sprintf("'k%d'", rng.IntN(10))
		case 1:
			return fmt.Sprintf("%d.0", rng.IntN(5))
		case 2:
			return "true"
		default:
			return fmt.Sprintf("%d", rng.IntN(5))
		}
	}
	typ := func() string {
		if rng.IntN(4) == 0 {
			return "U"
		}
		return "T"
	}
	for i := 0; i < 25; i++ {
		a, b := rng.IntN(nodes), rng.IntN(nodes)
		var q string
		switch rng.IntN(8) {
		case 0, 1, 2:
			q = fmt.Sprintf("MATCH (a {n: %d}), (b {n: %d}) CREATE (a)-[:%s {w: %s}]->(b)", a, b, typ(), val())
		case 3:
			q = fmt.Sprintf("MATCH ({n: %d})-[r]->() WITH r LIMIT 1 SET r.w = %s", a, val())
		case 4:
			q = fmt.Sprintf("MATCH ({n: %d})-[r]->() WITH r LIMIT 1 REMOVE r.w", a)
		case 5:
			q = fmt.Sprintf("MATCH ({n: %d})-[r]->({n: %d}) WITH r LIMIT 1 DELETE r", a, b)
		case 6:
			q = fmt.Sprintf("MATCH (a {n: %d}) CREATE (a)-[:T {w: %s}]->(a)", a, val())
		default:
			// A transaction that is rolled back must leave no index trace.
			tx, err := eng.BeginTx(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			res, err := tx.ExecAny(fmt.Sprintf("MATCH (a {n: %d}), (b {n: %d}) CREATE (a)-[:T {w: %s}]->(b)", a, b, val()), nil)
			if err != nil {
				t.Fatal(err)
			}
			for res.Next() {
			}
			_ = res.Close()
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			continue
		}
		riMust(t, eng, q)
	}
}

func TestRelIndex_DifferentialAgainstScan(t *testing.T) {
	t.Parallel()
	for seed := uint64(1); seed <= 4; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			g := lpgtest.StringFloat64(t)
			eng := NewEngine(g)
			plain := NewEngineWithOptions(g, EngineOptions{DisableRelationshipIndexSeek: true})
			const nodes = 12
			for i := 0; i < nodes; i++ {
				label := ""
				if i%2 == 0 {
					label = ":L"
				}
				riMust(t, eng, fmt.Sprintf("CREATE (%s {n: %d})", label, i))
			}
			rng := rand.New(rand.NewPCG(seed, 2166)) //nolint:gosec // G404: a seeded, reproducible test workload, not a secret
			relWorkload(t, eng, rng, nodes)          // pre-existing data: the backfill path
			riMust(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w) OPTIONS {indexType: 'btree'}")
			riMust(t, eng, "CREATE LOOKUP INDEX FOR ()-[r]-() ON EACH type(r)")
			for round := 0; round < 4; round++ {
				if round > 0 {
					relWorkload(t, eng, rng, nodes)
				}
				if round == 3 {
					riMust(t, eng, fmt.Sprintf("MATCH (n {n: %d}) DETACH DELETE n", rng.IntN(nodes)))
				}
				for _, pq := range relQueries {
					got := riRows(t, eng, pq.q)
					fired := planUsesRelIndex(t, eng, pq.q)
					want := riRows(t, plain, pq.q)
					if !slices.Equal(got, want) {
						t.Fatalf("round %d %s:\nindex %v\nscan  %v", round, pq.q, got, want)
					}
					if pq.want == 1 && !fired {
						t.Fatalf("%s: the index access path did not fire", pq.q)
					}
					if pq.want == -1 && fired {
						t.Fatalf("%s: an index access path fired where it must not", pq.q)
					}
				}
			}
		})
	}
}

// TestRelIndex_ExplainNamesTheAccessPaths covers the three EXPLAIN names.
func TestRelIndex_ExplainNamesTheAccessPaths(t *testing.T) {
	t.Parallel()
	eng := NewEngine(lpgtest.StringFloat64(t))
	riMust(t, eng, "UNWIND range(1, 200) AS i CREATE (:N {n: i})-[:T {w: i}]->(:N)")
	riMust(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w) OPTIONS {indexType: 'btree'}")
	riMust(t, eng, "CREATE LOOKUP INDEX FOR ()-[r]-() ON EACH type(r)")
	for q, op := range map[string]string{
		"MATCH (a)-[r:T]->(b) WHERE r.w = 5 RETURN b":             "DirectedRelationshipIndexSeek",
		"MATCH (a)-[r:T]->(b) WHERE r.w > 5 AND r.w < 9 RETURN b": "DirectedRelationshipIndexSeekByRange",
		"MATCH (a)-[r:T]->(b) WHERE b.n IS NULL RETURN a":         "DirectedRelationshipTypeScan",
	} {
		plan, err := eng.Explain(q, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan, op+" [") {
			t.Errorf("%s: plan does not name %s:\n%s", q, op, plan)
		}
	}
	// Disabled: the plain plan.
	plain := NewEngineWithOptions(eng.g, EngineOptions{DisableRelationshipIndexSeek: true})
	if plan, _ := plain.Explain("MATCH (a)-[r:T]->(b) WHERE r.w = 5 RETURN b", nil); strings.Contains(plan, "Relationship") {
		t.Fatalf("disabled engine planned the index:\n%s", plan)
	}
}

// TestRelIndex_GoAPIEdgeBesideIndexedInstances: a relationship written through
// the raw Go API beside the Cypher ones does not disturb the index's answer.
func TestRelIndex_GoAPIEdgeBesideIndexedInstances(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	eng := NewEngine(g)
	riMust(t, eng, "CREATE (:N {n: 1})-[:T {w: 1}]->(:N {n: 2})")
	if err := g.AddEdge("x", "y", 1); err != nil {
		t.Fatal(err)
	}
	riMust(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w)")
	if rows := riRows(t, eng, "MATCH (a)-[r:T]->(b) WHERE r.w = 1 RETURN a.n"); len(rows) != 1 {
		t.Fatalf("rows %v", rows)
	}
}

// TestRelIndex_ConcurrentReadersAndWriter runs seeks against a writer under
// -race; every read must equal a well-formed answer (each row a T with w=1).
func TestRelIndex_ConcurrentReadersAndWriter(t *testing.T) {
	t.Parallel()
	eng := NewEngine(lpgtest.StringFloat64(t))
	riMust(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w)")
	var wg sync.WaitGroup
	errc := make(chan error, 8)
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				if err := riRun(t, eng, fmt.Sprintf("CREATE (:N {n: %d})-[:T {w: %d}]->(:N)", i, i%2)); err != nil {
					errc <- err
					return
				}
			}
		}(w)
	}
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				res, err := eng.Run(context.Background(), "MATCH (a)-[r:T]->(b) WHERE r.w = 1 RETURN r.w", nil)
				if err != nil {
					errc <- err
					return
				}
				for res.Next() {
					if v := res.ValueAt(0); v != expr.IntegerValue(1) {
						errc <- fmt.Errorf("a seek returned w=%v", v)
					}
				}
				_ = res.Close()
			}
		}()
	}
	wg.Wait()
	close(errc)
	for err := range errc {
		t.Fatal(err)
	}
	if rows := riRows(t, eng, "MATCH (a)-[r:T]->(b) WHERE r.w = 1 RETURN id(r)"); len(rows) != 40 {
		t.Fatalf("final count %d, want 40", len(rows))
	}
}

// ── durability ───────────────────────────────────────────────────────────────

// riOpenPaged opens (recovering when it was written before) the paged store at dir
// and returns an engine over it and the store, which the caller closes.
func riOpenPaged(t *testing.T, dir string) (*Engine, *store.Opened[string, float64]) {
	t.Helper()
	o, err := store.OpenPaged(dir, store.Options[string, float64]{Codec: txn.NewStringCodec()}, &paged.Options{})
	if err != nil {
		t.Fatalf("store.OpenPaged: %v", err)
	}
	return NewEngineWithOpened(o), o
}

// riClosePaged closes the store o.
func riClosePaged(t *testing.T, o *store.Opened[string, float64]) {
	t.Helper()
	if err := o.CloseCtx(context.Background()); err != nil {
		t.Fatalf("close paged store: %v", err)
	}
}

// riIndexProbes are the reads whose answers must survive a reopen, each
// served by one of the two relationship indexes.
var riIndexProbes = []string{
	"MATCH (a)-[r:T]->(b) WHERE r.w = 0 RETURN id(r), id(a), id(b)",
	"MATCH (a)-[r:T]->(b) WHERE r.w = 7 RETURN id(r), id(a), id(b)",
	"MATCH (a)-[r:T]->(b) WHERE r.w = 'p' RETURN id(r), id(a), id(b)",
	"MATCH (a)-[r:U]->(b) RETURN id(r), id(a), id(b)",
}

func TestRelIndex_DurableWithExactParity(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "db")
	eng, o := riOpenPaged(t, dir)
	riMust(t, eng, "UNWIND range(0, 9) AS i CREATE (:N {n: i})")
	riMust(t, eng, "MATCH (a:N), (b:N) WHERE b.n = (a.n + 1) % 10 CREATE (a)-[:T {w: a.n % 3}]->(b), (a)-[:T {w: 'p'}]->(b), (a)-[:U]->(b)")
	riMust(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w) OPTIONS {indexType: 'btree'}")
	riMust(t, eng, "CREATE LOOKUP INDEX lk FOR ()-[r]-() ON EACH type(r)")
	riMust(t, eng, "MATCH ()-[r:T]->() WHERE r.w = 2 SET r.w = 7")
	before := make([][]string, len(riIndexProbes))
	for i, q := range riIndexProbes {
		before[i] = riRows(t, eng, q)
		if len(before[i]) == 0 {
			t.Fatalf("%s: no row before the reopen, so parity proves nothing", q)
		}
	}
	riClosePaged(t, o)

	eng2, o2 := riOpenPaged(t, dir)
	defer riClosePaged(t, o2)
	plain := NewEngineWithOptions(eng2.g, EngineOptions{DisableRelationshipIndexSeek: true})
	for i, q := range riIndexProbes {
		if after := riRows(t, eng2, q); !slices.Equal(after, before[i]) {
			t.Fatalf("%s: parity lost across reopen:\nbefore %v\nafter  %v", q, before[i], after)
		}
		if got, want := riRows(t, eng2, q), riRows(t, plain, q); !slices.Equal(got, want) {
			t.Fatalf("%s: recovered index disagrees with the scan:\n%v\n%v", q, got, want)
		}
	}
	if got := riRows(t, eng2, "MATCH ()-[r:U]->() RETURN id(r)"); len(got) != 10 {
		t.Fatalf("lookup parity: %d :U relationships, want 10", len(got))
	}
	rows := riRows(t, eng2, "SHOW INDEXES YIELD name, entityType")
	if !slices.Equal(rows, []string{`"lk"|"RELATIONSHIP"|`, `"tw"|"RELATIONSHIP"|`}) {
		t.Fatalf("SHOW after reopen: %v", rows)
	}
	// The recovered index is maintained and used.
	riMust(t, eng2, "MATCH ()-[r:T]->() WHERE r.w = 7 SET r.w = 8")
	if rows := riRows(t, eng2, "MATCH (a)-[r:T]->(b) WHERE r.w = 8 RETURN id(r)"); len(rows) != 3 {
		t.Fatalf("w=8 rows %v", rows)
	}
	if !planUsesRelIndex(t, eng2, "MATCH (a)-[r:T]->(b) WHERE r.w = 8 RETURN id(r)") {
		t.Fatal("the recovered index was not used")
	}
}

// TestRelIndex_DropDurable: a dropped relationship index stays dropped.
func TestRelIndex_DropDurable(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "db")
	eng, o := riOpenPaged(t, dir)
	riMust(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w)")
	riMust(t, eng, "DROP INDEX tw")
	riClosePaged(t, o)
	eng2, o2 := riOpenPaged(t, dir)
	defer riClosePaged(t, o2)
	if rows := riRows(t, eng2, "SHOW INDEXES YIELD name"); len(rows) != 0 {
		t.Fatalf("dropped index resurrected: %v", rows)
	}
}

// planUsesRelIndex reports whether eng's physical plan for q uses a
// relationship index access path. EXPLAIN builds the plan the run builds
// (Engine.explainPhysical), and names operators by their concrete type.
func planUsesRelIndex(t *testing.T, eng *Engine, q string) bool {
	t.Helper()
	plan, err := eng.Explain(q, nil)
	if err != nil {
		t.Fatalf("Explain(%q): %v", q, err)
	}
	return strings.Contains(plan, "DirectedRelationship")
}
