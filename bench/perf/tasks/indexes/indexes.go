// Package indexes is the benchmark task family of the secondary indexes and
// the planner statistics: build, seek, scan and maintenance cost of every
// index kind in graph/index (label, hash, btree, bsi, count, relprop) and of
// graph/index/stats.
//
// Responsibility: measure the index structures against one deterministic
// in-memory graph and prove every answer correct. IndexOpen builds the graph
// and, outside any timed region, the naive scan-and-filter answer of every
// query in a fixed table of queryTable queries; a seek picks its query from
// (seed, Worker.Index, Worker.Iter) and fails the run unless its result digest
// equals the naive one (Lucene §11 #19). IndexBuild is a backfill: its timed
// region scans the graph (node labels and property v, relationship handles,
// types and property w, read through graph/lpg) and inserts every entry.
// IndexedWrite measures a property
// write with the indexes maintained through the index.Manager fan-out against
// the same write without it, as an in-script A/B (Lucene §11 #10,
// conf/english-porter-comparison.alg). The Cypher planner's use of the indexes
// belongs to the Cypher families.
//
// Concurrency: task instances are per worker (perf.Task). The run state is
// shared through the RunContext and safe for concurrent use: the graph and
// every index type are safe for concurrent use, the index pointers and the
// naive answer tables are guarded by a mutex, and the tables are rebuilt only
// in Setup, outside the timed region, after a write task marked them stale.
package indexes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/bsi"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/btree"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/hash"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/label"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/relprop"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// The engine property perf.PropScale sets the graph size: tiny (2 048 nodes),
// small (32 768) or large (262 144), each with IndexOpen's degree.

// Sentinel errors.
var (
	// ErrNoState is returned by a task that runs before IndexOpen.
	ErrNoState = errors.New("indexes: no graph: run IndexOpen first")
	// ErrNotBuilt is returned by a task whose index IndexBuild has not built.
	ErrNotBuilt = errors.New("indexes: index not built")
	// ErrVerify is wrapped by every verification failure.
	ErrVerify = errors.New("indexes: verification failed")
)

// Index kinds accepted by IndexBuild.
const (
	kindLabel   = "label"
	kindHash    = "hash"
	kindBTree   = "btree"
	kindBSI     = "bsi"
	kindCount   = "count"
	kindRelProp = "relprop"
	kindStats   = "stats"
)

// Graph vocabulary.
const (
	labelItem  = "Item"
	labelOther = "Other"
	relLink    = "LINK"
	propV      = "v"
	propW      = "w"
	maxW       = 100
)

// queryTable is the number of queries of each table; histBuckets is the
// statistics histogram's target bucket count, as the Cypher layer's.
const (
	queryTable  = 256
	histBuckets = 256
	mcvK        = 32
)

func scaleNodes(scale string) (int, error) {
	switch scale {
	case perf.ScaleTiny:
		return 1 << 11, nil
	case perf.ScaleSmall:
		return 1 << 15, nil
	case perf.ScaleLarge:
		return 1 << 18, nil
	}
	return 0, fmt.Errorf("indexes: %s %q is not tiny, small or large", perf.PropScale, scale)
}

// mix is the splitmix64 finaliser.
func mix(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	return x ^ x>>31
}

// bitmapDigest is the order-free digest of a node-id set.
func bitmapDigest(bm *roaring64.Bitmap) uint64 {
	var d uint64
	it := bm.Iterator()
	for it.HasNext() {
		d += mix(it.Next())
	}
	return d
}

// edge is one generated relationship instance.
type edge struct {
	h        uint64
	src, dst graph.NodeID
	srcItem  bool
	dstItem  bool
	w        int64
}

// pair is one stored (start, end) pair.
type pair struct{ src, dst graph.NodeID }

// rng is an inclusive integer interval.
type rng struct{ lo, hi int64 }

// countQuery is one count-store question.
type countQuery struct {
	kind     count.Kind
	a, b     uint32
	dir      count.Direction
	srcItem  bool // KindD Out / KindT: the source label is Item
	dstItem  bool // KindD In / KindT: the target label is Item
	expected int64
}

// tables are the naive answers of every query, computed from the graph.
type tables struct {
	v        []int64 // per node, in ids order
	itemSet  *roaring64.Bitmap
	expEq    [queryTable]uint64
	expRange [queryTable]uint64
	expSum   [queryTable]int64
	expRel   [queryTable]uint64
	expLE    [queryTable]float64 // exact selectivity of v <= ranges[q].hi among Item nodes
	ndv      int
	sum      int64
}

// state is the run state. Safe for concurrent use (see the package
// documentation).
type state struct {
	g      *lpg.Graph[string, float64]
	seed   uint64
	ids    []graph.NodeID
	item   []bool
	edges  []edge
	pairs  []pair
	card   int64
	lItem  uint32
	lOther uint32
	rLink  uint32
	pV     uint32
	pW     uint32
	eqVals [queryTable]int64
	ranges [queryTable]rng
	wRange [queryTable]rng
	countQ []countQuery
	mgr    *index.Manager

	stale atomic.Bool
	mu    sync.Mutex
	tab   *tables
	lab   *label.Index
	hsh   *hash.Index[int64]
	bt    *btree.Index[float64]
	bs    *bsi.Index
	cnt   *count.Store
	rel   *relprop.Index
	st    *stats.Collector[int64]
	hll   *stats.HLL
}

// Close releases the graph's background vacuum.
func (s *state) Close() error { return s.g.Close() }

// curTables returns the naive answers, rebuilding them first when a write
// marked them stale. It runs in Setup, outside the timed region.
func (s *state) curTables() *tables {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tab == nil || s.stale.Load() {
		s.stale.Store(false)
		s.tab = s.computeTables()
	}
	return s.tab
}

func (s *state) value(id graph.NodeID) (int64, bool) {
	pv, ok := s.g.NodePropertyByIDAsOf(id, propV, nil)
	if !ok {
		return 0, false
	}
	return pv.Int64()
}

