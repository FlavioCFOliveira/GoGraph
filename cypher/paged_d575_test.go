package cypher_test

// paged_d575_test.go — regression tests for the paged-engine gaps of user
// decision D575 and FINDING 5342: EXPLAIN estimates and index-seek plans from
// the paged store, the PROFILE misestimate check, CountStoreCells, the columnar
// Expand/Filter chain and the fused cyclic expand over paged cursors, the
// expand-into seek/filter choice, and startNode()/endNode() materialisation.
// Each test runs on a real paged store and fails on the code before the fix.

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// openPagedD575 opens a fresh paged store, seeds it through Cypher and returns
// the default engine and a constructor for engines with other options over the
// same graph. The store closes at cleanup.
func openPagedD575(t *testing.T, seed ...string) (*cypher.Engine, func(cypher.EngineOptions) *cypher.Engine) {
	t.Helper()
	o, err := store.OpenPaged(filepath.Join(t.TempDir(), "db"),
		store.Options[string, float64]{Codec: txn.NewStringCodec()}, &paged.Options{NoSync: true})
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
	for _, q := range seed {
		d575Rows(t, eng, q)
	}
	with := func(opts cypher.EngineOptions) *cypher.Engine {
		return cypher.NewEngineWithOptions(o.Graph(), opts)
	}
	return eng, with
}

// d575Rows runs q through RunAny and returns its rows, rendered and sorted.
func d575Rows(t *testing.T, eng *cypher.Engine, q string) []string {
	t.Helper()
	rows, _ := pagedFilterRows(t, eng, q, nil)
	slices.Sort(rows)
	return rows
}

// estOf returns the "(est. rows=N, exact)" or "(est. rows~N, stats)" figure on the first plan
// line naming op, or -1 when the line is absent or carries neither.
func estOf(plan, op string) int {
	re := regexp.MustCompile(`est\. rows(?:=(\d+), exact|~(\d+), stats\))`)
	for _, line := range strings.Split(plan, "\n") {
		if !strings.Contains(line, op) {
			continue
		}
		if m := re.FindStringSubmatch(line); m != nil {
			n, err := strconv.Atoi(m[1] + m[2]) // one of them is empty
			if err != nil {
				return -1
			}
			return n
		}
		return -1
	}
	return -1
}

func TestPagedD575_ExplainEstimatesFromPagedStore(t *testing.T) {
	t.Parallel()
	eng, _ := openPagedD575(t,
		`UNWIND range(0, 199) AS i CREATE (:Pkg {name: 'pkg-' + toString(i)})`,
		`UNWIND range(0, 29) AS i CREATE (:Lib {name: 'lib-' + toString(i)})`,
		`MATCH (a:Pkg), (b:Lib) WHERE a.name = 'pkg-' + toString(toInteger(substring(b.name, 4)) * 2) CREATE (a)-[:USES]->(b)`,
		`CREATE INDEX FOR (n:Pkg) ON (n.name) OPTIONS {indexType:'btree'}`,
	)
	if err := eng.RefreshStatistics(t.Context()); err != nil { // for the degree
		t.Fatal(err)
	}
	cases := []struct {
		name, query, op string
		want            int
	}{
		{"label scan", `MATCH (n:Lib) RETURN n`, "NodeByLabelScan", 30},
		{"all nodes", `MATCH (n) RETURN n`, "AllNodesScan", 230},
		// 'pkg-1' prefix: pkg-1, pkg-10..19, pkg-100..199 = 111 of 200 is not
		// selective; 'pkg-19' selects pkg-19 and pkg-190..199 = 11.
		{"prefix range seek", `MATCH (n:Pkg) WHERE n.name STARTS WITH 'pkg-19' RETURN n`, "NodeByIndexRangeScan", 11},
		{"degree", `MATCH (a:Pkg)-[:USES]->(b) RETURN b`, "Expand", 30},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := eng.ExplainLogical(tc.query, nil)
			if err != nil {
				t.Fatalf("ExplainLogical: %v", err)
			}
			if got := estOf(plan, tc.op); got != tc.want {
				t.Fatalf("%s estimate = %d, want %d\n%s", tc.op, got, tc.want, plan)
			}
			if got := len(d575Rows(t, eng, tc.query)); got != tc.want {
				t.Fatalf("rows = %d, want %d (fixture)", got, tc.want)
			}
		})
	}
	// The physical EXPLAIN carries the planner's estimate on the Selection.
	plan, err := eng.Explain(`MATCH (n:Lib) WHERE n.name = 'lib-3' RETURN n`, nil)
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	if strings.Contains(plan, "est. rows=0") {
		t.Fatalf("physical plan carries a fabricated zero estimate:\n%s", plan)
	}
}

