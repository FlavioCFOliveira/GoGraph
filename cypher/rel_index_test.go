package cypher

// rel_index_test.go — relationship-property and LOOKUP indexes (rmp #2166):
// DDL and SHOW, maintenance under every relationship write, backfill, the
// planner's access paths against the scan they replace, unresolved instances,
// concurrent readers, and durability with exact parity across WAL replay and
// checkpoint.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/relprop"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/recovery"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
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

// relIndexOf returns the registered relationship index named name.
func relIndexOf(t *testing.T, g *lpg.Graph[string, float64], name string) *relprop.Index {
	t.Helper()
	sub, err := g.IndexManager().GetIndex(name)
	if err != nil {
		t.Fatalf("GetIndex(%q): %v", name, err)
	}
	idx, ok := sub.(*relprop.Index)
	if !ok {
		t.Fatalf("index %q is %T", name, sub)
	}
	return idx
}

// dumpRelIndex lists every entry of a property index as "handle:start>end".
func dumpRelIndex(idx *relprop.Index) []string {
	hits := idx.SeekNumberRange(math.Inf(-1), math.Inf(1), nil)
	hits = idx.SeekStringRange("", "", true, hits)
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, fmt.Sprintf("%d:%d>%d", h.Handle, h.Start, h.End))
	}
	sort.Strings(out)
	return out
}

// truthDump lists, by scanning, every (T, w) instance the property index on
// (T, w) must hold: a string or a non-NaN number.
func truthDump(t *testing.T, eng *Engine) []string {
	t.Helper()
	rows := riRows(t, eng, "MATCH (a)-[r:T]->(b) WHERE r.w IS NOT NULL RETURN id(r), id(a), id(b), r.w")
	var out []string
	for _, row := range rows {
		f := strings.Split(row, "|")
		if strings.HasPrefix(f[3], "true") || strings.HasPrefix(f[3], "false") || f[3] == "NaN" || strings.HasPrefix(f[3], "[") {
			continue
		}
		out = append(out, fmt.Sprintf("%s:%s>%s", f[0], f[1], f[2]))
	}
	sort.Strings(out)
	return out
}