// computeTables scans the whole graph and answers every query naively.
func (s *state) computeTables() *tables {
	t := &tables{v: make([]int64, len(s.ids)), itemSet: roaring64.New()}
	freq := make(map[int64]int)
	for i, id := range s.ids {
		t.v[i], _ = s.value(id)
		if s.item[i] {
			t.itemSet.Add(uint64(id))
			freq[t.v[i]]++
			t.sum += t.v[i]
		}
	}
	t.ndv = len(freq)
	items := float64(t.itemSet.GetCardinality())
	for q := range queryTable {
		eq, r := s.eqVals[q], s.ranges[q]
		var le int
		for i, id := range s.ids {
			if !s.item[i] {
				continue
			}
			v := t.v[i]
			if v == eq {
				t.expEq[q] += mix(uint64(id))
			}
			if v >= r.lo && v <= r.hi {
				t.expRange[q] += mix(uint64(id))
				t.expSum[q] += v
			}
			if v <= r.hi {
				le++
			}
		}
		t.expLE[q] = float64(le) / items
		wr := s.wRange[q]
		for _, e := range s.edges {
			if e.w >= wr.lo && e.w <= wr.hi {
				t.expRel[q] += mix(e.h)
			}
		}
	}
	return t
}

// pick returns the query index of worker w's next execution of a task salted
// by salt.
func (s *state) pick(w perf.Worker, salt uint64) int {
	return int(mix(s.seed^salt^uint64(w.Index)<<40^uint64(w.Iter)) % queryTable) //nolint:gosec // G115: bit patterns; result < queryTable
}