func TestPagedD575_ProfileScoresStaleEstimate(t *testing.T) {
	t.Parallel()
	eng, _ := openPagedD575(t,
		`UNWIND range(0, 99) AS i CREATE (:Person {grp: 'hot', rank: i})`,
		`UNWIND range(0, 1299) AS i CREATE (:Person {grp: 'cold' + toString(i), rank: -1})`,
	)
	ctx := context.Background()
	if err := eng.RefreshStatistics(ctx); err != nil {
		t.Fatalf("RefreshStatistics: %v", err)
	}
	res, err := eng.RunInTx(ctx, `MATCH (p:Person) WHERE p.grp = 'hot' AND p.rank >= 25 REMOVE p:Person`, nil)
	if err != nil {
		t.Fatalf("REMOVE: %v", err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("REMOVE close: %v", err)
	}
	if _, err := eng.ProfileTable(ctx, `MATCH (p:Person) WHERE p.grp = 'hot' RETURN p`, nil); err != nil {
		t.Fatalf("ProfileTable: %v", err)
	}
	if got := eng.StatsMisestimatedPairs(); got != 1 {
		t.Fatalf("StatsMisestimatedPairs = %d, want 1 (predicted 100, returned 25)", got)
	}
}

func TestPagedD575_CountStoreCells(t *testing.T) {
	t.Parallel()
	eng, _ := openPagedD575(t, `CREATE (:A)-[:R]->(:B)`)
	if got := eng.CountStoreCells(); got <= 0 {
		t.Fatalf("CountStoreCells = %d, want > 0 after committed writes", got)
	}
}

// d575Backend records the engagement counters of the columnar and fused paths.
type d575Backend struct {
	mu       sync.Mutex
	counters map[string]uint64
}

func (b *d575Backend) IncCounter(name string, delta uint64) {
	b.mu.Lock()
	b.counters[name] += delta
	b.mu.Unlock()
}
func (b *d575Backend) ObserveLatency(string, time.Duration) {}
func (b *d575Backend) SetGauge(string, float64)             {}
func (b *d575Backend) get(name string) uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.counters[name]
}

// d575Graph has self-loops, parallel relationships and two types, so loop and
// multiplicity handling are exercised.
var d575Graph = []string{
	`UNWIND range(0, 39) AS i CREATE (:N {id: i, v: toString(i % 10)})`,
	`MATCH (a:N), (b:N) WHERE b.id = (a.id + 1) % 40 OR b.id = (a.id * 7) % 40 CREATE (a)-[:F]->(b)`,
	`MATCH (a:N), (b:N) WHERE b.id = (a.id + 1) % 40 CREATE (b)-[:F]->(a), (a)-[:G]->(b)`,
	`MATCH (a:N) WHERE a.id % 5 = 0 CREATE (a)-[:F]->(a), (a)-[:F]->(a)`,
}

// d575Hub adds a hub whose out-degree exceeds one chunk (DefaultChunkCapacity),
// so a source's relationships span two column-major fills.
const d575Hub = `CREATE (h:Hub {v: '9'}) WITH h UNWIND range(1, 4200) AS i CREATE (h)-[:F]->(:Leaf {v: toString(i % 10)})`

func TestPagedD575_ColumnarExpandFilterMatchesRowPath(t *testing.T) {
	eng, _ := openPagedD575(t, append(slices.Clone(d575Graph), d575Hub)...)
	be := &d575Backend{counters: map[string]uint64{}}
	metrics.SetBackend(be)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	cases := []struct{ name, col, row string }{
		{"untyped out", `MATCH (u)-[r]->(p) WHERE p.v >= '8' RETURN p.v AS v`,
			`MATCH (u)-[r]->(p) WHERE coalesce(p.v) >= '8' RETURN coalesce(p.v) AS v`},
		{"typed in", `MATCH (u)<-[r:F]-(p) WHERE p.v = '3' RETURN u.v AS v`,
			`MATCH (u)<-[r:F]-(p) WHERE coalesce(p.v) = '3' RETURN coalesce(u.v) AS v`},
		{"undirected label", `MATCH (u)-[r:F|G]-(p) WHERE p:N RETURN p.v AS v`,
			`MATCH (u)-[r:F|G]-(p) WHERE coalesce(p:N) RETURN coalesce(p.v) AS v`},
		{"unknown type", `MATCH (u)-[r:NOPE]->(p) WHERE p.v = '1' RETURN p.v AS v`,
			`MATCH (u)-[r:NOPE]->(p) WHERE coalesce(p.v) = '1' RETURN coalesce(p.v) AS v`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := eng.Explain(tc.col, nil)
			if err != nil {
				t.Fatalf("Explain: %v", err)
			}
			if !strings.Contains(plan, "columnarPagedExpand") {
				t.Fatalf("columnar chain not built on the paged engine:\n%s", plan)
			}
			before := be.get("cypher.exec.columnar_expand.engage")
			got := d575Rows(t, eng, tc.col)
			if be.get("cypher.exec.columnar_expand.engage") == before {
				t.Fatal("columnar expand did not engage")
			}
			if want := d575Rows(t, eng, tc.row); !slices.Equal(got, want) {
				t.Fatalf("columnar %d rows differ from row path %d rows", len(got), len(want))
			}
		})
	}
}