func TestRelIndex_DDLAndShow(t *testing.T) {
	t.Parallel()
	eng := NewEngine(lpg.New[string, float64](adjlist.Config{}))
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
			g := lpg.New[string, float64](adjlist.Config{})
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
			idx := relIndexOf(t, g, "tw")
			for round := 0; round < 4; round++ {
				if round > 0 {
					relWorkload(t, eng, rng, nodes)
				}
				if round == 3 {
					riMust(t, eng, fmt.Sprintf("MATCH (n {n: %d}) DETACH DELETE n", rng.IntN(nodes)))
				}
				if got, want := dumpRelIndex(idx), truthDump(t, eng); !slices.Equal(got, want) {
					t.Fatalf("round %d: index\n%v\nscan\n%v", round, got, want)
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
	eng := NewEngine(lpg.New[string, float64](adjlist.Config{}))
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

// TestRelIndex_UnresolvedInstancesDecline: an edge with no handle (raw Go API)
// cannot be attributed, so the planner declines the index and the scan answers.
func TestRelIndex_UnresolvedInstancesDecline(t *testing.T) {
	t.Parallel()
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngine(g)
	riMust(t, eng, "CREATE (:N {n: 1})-[:T {w: 1}]->(:N {n: 2})")
	if err := g.AddEdge("x", "y", 1); err != nil {
		t.Fatal(err)
	}
	riMust(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w)")
	if relIndexOf(t, g, "tw").Unresolved() == 0 {
		t.Fatal("the handle-less edge was not counted as unresolved")
	}
	if rows := riRows(t, eng, "MATCH (a)-[r:T]->(b) WHERE r.w = 1 RETURN a.n"); len(rows) != 1 {
		t.Fatalf("rows %v", rows)
	}
	if planUsesRelIndex(t, eng, "MATCH (a)-[r:T]->(b) WHERE r.w = 1 RETURN a.n") {
		t.Fatal("the index was used while it holds unresolved instances")
	}
}

// TestRelIndex_ConcurrentReadersAndWriter runs seeks against a writer under
// -race; every read must equal a well-formed answer (each row a T with w=1).
func TestRelIndex_ConcurrentReadersAndWriter(t *testing.T) {
	t.Parallel()
	eng := NewEngine(lpg.New[string, float64](adjlist.Config{}))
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

func riOpen(t *testing.T, dir string) (*Engine, *lpg.Graph[string, float64], *wal.Writer) {
	t.Helper()
	res, err := recovery.Open[string, float64](dir, recovery.Options[string, float64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
	})
	if err != nil {
		t.Fatalf("recovery.Open: %v", err)
	}
	w, err := wal.Open(filepath.Join(dir, "wal"))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	store := txn.NewStoreWithOptions[string, float64](res.Graph, w, txn.Options[string, float64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
	})
	return NewEngineWithStoreAndSchema(store, res.Constraints, res.Indexes), res.Graph, w
}

func riCheckpoint(t *testing.T, dir string, eng *Engine, g *lpg.Graph[string, float64], w *wal.Writer) {
	t.Helper()
	var mu sync.Mutex
	if err := checkpoint.New[string, float64](checkpoint.Config{Dir: dir}, g, w, &mu,
		checkpoint.WithMapperCodec[string, float64](txn.NewStringCodec()),
		checkpoint.WithConstraintSpecs[string, float64](eng.ConstraintSpecsForSnapshot),
		checkpoint.WithIndexSpecs[string, float64](eng.IndexSpecsForSnapshot),
	).RunCheckpoint(); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
}

func TestRelIndex_DurableWithExactParity(t *testing.T) {
	t.Parallel()
	for _, snap := range []bool{false, true} {
		t.Run(fmt.Sprintf("checkpoint=%v", snap), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			eng, g, w := riOpen(t, dir)
			riMust(t, eng, "UNWIND range(0, 9) AS i CREATE (:N {n: i})")
			riMust(t, eng, "MATCH (a:N), (b:N) WHERE b.n = (a.n + 1) % 10 CREATE (a)-[:T {w: a.n % 3}]->(b), (a)-[:T {w: 'p'}]->(b), (a)-[:U]->(b)")
			riMust(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w) OPTIONS {indexType: 'btree'}")
			riMust(t, eng, "CREATE LOOKUP INDEX lk FOR ()-[r]-() ON EACH type(r)")
			riMust(t, eng, "MATCH ()-[r:T]->() WHERE r.w = 2 SET r.w = 7")
			before := dumpRelIndex(relIndexOf(t, g, "tw"))
			lkBefore := len(relIndexOf(t, g, "lk").SeekType("U", nil))
			if snap {
				riCheckpoint(t, dir, eng, g, w)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}

			eng2, g2, w2 := riOpen(t, dir)
			defer func() { _ = w2.Close() }()
			if after := dumpRelIndex(relIndexOf(t, g2, "tw")); !slices.Equal(after, before) {
				t.Fatalf("parity lost across reopen:\nbefore %v\nafter  %v", before, after)
			}
			if got := len(relIndexOf(t, g2, "lk").SeekType("U", nil)); got != lkBefore || got != 10 {
				t.Fatalf("lookup parity: %d, want %d", got, lkBefore)
			}
			if got, want := dumpRelIndex(relIndexOf(t, g2, "tw")), truthDump(t, eng2); !slices.Equal(got, want) {
				t.Fatalf("recovered index disagrees with the graph:\n%v\n%v", got, want)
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
			// A DROP is durable.
			riMust(t, eng2, "DROP INDEX tw")
			if err := w2.Sync(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestRelIndex_DropDurable: a dropped relationship index stays dropped.
func TestRelIndex_DropDurable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	eng, _, w := riOpen(t, dir)
	riMust(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w)")
	riMust(t, eng, "DROP INDEX tw")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	eng2, _, w2 := riOpen(t, dir)
	defer func() { _ = w2.Close() }()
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

// TestRelIndex_WritersRunDuringBackfill (audit F5): CREATE INDEX holds no gate
// while it backfills, so autocommit writers — creates, property changes, type
// changes and deletions of relationships — run to completion inside that window
// without waiting for it, and the catch-up replay leaves the registered index
// equal to a scan.
func TestRelIndex_WritersRunDuringBackfill(t *testing.T) {
	t.Parallel()
	for _, ddl := range []string{
		"CREATE INDEX tw FOR ()-[r:T]-() ON (r.w) OPTIONS {indexType: 'btree'}",
		"CREATE LOOKUP INDEX tw FOR ()-[r]-() ON EACH type(r)",
	} {
		t.Run(ddl[:12], func(t *testing.T) {
			t.Parallel()
			g := lpg.New[string, float64](adjlist.Config{})
			eng := NewEngine(g)
			riMust(t, eng, "UNWIND range(1, 400) AS i CREATE (:N {n: i})-[:T {w: i % 9}]->(:N {n: -i})")
			writes := []string{
				"MATCH (a:N {n: 1}), (b:N {n: 2}) CREATE (a)-[:T {w: 3}]->(b), (a)-[:T {w: 3}]->(b)",
				"MATCH (a:N {n: 5})-[r:T]->() SET r.w = 3",
				"MATCH (a:N {n: 6})-[r:T]->() DELETE r",
				"MATCH (a:N {n: 7}) DETACH DELETE a",
				"MATCH (a:N {n: 8}), (b:N {n: -8}) CREATE (a)-[:U {w: 3}]->(b)",
			}
			hooked := make(chan error, 1)
			eng.relIndexBackfilledHookForTest = func() {
				done := make(chan error, 1)
				go func() {
					for _, q := range writes {
						if err := riRun(t, eng, q); err != nil {
							done <- fmt.Errorf("%s: %w", q, err)
							return
						}
					}
					done <- nil
				}()
				select {
				case err := <-done:
					hooked <- err
				case <-time.After(5 * time.Second):
					hooked <- errors.New("a writer waited for the index build")
				}
			}
			riMust(t, eng, ddl)
			if err := <-hooked; err != nil {
				t.Fatal(err)
			}
			idx := relIndexOf(t, g, "tw")
			if idx.IndexKind() == relprop.KindLookup {
				for _, typ := range []string{"T", "U"} {
					got := len(idx.SeekType(typ, nil))
					want := len(riRows(t, eng, fmt.Sprintf("MATCH ()-[r:%s]->() RETURN id(r)", typ)))
					if got != want {
						t.Fatalf("LOOKUP %s: index %d, scan %d", typ, got, want)
					}
				}
				return
			}
			if got, want := dumpRelIndex(idx), truthDump(t, eng); !slices.Equal(got, want) {
				t.Fatalf("index after the catch-up:\n%v\nscan\n%v", got, want)
			}
		})
	}
}

// TestIndexDefsFromRecovery_UnknownKind (audit F6): an unknown durable kind is
// not read as a node btree.
func TestIndexDefsFromRecovery_UnknownKind(t *testing.T) {
	t.Parallel()
	defs := IndexDefsFromRecovery([]recovery.IndexRecord{
		{Kind: txn.IndexKindBSI + 1, Name: "x"},
		{Kind: txn.IndexKindRelBTree, Name: "r", Label: "T", Property: "w"},
		{Kind: txn.IndexKindBSI, Name: "b", Label: "L", Property: "p"},
	})
	if len(defs) != 2 || defs[0].Name != "r" || defs[0].Kind != IndexKindRelationshipBTree ||
		defs[1].Name != "b" || defs[1].Kind != IndexKindBSI || defs[1].wireKind() != txn.IndexKindBSI {
		t.Fatalf("defs %+v", defs)
	}
}

// TestRelIndex_ReversePairCommitsSerialise is the companion of
// TestAudit2166_ReversePairCommitRace for the fixed code (audit F1): T1 pauses
// inside its commit-time delivery for a change on a→b, and T2 changes b→a. With
// the end node's shard locked too, T2 is ordered behind T1, and after both the
// index equals the graph.
func TestRelIndex_ReversePairCommitsSerialise(t *testing.T) {
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngine(g)
	plain := NewEngineWithOptions(g, EngineOptions{DisableRelationshipIndexSeek: true})
	riMust(t, eng, "UNWIND range(0, 15) AS i CREATE (:N {n: i})")

	// Pick two nodes whose commit-apply shards differ, so T2 is not ordered
	// behind T1 by the shard lock.
	ids := map[int]graph.NodeID{}
	for _, row := range riRows(t, plain, "MATCH (n:N) RETURN n.n, id(n)") {
		f := strings.Split(row, "|")
		n, _ := strconv.Atoi(f[0])
		id, _ := strconv.ParseUint(f[1], 10, 64)
		ids[n] = graph.NodeID(id)
	}
	a, b := -1, -1
	for i := 0; i < 16 && b < 0; i++ {
		for j := i + 1; j < 16; j++ {
			if lpg.CommitApplyShard(ids[i]) != lpg.CommitApplyShard(ids[j]) {
				a, b = i, j
				break
			}
		}
	}
	if b < 0 {
		t.Fatal("no two nodes on distinct commit-apply shards")
	}
	riMust(t, eng, fmt.Sprintf("MATCH (a:N {n: %d}), (b:N {n: %d}) CREATE (a)-[:T {w: 1}]->(b), (b)-[:T {w: 1}]->(a)", a, b))
	riMust(t, eng, "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w)")

	ctx := context.Background()
	tx, err := eng.BeginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tx.ExecAny(fmt.Sprintf("MATCH (:N {n: %d})-[r:T]->(:N {n: %d}) SET r.w = 2", a, b), nil)
	if err != nil {
		t.Fatal(err)
	}
	for res.Next() {
	}
	if err := res.Close(); err != nil {
		t.Fatal(err)
	}

	paused, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	eng.indexDeliveredHookForTest = func() { once.Do(func() { close(paused); <-resume }) }
	committed := make(chan error, 1)
	go func() { committed <- tx.Commit() }()
	<-paused

	t2 := make(chan error, 1)
	go func() {
		t2 <- riRun(t, eng, fmt.Sprintf("MATCH (:N {n: %d})-[r:T]->(:N {n: %d}) SET r.w = 3", b, a))
	}()
	t2Ran := false
	select {
	case err := <-t2:
		t2Ran = true
		if err != nil {
			t.Fatalf("T2: %v", err)
		}
	case <-time.After(2 * time.Second):
	}
	close(resume)
	if err := <-committed; err != nil {
		t.Fatalf("T1 commit: %v", err)
	}
	// The F1 fix orders T2 behind T1: both reconcile the pair {a, b}, so both
	// lock shard(a) and shard(b). T2 must NOT have run while T1 was paused.
	if t2Ran {
		t.Fatal("T2 ran while T1 was paused inside its delivery: commits on one pair are not serialised")
	}
	if err := <-t2; err != nil {
		t.Fatalf("T2: %v", err)
	}
	eng.indexDeliveredHookForTest = nil

	for _, v := range []int{1, 2, 3} {
		got, want := auditIndexHandles(t, g, "tw", float64(v)), auditScanHandles(t, plain, v)
		if !slices.Equal(got, want) {
			t.Errorf("w=%d: index handles %v, graph handles %v (index diverged from the graph)", v, got, want)
		}
		// The user-visible effect: the planned seek against the scan.
		q := fmt.Sprintf("MATCH (a)-[r:T]->(b) WHERE r.w = %d RETURN id(r)", v)
		if !planUsesRelIndex(t, eng, q) {
			t.Fatalf("%s: the index was not planned", q)
		}
		if gotRows, wantRows := riRows(t, eng, q), riRows(t, plain, q); !slices.Equal(gotRows, wantRows) {
			t.Errorf("%s: index plan %v, scan %v", q, gotRows, wantRows)
		}
	}
}
