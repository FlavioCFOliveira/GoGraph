package cypher

// index_snapshot_read_test.go — regression battery for rmp #2937 and #2938.
//
// Layer: short.
//
// rmp #2937: a MATCH access path that reads a property index must return its
// reader's snapshot. Every access path is driven with a reader that holds a
// snapshot while a peer commits a change to the indexed values, on the paged
// engine, through an explicit read transaction and an explicit write
// transaction; a differential stress runs seeks against label scans in the same
// snapshot under 8 and 64 writers. The negative controls, which turned the
// in-memory index's snapshot proof off to see the defect, and the rmp #2946
// tests, which ran a DDL across an open transaction, were deleted with the
// in-memory engine (D642): the paged index is read at the snapshot, and a paged
// schema statement waits for the graph's open transactions (paged_ddl.go).
//
// These tests are NOT parallel: they assert on the process-global build
// counters, which only a test running alone can attribute to itself.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	indexbtree "github.com/FlavioCFOliveira/GoGraph/graph/index/btree"
	indexhash "github.com/FlavioCFOliveira/GoGraph/graph/index/hash"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// snapReadWirings are the engine wirings every shape runs on: the paged engine,
// which is its own durable store, is the only one.
var snapReadWirings = []struct {
	name string
}{{"paged"}}

// newSnapReadEngine seeds g with seed, which writes through the raw lpg API before
// any index exists, wraps it in an engine, and runs ddl.
func newSnapReadEngine(t *testing.T, seed func(g *lpg.Graph[string, float64]), ddl ...string) *Engine {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	seed(g)
	eng := NewEngine(g)
	for _, q := range ddl {
		commitStateExec(t, eng, q)
	}
	return eng
}

// snapReadNode adds a :L node with the given tag, string s and integer p.
func snapReadNode(t *testing.T, g *lpg.Graph[string, float64], tag, s string, p int64) {
	t.Helper()
	mustNoErr(t, g.AddNode(tag))
	mustNoErr(t, g.SetNodeLabel(tag, "L"))
	mustNoErr(t, g.SetNodeProperty(tag, "tag", lpg.StringValue(tag)))
	mustNoErr(t, g.SetNodeProperty(tag, "s", lpg.StringValue(s)))
	mustNoErr(t, g.SetNodeProperty(tag, "p", lpg.Int64Value(p)))
}

// snapReadSeed is 512 filler :L nodes (s = f000…, p = 0…511) and ten targets
// t0…t9 (s = v0…v9, p = 1000…1009), so every target range is selective enough
// for every range access path to fire.
func snapReadSeed(t *testing.T) func(g *lpg.Graph[string, float64]) {
	return func(g *lpg.Graph[string, float64]) {
		for i := 0; i < 512; i++ {
			snapReadNode(t, g, fmt.Sprintf("f%d", i), fmt.Sprintf("f%03d", i), int64(i))
		}
		for i := 0; i < 10; i++ {
			snapReadNode(t, g, fmt.Sprintf("t%d", i), fmt.Sprintf("v%d", i), int64(1000+i))
		}
	}
}

// snapReadDDL is a hash and a btree index on (:L, s) and a btree on (:L, p); each
// CREATE INDEX also registers the float64 numeric companion.
var snapReadDDL = []string{
	"CREATE INDEX FOR (n:L) ON (n.s)",
	"CREATE INDEX FOR (n:L) ON (n.s) OPTIONS {indexType: 'btree'}",
	"CREATE INDEX FOR (n:L) ON (n.p) OPTIONS {indexType: 'btree'}",
}

// snapReadPeer moves t0 out of every target predicate: from s = 'v0', p = 1000 to
// s = 'x0', p = 5.
const snapReadPeer = `MATCH (n:L {tag: 't0'}) SET n.s = 'x0', n.p = 5`

// snapReadShape is one access path, the plan operator that proves it was chosen,
// the count at the reader's snapshot, and the count the defect produced.
type snapReadShape struct {
	name, q, op  string
	want, defect int64
	params       map[string]any
	xparams      map[string]expr.Value // params, for Explain
}