// open builds the graph: n nodes "n<i>" (Item, or Other for every fourth), v
// uniform in [0, n/8), and degree LINK relationships per node with a
// per-handle type and an integer w uniform in [0, 100), written in batched
// versioned transactions.
func open(ctx context.Context, n, degree int, seed uint64) (*state, error) {
	g := lpg.New[string, float64](adjlist.Config{})
	s := &state{g: g, seed: seed, card: max(int64(n/8), 3), mgr: index.NewManager()}
	ok := false
	defer func() {
		if !ok {
			_ = g.Close() // the open failed; its error is the one returned
		}
	}()
	r := rand.New(rand.NewPCG(seed, 0x1D3E5)) //nolint:gosec // G404: pinned PRNG for benchmark determinism
	keys := make([]string, n)
	vals := make([]int64, n)
	s.item = make([]bool, n)
	for i := range n {
		keys[i] = "n" + strconv.Itoa(i)
		vals[i] = r.Int64N(s.card)
		s.item[i] = i%4 != 3
	}
	type edgeSpec struct {
		src, dst int
		w        int64
	}
	specs := make([]edgeSpec, 0, n*degree)
	for i := range n {
		for range degree {
			specs = append(specs, edgeSpec{i, r.IntN(n), r.Int64N(maxW)})
		}
	}
	handles := make([]uint64, len(specs))
	const batch = 4096
	for lo := 0; lo < n; lo += batch {
		hi := min(lo+batch, n)
		if err := apply(ctx, g, func(wv lpg.WriteView[string, float64]) error {
			for i := lo; i < hi; i++ {
				lab := labelItem
				if !s.item[i] {
					lab = labelOther
				}
				if err := errors.Join(wv.AddNode(keys[i]), wv.SetNodeLabel(keys[i], lab), wv.SetNodeProperty(keys[i], propV, lpg.Int64Value(vals[i]))); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	for lo := 0; lo < len(specs); lo += batch {
		hi := min(lo+batch, len(specs))
		if err := apply(ctx, g, func(wv lpg.WriteView[string, float64]) error {
			for j := lo; j < hi; j++ {
				e := specs[j]
				src, dst := keys[e.src], keys[e.dst]
				h, err := wv.AddEdgeH(src, dst, 1)
				if err != nil {
					return err
				}
				handles[j] = h
				if err := errors.Join(wv.SetEdgeLabelByHandle(src, dst, h, relLink), wv.SetEdgePropertyByHandle(src, dst, h, propW, lpg.Int64Value(e.w))); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	mapper := g.AdjList().Mapper()
	s.ids = make([]graph.NodeID, n)
	for i, k := range keys {
		id, found := mapper.Lookup(k)
		if !found {
			return nil, fmt.Errorf("indexes: node %s not interned", k)
		}
		s.ids[i] = id
	}
	s.edges = make([]edge, len(specs))
	seen := make(map[pair]struct{}, len(specs))
	for j, e := range specs {
		p := pair{s.ids[e.src], s.ids[e.dst]}
		s.edges[j] = edge{h: handles[j], src: p.src, dst: p.dst, srcItem: s.item[e.src], dstItem: s.item[e.dst], w: e.w}
		if _, dup := seen[p]; !dup {
			seen[p] = struct{}{}
			s.pairs = append(s.pairs, p)
		}
	}
	if err := s.intern(); err != nil {
		return nil, err
	}
	s.queries(r)
	ok = true
	return s, nil
}

// apply runs fn in one versioned transaction, abandoning it on any error.
func apply(ctx context.Context, g *lpg.Graph[string, float64], fn func(lpg.WriteView[string, float64]) error) error {
	return g.ApplyVersionedCtx(ctx, func(tx lpg.WriteTx) error {
		err := fn(g.Writer(tx))
		if err == nil {
			err = tx.Err()
		}
		if err != nil {
			tx.Abandon()
		}
		return err
	})
}

func (s *state) intern() error {
	reg, keys := s.g.Registry(), s.g.PropertyKeys()
	li, err1 := reg.Intern(labelItem)
	lo, err2 := reg.Intern(labelOther)
	rl, err3 := reg.Intern(relLink)
	pv, err4 := keys.Intern(propV)
	pw, err5 := keys.Intern(propW)
	if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
		return err
	}
	s.lItem, s.lOther, s.rLink, s.pV, s.pW = uint32(li), uint32(lo), uint32(rl), uint32(pv), uint32(pw)
	return nil
}

// queries draws the fixed query tables and answers the count-store table.
func (s *state) queries(r *rand.Rand) {
	for q := range queryTable {
		s.eqVals[q] = r.Int64N(s.card)
		lo := r.Int64N(s.card)
		s.ranges[q] = rng{lo, min(lo+1+r.Int64N(max(s.card/16, 1)), s.card-1)}
		wl := r.Int64N(maxW)
		s.wRange[q] = rng{wl, min(wl+r.Int64N(10), maxW-1)}
	}
	labels := []struct {
		id   uint32
		item bool
	}{{s.lItem, true}, {s.lOther, false}}
	s.countQ = append(s.countQ, countQuery{kind: count.KindE})
	for _, a := range labels {
		s.countQ = append(s.countQ,
			countQuery{kind: count.KindD, a: a.id, dir: count.Out, srcItem: a.item},
			countQuery{kind: count.KindD, a: a.id, dir: count.In, dstItem: a.item})
		for _, b := range labels {
			s.countQ = append(s.countQ, countQuery{kind: count.KindT, a: a.id, b: b.id, srcItem: a.item, dstItem: b.item})
		}
	}
	for i := range s.countQ {
		q := &s.countQ[i]
		for _, e := range s.edges {
			switch {
			case q.kind == count.KindE,
				q.kind == count.KindD && q.dir == count.Out && e.srcItem == q.srcItem,
				q.kind == count.KindD && q.dir == count.In && e.dstItem == q.dstItem,
				q.kind == count.KindT && e.srcItem == q.srcItem && e.dstItem == q.dstItem:
				q.expected++
			}
		}
	}
}

// task adapts closures to perf.Task; nil setup and teardown do nothing.
type task struct {
	setup func(context.Context, *perf.RunContext) error
	// setupWorker, when non-nil, replaces setup and receives the execution's
	// Worker (perf.WorkerSetup).
	setupWorker func(context.Context, *perf.RunContext, perf.Worker) error
	do          func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error)
	// verify, when non-nil, digests and checks the output after the clock
	// stops (perf.Verifier); nil keeps Do's digest.
	verify   func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error)
	teardown func(context.Context, *perf.RunContext, perf.Result) error
}

var (
	_ perf.WorkerSetup = (*task)(nil)
	_ perf.Verifier    = (*task)(nil)
)

func (t *task) Setup(ctx context.Context, rc *perf.RunContext) error {
	return t.SetupWorker(ctx, rc, perf.Worker{Width: 1})
}

func (t *task) SetupWorker(ctx context.Context, rc *perf.RunContext, w perf.Worker) error {
	switch {
	case t.setupWorker != nil:
		return t.setupWorker(ctx, rc, w)
	case t.setup != nil:
		return t.setup(ctx, rc)
	}
	return nil
}

func (t *task) Do(ctx context.Context, rc *perf.RunContext, w perf.Worker) (perf.Result, error) {
	return t.do(ctx, rc, w)
}

func (t *task) Verify(ctx context.Context, rc *perf.RunContext, w perf.Worker, res perf.Result) (uint64, error) {
	if t.verify == nil {
		return res.Digest, nil
	}
	return t.verify(ctx, rc, w, res)
}

func (t *task) Teardown(ctx context.Context, rc *perf.RunContext, res perf.Result) error {
	if t.teardown == nil {
		return nil
	}
	return t.teardown(ctx, rc, res)
}

// family holds the state key of one registry.
type family struct {
	key perf.StateKey[*state]
}

func (f *family) get(rc *perf.RunContext) (*state, error) {
	s, ok := f.key.Get(rc)
	if !ok {
		return nil, ErrNoState
	}
	return s, nil
}

var allPackages = []string{
	"graph/index", "graph/index/bsi", "graph/index/btree", "graph/index/count",
	"graph/index/hash", "graph/index/label", "graph/index/relprop", "graph/index/stats",
}

// Register declares the family's property and task types.
func Register(reg *perf.Registry) error {
	f := &family{key: perf.NewStateKey[*state]("indexes.graph")}
	kindParam := func(def string) []perf.ParamSpec {
		return []perf.ParamSpec{{Name: "kind", Kind: perf.KindString, Default: def, Doc: "index kind"}}
	}
	return errors.Join(
		reg.Register(&perf.TaskType{
			Name: "IndexOpen", Unit: "node", Fixture: true, Packages: []string{"graph/lpg", "graph/index"},
			Params: []perf.ParamSpec{{Name: "degree", Kind: perf.KindInt, Default: "4", Doc: "LINK relationships per node"}},
			New:    f.newOpen,
		}),
		reg.Register(&perf.TaskType{
			Name: "IndexBuild", Unit: "entry", Packages: allPackages,
			Params: []perf.ParamSpec{{Name: "kind", Kind: perf.KindString, Required: true, Doc: "label, hash, btree, bsi, count, relprop or stats"}},
			New:    f.newBuild,
		}),
		reg.Register(&perf.TaskType{Name: "SeekEq", Unit: "query", Packages: []string{"graph/index/hash", "graph/index/btree"}, Params: kindParam(kindHash), New: f.newSeekEq}),
		reg.Register(&perf.TaskType{Name: "SeekRange", Unit: "query", Packages: []string{"graph/index/btree", "graph/index/bsi"}, Params: kindParam(kindBTree), New: f.newSeekRange}),
		reg.Register(&perf.TaskType{Name: "BSISum", Unit: "query", Packages: []string{"graph/index/bsi"}, New: f.newBSISum}),
		reg.Register(&perf.TaskType{Name: "LabelScan", Unit: "node", Packages: []string{"graph/index/label"}, New: f.newLabelScan}),
		reg.Register(&perf.TaskType{Name: "CountLookup", Unit: "query", Packages: []string{"graph/index/count"}, New: f.newCountLookup}),
		reg.Register(&perf.TaskType{Name: "RelPropSeek", Unit: "query", Packages: []string{"graph/index/relprop"}, New: f.newRelPropSeek}),
		reg.Register(&perf.TaskType{Name: "StatsEstimate", Unit: "query", Packages: []string{"graph/index/stats"}, New: f.newStatsEstimate}),
		reg.Register(&perf.TaskType{
			Name: "IndexedWrite", Unit: "write", Packages: []string{"graph/index", "graph/lpg"},
			Params: []perf.ParamSpec{{Name: "indexes", Kind: perf.KindBool, Default: "true", Doc: "maintain the built indexes through the index.Manager fan-out"}},
			New:    f.newIndexedWrite,
		}),
		reg.Register(&perf.TaskType{Name: "IndexVerify", Unit: "check", Packages: allPackages, New: f.newVerify}),
	)
}

func (f *family) newOpen(p perf.Params) (perf.Task, error) {
	degree, err := p.Int("degree")
	if err != nil {
		return nil, err
	}
	if degree < 1 {
		return nil, fmt.Errorf("indexes: degree must be >= 1, got %d", degree)
	}
	// Do builds the graph and registers the state; verify, after the clock
	// stops, takes its logical fingerprint (the digest) and annotates it.
	var s *state
	var n int
	return &task{
		do: func(ctx context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
			scale, err := rc.PropStr(perf.PropScale)
			if err != nil {
				return perf.Result{}, err
			}
			if n, err = scaleNodes(scale); err != nil {
				return perf.Result{}, err
			}
			seed, err := rc.Seed()
			if err != nil {
				return perf.Result{}, err
			}
			if s, err = open(ctx, n, int(degree), seed); err != nil {
				return perf.Result{}, err
			}
			if err := f.key.Put(rc, s); err != nil {
				return perf.Result{}, errors.Join(err, s.Close())
			}
			return perf.Result{Count: int64(n)}, nil
		},
		verify: func(_ context.Context, rc *perf.RunContext, _ perf.Worker, _ perf.Result) (uint64, error) {
			logical, err := fixture.Logical(s.g)
			if err != nil {
				return 0, err
			}
			return logical, rc.Annotate("indexes/graph", map[string]any{"nodes": n, "edges": len(s.edges), "logical": strconv.FormatUint(logical, 16)})
		},
	}, nil
}

// propValue reads an int64 lpg.PropertyValue from a change payload.
func propValue(v any) (int64, bool) {
	pv, ok := v.(lpg.PropertyValue)
	if !ok {
		return 0, false
	}
	return pv.Int64()
}

func (s *state) eligible(id graph.NodeID) bool {
	return s.g.NodeExistsAsOf(id, nil) && s.g.HasNodeLabelByID(id, labelItem)
}

func (s *state) current(id graph.NodeID) (int64, bool) {
	if !s.eligible(id) {
		return 0, false
	}
	return s.value(id)
}

func (s *state) newHash() (*hash.Index[int64], error) {
	return hash.NewBound(hash.Binding[int64]{
		Project: propValue, Eligible: s.eligible, CurrentValue: s.current,
		Label: labelItem, Property: propV, LabelID: s.lItem, PropertyID: s.pV,
	})
}

func (s *state) newBTree() (*btree.Index[float64], error) {
	return btree.NewBound(btree.Binding[float64]{
		Project: func(v any) (float64, bool) {
			x, ok := propValue(v)
			return float64(x), ok
		},
		Eligible: s.eligible,
		CurrentValue: func(id graph.NodeID) (float64, bool) {
			x, ok := s.current(id)
			return float64(x), ok
		},
		Label: labelItem, Property: propV, LabelID: s.lItem, PropertyID: s.pV,
	})
}

func bsiState(x int64, ok bool) bsi.State {
	if !ok {
		return bsi.State{}
	}
	return bsi.State{V: x, Kind: bsi.Int}
}

func (s *state) newBSI() (*bsi.Index, error) {
	return bsi.New(bsi.Binding{
		Project:  func(v any) bsi.State { return bsiState(propValue(v)) },
		Eligible: s.eligible,
		Current:  func(id graph.NodeID) bsi.State { return bsiState(s.current(id)) },
		Label:    labelItem, Property: propV, LabelID: s.lItem, PropertyID: s.pV,
	})
}

// resolver lists every instance of a stored pair, read from the present, as
// the Cypher engine's relResolver does (cypher/rel_index.go).
func (s *state) resolver() relprop.Resolver {
	mapper := s.g.AdjList().Mapper()
	return func(start, end graph.NodeID, property string, fn func(relprop.Instance)) {
		sk, ok1 := mapper.Resolve(start)
		ek, ok2 := mapper.Resolve(end)
		if !ok1 || !ok2 {
			return
		}
		var buf [8]uint64
		for _, h := range s.g.AppendEdgeHandlesAsOf(sk, ek, buf[:0], nil) {
			in := relprop.Instance{Handle: h}
			if h != 0 {
				in.Types = s.g.EdgeLabelsByHandleIDAsOf(start, end, h, nil)
				if property != "" {
					if pv, has := s.g.EdgePropertyByHandleIDAsOf(start, end, h, property, nil); has {
						in.Value, in.HasValue = pv, true
					}
				}
			}
			fn(in)
		}
	}
}

func projectRel(v any) (str string, f float64, isStr, ok bool) {
	x, ok := propValue(v)
	return "", float64(x), false, ok
}

// newBuild builds one index kind from the graph (timed): a backfill that
// scans the graph's nodes (labels and property v, read through the graph) or
// relationships (handles, types and property w) and inserts every entry, as
// the Cypher index backfills do (cypher/index_binding.go, rel_index.go). It
// registers a bound kind with the manager and verifies the build against the
// naive tables in Teardown.
func (f *family) newBuild(p perf.Params) (perf.Task, error) {
	kind, err := p.Str("kind")
	if err != nil {
		return nil, err
	}
	switch kind {
	case kindLabel, kindHash, kindBTree, kindBSI, kindCount, kindRelProp, kindStats:
	default:
		return nil, fmt.Errorf("indexes: kind %q is not one of label, hash, btree, bsi, count, relprop, stats", kind)
	}
	var s *state
	return &task{
		setup: func(_ context.Context, rc *perf.RunContext) (err error) {
			s, err = f.get(rc)
			return err
		},
		do: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
			n, err := s.build(kind)
			return perf.Result{Count: n}, err
		},
		verify: func(_ context.Context, _ *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
			return mix(uint64(res.Count)) ^ uint64(len(kind)), nil //nolint:gosec // G115: n >= 0
		},
		teardown: func(context.Context, *perf.RunContext, perf.Result) error {
			return s.verify(kind, s.curTables())
		},
	}, nil
}

// register replaces the manager's subscriber named kind.
func (s *state) register(kind string, sub index.Subscriber) error {
	if err := s.mgr.DropIndex(kind); err != nil && !errors.Is(err, index.ErrIndexNotFound) {
		return err
	}
	return s.mgr.CreateIndex(kind, sub)
}

// nodeLabel returns the interned label of node id, read through the graph:
// the graph's nodes carry exactly one of Item and Other.
func (s *state) nodeLabel(id graph.NodeID) (lab uint32, item, ok bool) {
	s.g.ForEachNodeLabelByIDAsOf(id, nil, func(name string) {
		switch name {
		case labelItem:
			lab, item, ok = s.lItem, true, true
		case labelOther:
			lab, ok = s.lOther, true
		}
	})
	return lab, item, ok
}

// scanItems walks the graph's nodes in mapper order and calls fn with the
// property v of every Item node, read through the graph.
func (s *state) scanItems(fn func(id graph.NodeID, v int64)) {
	s.g.AdjList().Mapper().Walk(func(id graph.NodeID, _ string) bool {
		if _, item, _ := s.nodeLabel(id); item {
			if v, ok := s.value(id); ok {
				fn(id, v)
			}
		}
		return true
	})
}

// build builds kind from a scan of the graph and returns its entry count.
func (s *state) build(kind string) (int64, error) {
	var n int64
	switch kind {
	case kindLabel:
		x := label.NewIndex()
		s.g.AdjList().Mapper().Walk(func(id graph.NodeID, _ string) bool {
			if lab, _, ok := s.nodeLabel(id); ok {
				x.Add(lab, id)
				n++
			}
			return true
		})
		s.mu.Lock()
		s.lab = x
		s.mu.Unlock()
		return n, nil
	case kindHash:
		x, err := s.newHash()
		if err != nil {
			return 0, err
		}
		s.scanItems(func(id graph.NodeID, v int64) {
			x.Insert(v, id)
			n++
		})
		s.mu.Lock()
		s.hsh = x
		s.mu.Unlock()
		return n, s.register(kind, x)
	case kindBTree:
		x, err := s.newBTree()
		if err != nil {
			return 0, err
		}
		vals := make([]float64, 0, len(s.ids))
		nodes := make([]graph.NodeID, 0, len(s.ids))
		s.scanItems(func(id graph.NodeID, v int64) {
			vals = append(vals, float64(v))
			nodes = append(nodes, id)
		})
		if err := x.BulkLoad(vals, nodes); err != nil {
			return 0, err
		}
		s.mu.Lock()
		s.bt = x
		s.mu.Unlock()
		return int64(len(nodes)), s.register(kind, x)
	case kindBSI:
		x, err := s.newBSI()
		if err != nil {
			return 0, err
		}
		ids := make([]graph.NodeID, 0, len(s.ids))
		sts := make([]bsi.State, 0, len(s.ids))
		s.scanItems(func(id graph.NodeID, v int64) {
			ids = append(ids, id)
			sts = append(sts, bsi.State{V: v, Kind: bsi.Int})
		})
		x.Load(ids, sts)
		s.mu.Lock()
		s.bs = x
		s.mu.Unlock()
		return int64(len(ids)), s.register(kind, x)
	case kindCount:
		return s.buildCount(), nil
	case kindRelProp:
		x := relprop.New(relprop.KindBTree, relprop.Binding{
			Project: projectRel, Resolve: s.resolver(),
			Type: relLink, Property: propW, TypeID: s.rLink, PropertyID: s.pW,
		})
		resolve := s.resolver()
		seen := make(map[graph.NodeID]struct{}, 8)
		s.g.AdjList().Mapper().Walk(func(dst graph.NodeID, _ string) bool {
			clear(seen)
			for _, src := range s.g.InNeighbourIDsAsOf(dst, nil) {
				if _, dup := seen[src]; !dup {
					seen[src] = struct{}{}
					x.Reconcile(src, dst, resolve)
				}
			}
			// The in-neighbour list does not carry a self-loop; reconcile the
			// node with itself as the Cypher backfill does (cypher/rel_index.go).
			if _, dup := seen[dst]; !dup {
				x.Reconcile(dst, dst, resolve)
			}
			return true
		})
		s.mu.Lock()
		s.rel = x
		s.mu.Unlock()
		return x.Count(), s.register(kind, x)
	default: // kindStats
		return s.buildStats(), nil
	}
}

// buildCount builds the count store from the graph: one pass over the nodes
// for their labels, then one over every relationship handle for its types.
func (s *state) buildCount() int64 {
	x := count.New(0)
	labels := make(map[graph.NodeID]uint32, len(s.ids))
	s.g.AdjList().Mapper().Walk(func(id graph.NodeID, _ string) bool {
		if lab, _, ok := s.nodeLabel(id); ok {
			labels[id] = lab
		}
		return true
	})
	var n int64
	s.g.WalkEdgeHandlesAsOf(nil, func(e lpg.EdgeHandleTriple) bool {
		a, b := labels[e.Src], labels[e.Dst]
		for _, typ := range s.g.EdgeLabelsByHandleIDAsOf(e.Src, e.Dst, e.Handle, nil) {
			if typ != relLink {
				continue
			}
			x.Apply(count.EDelta(s.rLink, 1))
			x.Apply(count.DDelta(a, s.rLink, count.Out, 1))
			x.Apply(count.DDelta(b, s.rLink, count.In, 1))
			x.Apply(count.TDelta(a, s.rLink, b, 1))
			n++
		}
		return true
	})
	s.mu.Lock()
	s.cnt = x
	s.mu.Unlock()
	return n
}

// buildStats builds the planner statistics of (Item, v) from a scan of the
// graph: an HLL over the values, the exact top-k most common values and an
// equi-depth histogram whose heavy values are the MCV set, published in a
// fresh Collector.
func (s *state) buildStats() int64 {
	h := stats.NewHLL()
	freq := make(map[int64]int64)
	var n int64
	s.scanItems(func(_ graph.NodeID, v int64) {
		h.Insert(mix(uint64(v))) //nolint:gosec // G115: bit pattern
		freq[v]++
		n++
	})
	vals := make([]int64, 0, len(freq))
	for v := range freq {
		vals = append(vals, v)
	}
	slices.Sort(vals)
	freqs := make([]int64, len(vals))
	entries := make([]stats.MCVEntry[int64], len(vals))
	for i, v := range vals {
		freqs[i] = freq[v]
		entries[i] = stats.MCVEntry[int64]{Value: v, Hash: mix(uint64(v)), Count: freq[v]} //nolint:gosec // G115: bit pattern
	}
	mcv := stats.BuildTopK(entries, mcvK)
	heavy := make(map[int64]bool, mcv.Len())
	for _, e := range mcv.Entries() {
		heavy[e.Value] = true
	}
	hist := stats.BuildEquiDepth(vals, freqs, histBuckets, func(v int64) bool { return heavy[v] })
	c := stats.NewCollector[int64]()
	c.Publish(map[stats.Key]*stats.Stats[int64]{
		{Label: s.lItem, Prop: s.pV}: stats.NewStats(stats.Input[int64]{
			NDV: h, MCV: mcv, Histograms: map[stats.Domain]*stats.Histogram[int64]{0: hist},
			Generation: 1, LabelCount: n, Buckets: histBuckets,
		}),
	})
	s.mu.Lock()
	s.st, s.hll = c, h
	s.mu.Unlock()
	return n
}

// verify checks a built index against the naive tables of the current graph.
func (s *state) verify(kind string, t *tables) error {
	s.mu.Lock()
	lab, hsh, bt, bs, cnt, rel, st := s.lab, s.hsh, s.bt, s.bs, s.cnt, s.rel, s.st
	s.mu.Unlock()
	items := t.itemSet.GetCardinality()
	switch kind {
	case kindLabel:
		if got := lab.Count(s.lItem) + lab.Count(s.lOther); got != uint64(len(s.ids)) || lab.Count(s.lItem) != items {
			return fmt.Errorf("%w: label index holds %d entries, %d Item; want %d and %d", ErrVerify, got, lab.Count(s.lItem), len(s.ids), items)
		}
	case kindHash:
		var total uint64
		for i, id := range s.ids {
			if s.item[i] && !hsh.Contains(t.v[i], id) {
				return fmt.Errorf("%w: hash index misses node %d = %d", ErrVerify, id, t.v[i])
			}
		}
		for _, v := range uniqueItemValues(s, t) {
			total += hsh.Cardinality(v)
		}
		if total != items {
			return fmt.Errorf("%w: hash index holds %d entries, want %d", ErrVerify, total, items)
		}
	case kindBTree:
		if got := bt.Range(math.Inf(-1), math.Inf(1)); bitmapDigest(got) != bitmapDigest(t.itemSet) {
			return fmt.Errorf("%w: btree index covers %d nodes, want %d", ErrVerify, got.GetCardinality(), items)
		}
		for i, id := range s.ids {
			if s.item[i] && !bt.Lookup(float64(t.v[i])).Contains(uint64(id)) {
				return fmt.Errorf("%w: btree index misses node %d = %d", ErrVerify, id, t.v[i])
			}
		}
	case kindBSI:
		view := bs.View()
		sum, err := view.Sum(t.itemSet).Int64()
		if err != nil {
			return fmt.Errorf("%w: bsi sum: %w", ErrVerify, err)
		}
		if sum != t.sum || view.Count(t.itemSet) != items {
			return fmt.Errorf("%w: bsi sums %d over %d nodes, want %d over %d", ErrVerify, sum, view.Count(t.itemSet), t.sum, items)
		}
	case kindCount:
		for _, q := range s.countQ {
			if got := countOf(cnt, s.rLink, q); got != q.expected {
				return fmt.Errorf("%w: count store answers %d for %+v, want %d", ErrVerify, got, q, q.expected)
			}
		}
	case kindRelProp:
		if rel.Count() != int64(len(s.edges)) || rel.Unresolved() != 0 {
			return fmt.Errorf("%w: relprop index holds %d entries (%d unresolved), want %d", ErrVerify, rel.Count(), rel.Unresolved(), len(s.edges))
		}
	case kindStats:
		if _, ok := st.Lookup(s.lItem, s.pV); !ok {
			return fmt.Errorf("%w: no statistics published for (Item, v)", ErrVerify)
		}
	}
	return nil
}

func uniqueItemValues(s *state, t *tables) []int64 {
	seen := make(map[int64]struct{})
	var out []int64
	for i := range s.ids {
		if s.item[i] {
			if _, dup := seen[t.v[i]]; !dup {
				seen[t.v[i]] = struct{}{}
				out = append(out, t.v[i])
			}
		}
	}
	return out
}

func countOf(c *count.Store, rt uint32, q countQuery) int64 {
	switch q.kind {
	case count.KindE:
		return c.CountE(rt)
	case count.KindD:
		return c.CountD(q.a, rt, q.dir)
	default:
		return c.CountT(q.a, rt, q.b)
	}
}

// readOp is one index read: pick chooses the execution's query from its
// Worker (nil: no query), bind resolves the index under test to its concrete
// type and the query to the call's arguments (both unmeasured), run is the
// measured index call alone and keeps its output in its closure, digest
// digests that output and checks it against the naive tables.
type readOp struct {
	pick   func(s *state, w perf.Worker) int
	bind   func(s *state, x any, q int)
	run    func() (count int64, err error)
	digest func(s *state, t *tables, q int) (uint64, error)
}

// reader is the common shape of a read task: Setup fetches the state, the
// naive tables and the index under test, picks the query and binds the call;
// Do runs the index call alone; Verify digests its output and checks it
// against the naive scan. Only Do is timed. The engine calls Verify only
// after Do succeeded: a read task type declares no expected error.
func (f *family) reader(fetch func(*state) (any, error), op readOp) *task {
	var s *state
	var t *tables
	var q int
	return &task{
		setupWorker: func(_ context.Context, rc *perf.RunContext, w perf.Worker) (err error) {
			if s, err = f.get(rc); err != nil {
				return err
			}
			t = s.curTables()
			s.mu.Lock()
			x, err := fetch(s)
			s.mu.Unlock()
			if err != nil {
				return err
			}
			if op.pick != nil {
				q = op.pick(s, w)
			}
			op.bind(s, x, q)
			return nil
		},
		do: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
			n, err := op.run()
			return perf.Result{Count: n}, err
		},
		verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
			return op.digest(s, t, q)
		},
	}
}

// pickSalt returns a readOp pick drawing s.pick(w, salt).
func pickSalt(salt uint64) func(*state, perf.Worker) int {
	return func(s *state, w perf.Worker) int { return s.pick(w, salt) }
}

// checked returns d with check's verdict.
func checked(name string, q int, d, want uint64) (uint64, error) { return d, check(name, q, d, want) }

func built[T any](x *T, kind string) (any, error) {
	if x == nil {
		return nil, fmt.Errorf("%w: run IndexBuild(kind: %q) first", ErrNotBuilt, kind)
	}
	return x, nil
}

func check(name string, q int, got, want uint64) error {
	if got != want {
		return fmt.Errorf("%w: %s query %d digest %016x, naive scan %016x", ErrVerify, name, q, got, want)
	}
	return nil
}

func (f *family) newSeekEq(p perf.Params) (perf.Task, error) {
	kind, err := p.Str("kind")
	if err != nil {
		return nil, err
	}
	var out *roaring64.Bitmap
	digest := func(name string) func(*state, *tables, int) (uint64, error) {
		return func(_ *state, t *tables, q int) (uint64, error) {
			return checked(name, q, bitmapDigest(out), t.expEq[q])
		}
	}
	switch kind {
	case kindHash:
		var idx *hash.Index[int64]
		var v int64
		return f.reader(func(s *state) (any, error) { return built(s.hsh, kind) }, readOp{
			pick: pickSalt(1),
			bind: func(s *state, x any, q int) {
				idx, v = x.(*hash.Index[int64]), s.eqVals[q] //nolint:forcetypeassert // fetch returns this type
			},
			run: func() (int64, error) {
				out = idx.Lookup(v)
				return 1, nil
			},
			digest: digest("SeekEq(hash)"),
		}), nil
	case kindBTree:
		var idx *btree.Index[float64]
		var v float64
		return f.reader(func(s *state) (any, error) { return built(s.bt, kind) }, readOp{
			pick: pickSalt(1),
			bind: func(s *state, x any, q int) {
				idx, v = x.(*btree.Index[float64]), float64(s.eqVals[q]) //nolint:forcetypeassert // fetch returns this type
			},
			run: func() (int64, error) {
				out = idx.Lookup(v)
				return 1, nil
			},
			digest: digest("SeekEq(btree)"),
		}), nil
	}
	return nil, fmt.Errorf("indexes: SeekEq kind %q is neither hash nor btree", kind)
}

func (f *family) newSeekRange(p perf.Params) (perf.Task, error) {
	kind, err := p.Str("kind")
	if err != nil {
		return nil, err
	}
	var out *roaring64.Bitmap
	digest := func(name string) func(*state, *tables, int) (uint64, error) {
		return func(_ *state, t *tables, q int) (uint64, error) {
			return checked(name, q, bitmapDigest(out), t.expRange[q])
		}
	}
	var lo, hi float64
	bindRange := func(s *state, q int) { lo, hi = float64(s.ranges[q].lo), float64(s.ranges[q].hi) }
	switch kind {
	case kindBTree:
		var idx *btree.Index[float64]
		return f.reader(func(s *state) (any, error) { return built(s.bt, kind) }, readOp{
			pick: pickSalt(2),
			bind: func(s *state, x any, q int) {
				idx = x.(*btree.Index[float64]) //nolint:forcetypeassert // fetch returns this type
				bindRange(s, q)
			},
			run: func() (int64, error) {
				out = idx.Range(lo, hi)
				return 1, nil
			},
			digest: digest("SeekRange(btree)"),
		}), nil
	case kindBSI:
		var idx *bsi.Index
		return f.reader(func(s *state) (any, error) { return built(s.bs, kind) }, readOp{
			pick: pickSalt(2),
			bind: func(s *state, x any, q int) {
				idx = x.(*bsi.Index) //nolint:forcetypeassert // fetch returns this type
				bindRange(s, q)
			},
			run: func() (int64, error) {
				out = idx.Range(lo, hi)
				return 1, nil
			},
			digest: digest("SeekRange(bsi)"),
		}), nil
	}
	return nil, fmt.Errorf("indexes: SeekRange kind %q is neither btree nor bsi", kind)
}

// newBSISum sums v over the Item nodes of a range: the range bitmap, then the
// bit-sliced sum over it.
func (f *family) newBSISum(perf.Params) (perf.Task, error) {
	var sum int64
	var idx *bsi.Index
	var lo, hi float64
	return f.reader(func(s *state) (any, error) { return built(s.bs, kindBSI) }, readOp{
		pick: pickSalt(3),
		bind: func(s *state, x any, q int) {
			idx = x.(*bsi.Index) //nolint:forcetypeassert // fetch returns this type
			lo, hi = float64(s.ranges[q].lo), float64(s.ranges[q].hi)
		},
		run: func() (int64, error) {
			var err error
			sum, err = idx.View().Sum(idx.Range(lo, hi)).Int64()
			return 1, err
		},
		digest: func(_ *state, t *tables, q int) (uint64, error) {
			return checked("BSISum", q, mix(uint64(sum)), mix(uint64(t.expSum[q]))) //nolint:gosec // G115: bit patterns
		},
	}), nil
}

func (f *family) newLabelScan(perf.Params) (perf.Task, error) {
	var ids []graph.NodeID
	var idx *label.Index
	var lab uint32
	return f.reader(func(s *state) (any, error) { return built(s.lab, kindLabel) }, readOp{
		bind: func(s *state, x any, _ int) {
			idx, lab = x.(*label.Index), s.lItem //nolint:forcetypeassert // fetch returns this type
		},
		run: func() (int64, error) {
			ids = idx.Scan(lab)
			return int64(len(ids)), nil
		},
		digest: func(_ *state, t *tables, _ int) (uint64, error) {
			var d uint64
			for _, id := range ids {
				d += mix(uint64(id))
			}
			return checked("LabelScan", 0, d, bitmapDigest(t.itemSet))
		},
	}), nil
}

func (f *family) newCountLookup(perf.Params) (perf.Task, error) {
	var got int64
	var cs *count.Store
	var rel uint32
	var cq countQuery
	return f.reader(func(s *state) (any, error) { return built(s.cnt, kindCount) }, readOp{
		pick: func(s *state, w perf.Worker) int { return s.pick(w, 4) % len(s.countQ) },
		bind: func(s *state, x any, q int) {
			cs, rel, cq = x.(*count.Store), s.rLink, s.countQ[q] //nolint:forcetypeassert // fetch returns this type
		},
		run: func() (int64, error) {
			got = countOf(cs, rel, cq)
			return 1, nil
		},
		digest: func(s *state, _ *tables, q int) (uint64, error) {
			return checked("CountLookup", q, mix(uint64(got)), mix(uint64(s.countQ[q].expected))) //nolint:gosec // G115: bit patterns
		},
	}), nil
}

func (f *family) newRelPropSeek(perf.Params) (perf.Task, error) {
	var buf []relprop.Hit
	var idx *relprop.Index
	var lo, hi float64
	return f.reader(func(s *state) (any, error) { return built(s.rel, kindRelProp) }, readOp{
		pick: pickSalt(5),
		bind: func(s *state, x any, q int) {
			idx = x.(*relprop.Index) //nolint:forcetypeassert // fetch returns this type
			lo, hi, buf = float64(s.wRange[q].lo), float64(s.wRange[q].hi), buf[:0]
		},
		run: func() (int64, error) {
			buf = idx.SeekNumberRange(lo, hi, buf)
			return 1, nil
		},
		digest: func(_ *state, t *tables, q int) (uint64, error) {
			var d uint64
			for _, h := range buf {
				d += mix(h.Handle)
			}
			return checked("RelPropSeek", q, d, t.expRel[q])
		},
	}), nil
}

// newStatsEstimate answers a NDV and a "v <= bound" selectivity question from
// the published statistics and checks both against the exact values: NDV
// within five HLL standard errors, selectivity within the histogram's bucket
// error.
func (f *family) newStatsEstimate(perf.Params) (perf.Task, error) {
	type pub struct {
		c   *stats.Collector[int64]
		hll *stats.HLL
	}
	var sel, ndv float64
	var ps pub
	var lab, prop uint32
	var bound int64
	var hist *stats.Histogram[int64]
	return f.reader(func(s *state) (any, error) {
		if s.st == nil {
			return nil, fmt.Errorf("%w: run IndexBuild(kind: %q) first", ErrNotBuilt, kindStats)
		}
		return pub{s.st, s.hll}, nil
	}, readOp{
		pick: pickSalt(6),
		bind: func(s *state, x any, q int) {
			ps, lab, prop, bound = x.(pub), s.lItem, s.pV, s.ranges[q].hi //nolint:forcetypeassert // fetch returns this type
		},
		run: func() (int64, error) {
			st, ok := ps.c.Lookup(lab, prop)
			if !ok {
				return 0, fmt.Errorf("%w: no statistics for (Item, v)", ErrVerify)
			}
			h, ok := st.Histogram(0)
			if !ok {
				return 0, fmt.Errorf("%w: no histogram for (Item, v)", ErrVerify)
			}
			sel = h.Selectivity(bound, stats.OpLe, cmp.Compare[int64])
			ndv = ps.hll.Estimate()
			hist = h
			return 1, nil
		},
		digest: func(_ *state, t *tables, q int) (uint64, error) {
			bucketErr := hist.BucketError()
			if diff := math.Abs(sel - t.expLE[q]); diff > bucketErr+1e-12 {
				return 0, fmt.Errorf("%w: selectivity %.6f, exact %.6f, beyond the bucket error %.6f", ErrVerify, sel, t.expLE[q], bucketErr)
			}
			if exact := float64(t.ndv); math.Abs(ndv-exact) > math.Max(5*0.01625*exact, 2) {
				return 0, fmt.Errorf("%w: NDV estimate %.1f, exact %.0f", ErrVerify, ndv, exact)
			}
			return mix(math.Float64bits(sel) ^ math.Float64bits(ndv)), nil
		},
	}), nil
}

// newIndexedWrite sets v of one Item node owned by the worker (nodes j ≡ w mod
// W) to a new value in a versioned transaction and, with indexes on, fans the
// change out through the manager to every registered index and bumps the
// statistics' dirty counter. Each variant writes its own value, so neither
// writes a no-op.
func (f *family) newIndexedWrite(p perf.Params) (perf.Task, error) {
	withIdx, err := p.Bool("indexes")
	if err != nil {
		return nil, err
	}
	var variant int64 = 1
	if withIdx {
		variant = 2
	}
	var s *state
	var st *stats.Collector[int64]
	var items []int
	change := make([]index.Change, 1)
	// SetupWorker picks the execution's node and resolves its key; Do runs
	// the read-modify-write transaction and, with indexes on, the fan-out;
	// Verify digests the write and Teardown marks the naive tables stale,
	// after the clock stops. The transaction function is built once.
	var (
		id           graph.NodeID
		key          string
		oldPV, newPV lpg.PropertyValue
		nv           int64
	)
	body := func(wv lpg.WriteView[string, float64]) error {
		pv, ok := wv.Read().GetNodeProperty(key, propV)
		old, _ := pv.Int64()
		if !ok {
			return fmt.Errorf("indexes: node %s has no %s", key, propV)
		}
		nv = (old + variant) % s.card
		oldPV, newPV = pv, lpg.Int64Value(nv)
		return wv.SetNodeProperty(key, propV, newPV)
	}
	tx := func(tx lpg.WriteTx) error {
		err := body(s.g.Writer(tx))
		if err == nil {
			err = tx.Err()
		}
		if err != nil {
			tx.Abandon()
		}
		return err
	}
	return &task{
		setupWorker: func(_ context.Context, rc *perf.RunContext, w perf.Worker) (err error) {
			if s, err = f.get(rc); err != nil {
				return err
			}
			s.mu.Lock()
			st = s.st
			s.mu.Unlock()
			if items == nil {
				for i := range s.ids {
					if s.item[i] {
						items = append(items, i)
					}
				}
			}
			per := int64(len(items) / max(w.Width, 1))
			if per < 1 {
				return fmt.Errorf("indexes: %d Item nodes cannot give each of %d workers its own node; raise %s", len(items), w.Width, perf.PropScale)
			}
			id = s.ids[items[int64(w.Index)+(w.Iter%per)*int64(w.Width)]]
			key, _ = s.g.AdjList().Mapper().Resolve(id)
			return nil
		},
		do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
			if err := s.g.ApplyVersionedCtx(ctx, tx); err != nil {
				return perf.Result{}, err
			}
			if withIdx {
				change[0] = index.Change{Op: index.OpSetNodeProperty, Node: id, Property: s.pV, OldValue: oldPV, NewValue: newPV}
				s.mgr.ApplyBatch(change)
				if st != nil {
					st.RecordWrite(s.lItem, s.pV)
				}
			}
			return perf.Result{Count: 1}, nil
		},
		verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
			return mix(uint64(id)<<20 ^ uint64(nv)), nil //nolint:gosec // G115: bit pattern
		},
		teardown: func(_ context.Context, _ *perf.RunContext, res perf.Result) error {
			if res.Count == 1 {
				s.stale.Store(true)
			}
			return nil
		},
	}, nil
}

// newVerify re-checks every built index against the current graph: after
// IndexedWrite(indexes: true), this proves the manager fan-out kept them
// exact.
func (f *family) newVerify(perf.Params) (perf.Task, error) {
	return &task{do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
		s, err := f.get(rc)
		if err != nil {
			return perf.Result{}, err
		}
		t := s.curTables()
		s.mu.Lock()
		have := map[string]bool{
			kindLabel: s.lab != nil, kindHash: s.hsh != nil, kindBTree: s.bt != nil, kindBSI: s.bs != nil,
			kindCount: s.cnt != nil, kindRelProp: s.rel != nil, kindStats: s.st != nil,
		}
		s.mu.Unlock()
		var n int64
		for _, k := range []string{kindLabel, kindHash, kindBTree, kindBSI, kindCount, kindRelProp, kindStats} {
			if !have[k] {
				continue
			}
			if err := s.verify(k, t); err != nil {
				return perf.Result{}, err
			}
			n++
		}
		return perf.Result{Count: n, Digest: mix(uint64(n)) ^ mix(uint64(t.sum))}, nil //nolint:gosec // G115: bit patterns
	}}, nil
}