func TestPagedD575_FusedCyclicMatchesTwoExpand(t *testing.T) {
	eng, with := openPagedD575(t, d575Graph...)
	fused := with(cypher.EngineOptions{EnableCyclicIntersect: true})
	be := &d575Backend{counters: map[string]uint64{}}
	metrics.SetBackend(be)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	for _, q := range []string{
		`MATCH (a)-[:F]->(b)-[:F]->(c)-[:F]->(a) RETURN id(a), id(b), id(c)`,
		`MATCH (a)-[r1]->(b)-[r2]->(c)-[r3]->(a) RETURN id(r1), id(r2), id(r3)`,
		`MATCH (a:N)-[:F]->(b)-[:F|G]->(c)-[:G|F]->(a) RETURN id(a), id(c)`,
		`MATCH (a)-[:F]->(b)-[:F]->(b) RETURN id(a), id(b)`,
		`MATCH (a:N) WITH a MATCH (a)-[:F]->(b)-[:G]->(c)-[:F]->(a) RETURN id(a), id(b), id(c)`,
		`MATCH (a)-[:F]->(b)-[:NOPE]->(c)-[:F]->(a) RETURN id(a)`,
	} {
		t.Run(q, func(t *testing.T) {
			plan, err := fused.Explain(q, nil)
			if err != nil {
				t.Fatalf("Explain: %v", err)
			}
			if !strings.Contains(plan, "PagedExpandIntersect") && !strings.Contains(q, "(b)-[:F]->(b)") {
				t.Fatalf("fused cyclic expand not built:\n%s", plan)
			}
			want := d575Rows(t, eng, q)
			before := be.get(exec.MetricExpandIntersectEngaged)
			got := d575Rows(t, fused, q)
			if !slices.Equal(got, want) {
				t.Fatalf("fused %d rows differ from two-Expand %d rows", len(got), len(want))
			}
			if strings.Contains(plan, "PagedExpandIntersect") && be.get(exec.MetricExpandIntersectEngaged) == before {
				t.Fatal("fused cyclic expand did not engage")
			}
		})
	}
}

func TestPagedD575_ExpandIntoSeekAndFilterAgree(t *testing.T) {
	t.Parallel()
	eng, with := openPagedD575(t, d575Graph...)
	filter := with(cypher.EngineOptions{DisableExpandIntoSeek: true})
	const q = `MATCH (a:N)-[:F]->(b:N)-[:F]->(a) RETURN id(a), id(b)`
	for _, c := range []struct {
		eng  *cypher.Engine
		want string
	}{{eng, "PagedExpand [ExpandInto seek]"}, {filter, "PagedExpand [ExpandInto filter]"}} {
		plan, err := c.eng.Explain(q, nil)
		if err != nil {
			t.Fatalf("Explain: %v", err)
		}
		if !strings.Contains(plan, c.want) {
			t.Fatalf("plan lacks %q:\n%s", c.want, plan)
		}
	}
	got, want := d575Rows(t, filter, q), d575Rows(t, eng, q)
	if len(want) == 0 || !slices.Equal(got, want) {
		t.Fatalf("filter %d rows, seek %d rows", len(got), len(want))
	}
}

func TestPagedD575_StartEndNodeMaterialise(t *testing.T) {
	t.Parallel()
	eng, _ := openPagedD575(t, `CREATE (:Person {name: 'a'})-[:KNOWS]->(:Person {name: 'b'})`)
	cases := []struct{ name, query, want string }{
		{"read", `MATCH (:Person)-[r:KNOWS]->(:Person) RETURN startNode(r).name, endNode(r).name`, `"a","b"`},
		{"whole node", `MATCH ()-[r:KNOWS]->() RETURN labels(startNode(r)), properties(endNode(r))`, `["Person"],{name: "b"}`},
		{"in map", `MATCH ()-[r:KNOWS]->() RETURN {s: startNode(r)}.s.name`, `"a"`},
		{"own write", `CREATE (x:T {name: 'x'})-[r:R]->(:T {name: 'y'}) RETURN startNode(r).name, endNode(r).name`, `"x","y"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := d575Rows(t, eng, tc.query)
			if len(got) != 1 || got[0] != tc.want {
				t.Fatalf("rows = %v, want [%s]", got, tc.want)
			}
		})
	}
}