// snapReadRows is the index nested-loop join's per-row keys.
var (
	snapReadRows  = map[string]any{"rows": []any{map[string]any{"a": int64(1000)}, map[string]any{"a": int64(1001)}}}
	snapReadXRows = map[string]expr.Value{"rows": expr.ListValue{
		expr.MapValue{"a": expr.IntegerValue(1000)}, expr.MapValue{"a": expr.IntegerValue(1001)},
	}}
)

var snapReadShapes = []snapReadShape{
	{"equality/old-value", `MATCH (n:L {s: 'v0'}) RETURN count(n) AS c`, "NodeByIndexSeek", 1, 0, nil, nil},
	{"equality/new-value", `MATCH (n:L {s: 'x0'}) RETURN count(n) AS c`, "NodeByIndexSeek", 0, 1, nil, nil},
	{"key-set", `MATCH (n:L) WHERE n.s = 'v0' OR n.s = 'v1' RETURN count(n) AS c`, "NodeByIndexSeekSet", 2, 1, nil, nil},
	{"string-range", `MATCH (n:L) WHERE n.s >= 'v' AND n.s < 'w' RETURN count(n) AS c`, "NodeByIndexRangeScan", 10, 9, nil, nil},
	{"prefix", `MATCH (n:L) WHERE n.s STARTS WITH 'v' RETURN count(n) AS c`, "NodeByIndexRangeScan", 10, 9, nil, nil},
	{"numeric-range", `MATCH (n:L) WHERE n.p >= 1000 AND n.p < 2000 RETURN count(n) AS c`, "NodeByIndexRangeScan", 10, 9, nil, nil},
	{"intersection", `MATCH (n:L) WHERE n.s >= 'v' AND n.s < 'w' AND n.p >= 1000 AND n.p < 2000 RETURN count(n) AS c`, "NodeByIndexRangeScan", 10, 9, nil, nil},
	{"index-nested-loop", `UNWIND $rows AS r MATCH (b:L) WHERE b.p = r.a RETURN count(b) AS c`, "IndexNestedLoopJoin", 2, 1, snapReadRows, snapReadXRows},
}

// snapReadTxCount runs q in tx and returns its single count.
func snapReadTxCount(t *testing.T, tx *ExplicitTx, q string, params map[string]any) int64 {
	t.Helper()
	res, err := tx.ExecAny(q, params)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = res.Close() }()
	n := snapReadCountOf(res)
	if err := res.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// snapReadCountOf returns the single count column of res, or -1 when it has none.
func snapReadCountOf(res *Result) int64 {
	var n int64 = -1
	for res.Next() {
		switch v := res.Record()["c"].(type) {
		case int64:
			n = v
		case int:
			n = int64(v)
		case expr.IntegerValue:
			n = int64(v)
		}
	}
	return n
}

// snapReadCount runs q autocommit and returns its single count.
func snapReadCount(t *testing.T, eng *Engine, q string, params map[string]any) int64 {
	t.Helper()
	res, err := eng.RunAny(context.Background(), q, params)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = res.Close() }()
	n := snapReadCountOf(res)
	if err := res.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// runSnapReadShapes opens a reader of the given kind, lets the peer commit, and
// returns each shape's count in the reader's snapshot.
func runSnapReadShapes(t *testing.T, eng *Engine, readOnly bool) (got []int64) {
	t.Helper()
	ctx := context.Background()
	var tx *ExplicitTx
	var err error
	if readOnly {
		tx, err = eng.BeginReadTx(ctx)
	} else {
		tx, err = eng.BeginTx(ctx)
	}
	mustNoErr(t, err)
	defer func() { _ = tx.Rollback() }()
	// The reader's snapshot holds t0 at s = 'v0', p = 1000; the peer's commit
	// lands after it.
	commitStateExec(t, eng, snapReadPeer)
	for _, sh := range snapReadShapes {
		got = append(got, snapReadTxCount(t, tx, sh.q, sh.params))
	}
	return got
}

// TestIndexSnapshotRead_PeerCommitAfterSnapshot is the rmp #2937 reproduction
// over every MATCH access path that reads a property index, on both wirings and
// both kinds of explicit transaction. Before the fix the equality seek returned
// 0 for the value the snapshot holds and 1 for the value it does not, and every
// other path lost t0.
func TestIndexSnapshotRead_PeerCommitAfterSnapshot(t *testing.T) {
	for _, w := range snapReadWirings {
		for _, kind := range []struct {
			name     string
			readOnly bool
		}{{"BeginReadTx", true}, {"BeginTx", false}} {
			t.Run(w.name+"/"+kind.name, func(t *testing.T) {
				eng := newSnapReadEngine(t, snapReadSeed(t), snapReadDDL...)
				// The access path each shape is meant to exercise is the one planned.
				for _, sh := range snapReadShapes {
					plan, err := eng.Explain(sh.q, sh.xparams)
					mustNoErr(t, err)
					if !strings.Contains(plan, sh.op) {
						t.Fatalf("%s: the plan does not use %s, so this shape tests nothing:\n%s", sh.name, sh.op, plan)
					}
				}
				inljBefore := indexNestedLoopBuildCount.Load()
				intersectBefore := indexIntersectBuildCount.Load()
				got := runSnapReadShapes(t, eng, kind.readOnly)
				for i, sh := range snapReadShapes {
					if got[i] != sh.want {
						t.Errorf("%s: %d rows at the reader's snapshot, want %d: the index described the peer's commit", sh.name, got[i], sh.want)
					}
				}
				if indexNestedLoopBuildCount.Load() == inljBefore {
					t.Error("the index nested-loop join was not built inside the transaction")
				}
				if indexIntersectBuildCount.Load() == intersectBefore {
					t.Error("the index intersection was not built inside the transaction")
				}
			})
		}
	}
}

// TestIndexSnapshotRead_ProofHoldsServesTheIndex pins that, with no commit after
// the reader's snapshot, every shape answers the snapshot's rows.
func TestIndexSnapshotRead_ProofHoldsServesTheIndex(t *testing.T) {
	for _, w := range snapReadWirings {
		t.Run(w.name, func(t *testing.T) {
			eng := newSnapReadEngine(t, snapReadSeed(t), snapReadDDL...)
			tx, err := eng.BeginReadTx(context.Background())
			mustNoErr(t, err)
			defer func() { _ = tx.Rollback() }()
			// With no peer commit the graph is the snapshot every shape's want describes.
			for _, sh := range snapReadShapes {
				if got := snapReadTxCount(t, tx, sh.q, sh.params); got != sh.want {
					t.Errorf("%s: %d rows, want %d", sh.name, got, sh.want)
				}
			}
		})
	}
}

// snapStressKeys is the value domain the stress writers move their nodes across.
const snapStressKeys = 8

// snapStressMinCompared is the number of seek-versus-scan comparisons each
// stress run makes before it stops: as many as two reader passes, of 12
// comparisons each, make. A count, not a window, so a loaded host slows the run instead of
// leaving it with no comparison (rmp #3598). With the seek made to read the
// newest state instead of the snapshot, 68 % or more of the comparisons
// mismatched in every run measured under -race (90 to 125 of 120 to 144), so
// 24 comparisons still detect it.
const snapStressMinCompared = 24

// snapStressDeadline only bounds a run that cannot reach its comparisons; a
// loaded host at GOMAXPROCS 1 under -race needs about a minute per 100
// comparisons at 64 writers.
const snapStressDeadline = 10 * time.Minute

// runSnapReadStress drives writers autocommit writers, each moving its own two
// :L nodes across snapStressKeys string keys and 64 integer values, against four
// readers that each hold a read snapshot across at least one commit and compare,
// in that snapshot, every equality seek and a set of range seeks with the label
// scan the index replaces. It returns the comparisons made and the mismatches.
// The run ends once minCompared comparisons are made, or at the first mismatch
// when stopOnMismatch is set: a negative control has its answer then. It fails
// t when snapStressDeadline passes first.
func runSnapReadStress(t *testing.T, eng *Engine, writers int, minCompared int64, stopOnMismatch bool) (compared, mismatched int64) {
	t.Helper()
	ctx := context.Background()
	var commits atomic.Int64
	stop := make(chan struct{})
	found := make(chan struct{})
	var foundOnce sync.Once
	enough := make(chan struct{})
	var enoughOnce sync.Once
	mismatch := func(mis *atomic.Int64) {
		mis.Add(1)
		if stopOnMismatch {
			foundOnce.Do(func() { close(found) })
		}
	}
	var wg sync.WaitGroup
	var firstErr atomic.Pointer[error]
	failed := make(chan struct{})
	fail := func(err error) {
		if firstErr.CompareAndSwap(nil, &err) {
			close(failed)
		}
	}
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(w), 2937)) //nolint:gosec // a reproducible workload, not a secret
			for {
				select {
				case <-stop:
					return
				default:
				}
				tag := fmt.Sprintf("w%d_%d", w, r.IntN(2))
				res, err := eng.RunAny(ctx, `MATCH (n:L {tag: $t}) SET n.s = $s, n.p = $p`, map[string]any{
					"t": tag, "s": fmt.Sprintf("k%d", r.IntN(snapStressKeys)), "p": int64(r.IntN(64)),
				})
				if err == nil {
					for res.Next() {
					}
					err = res.Err()
					_ = res.Close()
				}
				if errors.Is(err, mvcc.ErrSerializationConflict) {
					// An autocommit statement with no session may not see this
					// writer's own previous commit yet; the write is simply retried.
					continue
				}
				if err != nil {
					fail(err)
					return
				}
				commits.Add(1)
				// On one processor a reader that lost it waits for a turn behind all the
				// writers, and the versions it must read past grow meanwhile, until its
				// snapshot is refused: 24 comparisons took up to 50,000 commits.
				runtime.Gosched()
			}
		}(w)
	}
	var cmp, mis, revoked atomic.Int64
	for rd := 0; rd < 4; rd++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				tx, err := eng.BeginReadTx(ctx)
				if err != nil {
					fail(err)
					return
				}
				// Hold the snapshot across at least one peer commit.
				c0 := commits.Load()
				for commits.Load() == c0 {
					select {
					case <-stop:
						_ = tx.Rollback()
						return
					default:
						runtime.Gosched()
					}
				}
				count := func(q string, params map[string]any) (int64, error) {
					res, err := tx.ExecAny(q, params)
					if err != nil {
						return 0, err
					}
					defer func() { _ = res.Close() }()
					return snapReadCountOf(res), res.Err()
				}
				// compare counts the rows of a seek and of the scan it replaces, and
				// reports whether the snapshot can be read on. One that has kept too many
				// versions from the purge is refused: that comparison does not count, and
				// the reader begins again at a new snapshot.
				compare := func(seek, scan string, params map[string]any) bool {
					n, err := count(seek, params)
					var want int64
					if err == nil {
						want, err = count(scan, params)
					}
					if errors.Is(err, mvcc.ErrSnapshotTooOld) {
						revoked.Add(1)
						return false
					}
					if err != nil {
						fail(err)
						return false
					}
					if n != want {
						mismatch(&mis)
					}
					if cmp.Add(1) >= minCompared {
						enoughOnce.Do(func() { close(enough) })
						return false
					}
					return true
				}
				readable := true
				for k := 0; k < snapStressKeys && readable; k++ {
					readable = compare(`MATCH (n:L {s: $k}) RETURN count(n) AS c`,
						`MATCH (n:L) WHERE n.s + '' = $k RETURN count(n) AS c`,
						map[string]any{"k": fmt.Sprintf("k%d", k)})
				}
				for lo := int64(0); lo < 64 && readable; lo += 16 {
					readable = compare(`MATCH (n:L) WHERE n.p >= $lo AND n.p < $hi RETURN count(n) AS c`,
						`MATCH (n:L) WHERE n.p + 0 >= $lo AND n.p + 0 < $hi RETURN count(n) AS c`,
						map[string]any{"lo": lo, "hi": lo + 8})
				}
				_ = tx.Rollback()
			}
		}()
	}
	timedOut := false
	select {
	case <-enough:
	case <-found:
	case <-failed:
	case <-time.After(snapStressDeadline):
		timedOut = true
	}
	close(stop)
	wg.Wait()
	if p := firstErr.Load(); p != nil {
		t.Fatalf("stress: %v", *p)
	}
	t.Logf("%d commits, %d snapshots too old", commits.Load(), revoked.Load())
	if timedOut {
		t.Fatalf("stress: %d of %d comparisons in %v, %d snapshots too old", cmp.Load(), minCompared, snapStressDeadline, revoked.Load())
	}
	return cmp.Load(), mis.Load()
}

// snapStressSeed is 512 fillers outside every stressed value and two nodes per
// writer, all starting at s = 'k0', p = 0.
func snapStressSeed(t *testing.T, writers int) func(g *lpg.Graph[string, float64]) {
	return func(g *lpg.Graph[string, float64]) {
		for i := 0; i < 512; i++ {
			snapReadNode(t, g, fmt.Sprintf("f%d", i), fmt.Sprintf("f%03d", i), int64(10000+i))
		}
		for w := 0; w < writers; w++ {
			for j := 0; j < 2; j++ {
				snapReadNode(t, g, fmt.Sprintf("w%d_%d", w, j), "k0", 0)
			}
		}
	}
}

var snapStressDDL = []string{
	"CREATE INDEX FOR (n:L) ON (n.s)",
	"CREATE INDEX FOR (n:L) ON (n.p) OPTIONS {indexType: 'btree'}",
}

// TestIndexSnapshotRead_SeekVsScanStress is the differential under concurrency:
// every seek must equal the label scan in the same snapshot, at 8 and at 64
// writers, on both wirings.
func TestIndexSnapshotRead_SeekVsScanStress(t *testing.T) {
	t.Parallel() // it compares rows, not the build counters
	for _, w := range snapReadWirings {
		for _, writers := range []int{8, 64} {
			t.Run(fmt.Sprintf("%s/writers=%d", w.name, writers), func(t *testing.T) {
				eng := newSnapReadEngine(t, snapStressSeed(t, writers), snapStressDDL...)
				compared, mismatched := runSnapReadStress(t, eng, writers, snapStressMinCompared, false)
				t.Logf("compared %d, mismatched %d", compared, mismatched)
				if mismatched != 0 {
					t.Errorf("%d of %d seeks disagreed with the label scan in the same snapshot", mismatched, compared)
				}
			})
		}
	}
}

// TestUnboundIndex_NeverServesARead is rmp #2938: an index registered through the
// Go API without a binding is maintained by nothing, so no MATCH access path may
// read it. Before the fix an empty unbound hash index under the auto-generated
// name, or under any other name, made the equality seek return 0 rows for a value
// the label scan found.
func TestUnboundIndex_NeverServesARead(t *testing.T) {
	for _, w := range snapReadWirings {
		for _, name := range []string{"l_s_hash", "custom_unbound"} {
			t.Run(w.name+"/"+name, func(t *testing.T) {
				eng := newSnapReadEngine(t, snapReadSeed(t))
				mgr := eng.idxMgr
				mustNoErr(t, mgr.CreateIndex(name, indexhash.New[string]()))
				mustNoErr(t, mgr.CreateIndex(name+"_btree", indexbtree.New[string]()))
				for _, q := range []string{
					`MATCH (n:L {s: 'v3'}) RETURN count(n) AS c`,
					`MATCH (n:L) WHERE n.s = 'v3' OR n.s = 'v4' RETURN count(n) AS c`,
					`MATCH (n:L) WHERE n.s STARTS WITH 'v' RETURN count(n) AS c`,
				} {
					plan, err := eng.Explain(q, nil)
					mustNoErr(t, err)
					if strings.Contains(plan, "NodeByIndex") {
						t.Errorf("%s plans an index read over an unbound index:\n%s", q, plan)
					}
				}
				// Written through the engine after the registration: the unbound
				// index is not told, and no read may depend on it.
				commitStateExec(t, eng, `CREATE (:L {tag: 'new', s: 'v3'})`)
				if c := commitStateCount(t, eng, `MATCH (n:L {s: 'v3'}) RETURN count(n) AS c`); c != 2 {
					t.Errorf("MATCH (n:L {s: 'v3'}) returned %d rows, want 2", c)
				}
				if c := commitStateCount(t, eng, `MATCH (n:L) WHERE n.s STARTS WITH 'v' RETURN count(n) AS c`); c != 11 {
					t.Errorf("the prefix match returned %d rows, want 11", c)
				}
			})
		}
	}
}
