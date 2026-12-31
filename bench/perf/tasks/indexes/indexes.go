// Package indexes is the benchmark task family of the paged engine's indexes
// (sprint 382, user decision D571): property-index creation and population
// (store/index B+trees, one ordered tree per index, D10a), equality and range
// seeks through the kernel's index-seek cursor, label scans through the
// label token index, count-store lookups, and the cost index maintenance adds
// to a write.
//
// Responsibility: measure the paged indexes against one deterministic graph
// and prove every answer correct. IndexOpen bulk-loads the graph into the
// paged engine's in-memory mode (fixture.OpenRecords) and computes, outside
// any timed region, the naive answer of every query of a fixed table of
// queryTable queries from the generated records; a seek picks its query from
// (seed, Worker.Index, Worker.Iter) and fails the run unless its result digest
// equals the naive one (Lucene §11 #19). IndexBuild is CREATE INDEX on a
// populated graph: paged.Graph.CreateIndex registers the definition and
// populates it online (scan, sort, bulk tree build) before it returns.
// IndexedWrite measures a property write with an index on the written
// property against the same write without one, as an in-script A/B. BSIBuild
// and BSIAggregate (bsi.go) measure the bit-sliced index, which only a Cypher
// statement creates and reads; the Cypher planner's use of the other indexes
// belongs to the Cypher families.
//
// Concurrency: task instances are per worker (perf.Task). The run state is
// safe for concurrent use: the paged graph is, the query tables are read-only
// after IndexOpen, and the index-presence flags are atomic; IndexBuild,
// BSIBuild and the IndexedWrite setup change the schema and must not overlap another task of
// the family (the scripts run them serially).
package indexes

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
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

// Index kinds accepted by IndexBuild, SeekEq and SeekRange.
const (
	// kindNode is the node property index on Item.v (a B+tree, index kind 2).
	kindNode = "node"
	// kindRel is the relationship property index on LINK.w (a B+tree,
	// index kind 4).
	kindRel = "rel"
)

// Graph vocabulary.
const (
	labelItem  = "Item"
	labelOther = "Other"
	relLink    = "LINK"
	propV      = "v"
	propW      = "w"
	propU      = "u" // written by IndexedWrite
	maxW       = 100
)

// Index names.
const (
	nameNode  = "item_v"
	nameRel   = "link_w"
	nameWrite = "item_u"
)

// queryTable is the number of queries of each table.
const queryTable = 256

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

// rng is an inclusive integer interval.
type rng struct{ lo, hi int64 }

// countQuery is one count-store question and its naive answer.
type countQuery struct {
	nodes      bool   // Nodes(label) when true, else Relationships(start, LINK, end)
	label      uint32 // Nodes: the label (count.AnyLabel for all)
	start, end uint32 // Relationships: endpoint labels (count.AnyLabel for any)
	expected   int64
}

// state is the run state. Safe for concurrent use (see the package
// documentation).
type state struct {
	fx   *fixture.Fixture
	pg   *paged.Graph[string, float64]
	seed uint64
	n    int

	// Generated content: node i has id i+1 (bulk-load order), relationship
	// j has id j+1.
	item  []bool
	v     []int64
	items []uint64 // ids of the Item nodes
	relW  []int64
	card  int64

	lItem, lOther, rLink, pV, pW, pU uint32

	eqVals  [queryTable]int64
	ranges  [queryTable]rng
	wRange  [queryTable]rng
	expEq   [queryTable]uint64
	expNode [queryTable]uint64
	expRel  [queryTable]uint64
	itemSum uint64
	countQ  []countQuery

	eng    *cypher.Engine // over fx's graph, which owns the store (bsi.go)
	expBSI [queryTable]bsiAnswer
	bsi    atomic.Bool // the bit-sliced index exists

	// lastU is the last Item.u IndexedWrite wrote to each item (0: none yet),
	// so that every write changes the stored value, whatever block, round or
	// pass wrote before.
	lastU []atomic.Uint32

	ids [3]atomic.Uint32 // schema id of nameNode, nameRel, nameWrite; 0 when absent
	mu  sync.Mutex       // serialises schema changes
}

// Close closes the graph and deletes its store.
func (s *state) Close() error { return s.fx.Close() }

// open builds the graph: n nodes "n<i>" (Item, or Other for every fourth),
// v uniform in [0, n/8), and degree LINK relationships per node to uniform
// targets with an integer w uniform in [0, 100), bulk-loaded into a paged
// store (fixture.OpenRecords); then it resolves the tokens and draws the query
// tables and their naive answers from the records.
func open(ctx context.Context, n, degree int, seed uint64) (*state, error) {
	s := &state{seed: seed, n: n, card: max(int64(n/8), 3)}
	r := rand.New(rand.NewPCG(seed, 0x1D3E5)) //nolint:gosec // G404: pinned PRNG for benchmark determinism
	nodes := make([]fixture.Node, n)
	s.item = make([]bool, n)
	s.v = make([]int64, n)
	for i := range n {
		s.item[i] = i%4 != 3
		s.v[i] = r.Int64N(s.card)
		lab := labelItem
		if !s.item[i] {
			lab = labelOther
		}
		nodes[i] = fixture.Node{Key: "n" + strconv.Itoa(i), Labels: []string{lab},
			Properties: map[string]lpg.PropertyValue{propV: lpg.Int64Value(s.v[i])}}
		if s.item[i] {
			s.items = append(s.items, uint64(i)+1)
		}
	}
	s.lastU = make([]atomic.Uint32, len(s.items))
	edges := make([]fixture.Edge, 0, n*degree)
	srcItem := make([]bool, 0, n*degree)
	dstItem := make([]bool, 0, n*degree)
	for i := range n {
		for range degree {
			d, w := r.IntN(n), r.Int64N(maxW)
			edges = append(edges, fixture.Edge{Src: nodes[i].Key, Dst: nodes[d].Key, Type: relLink,
				Properties: map[string]lpg.PropertyValue{propW: lpg.Int64Value(w)}})
			s.relW = append(s.relW, w)
			srcItem, dstItem = append(srcItem, s.item[i]), append(dstItem, s.item[d])
		}
	}
	fx, err := fixture.OpenRecords(ctx, nodes, edges)
	if err != nil {
		return nil, err
	}
	s.fx, s.pg, s.eng = fx, fixture.PagedOf(fx.Graph()), cypher.NewEngine(fx.Graph())
	if err := s.tokens(ctx); err != nil {
		return nil, errors.Join(err, fx.Close())
	}
	s.queries(r, srcItem, dstItem)
	return s, nil
}

// tokens resolves the vocabulary's token ids; the bulk load created them,
// except u, created here (D22: token creation is never undone).
func (s *state) tokens(ctx context.Context) error {
	ts := s.pg.Tokens()
	look := func(kind record.TokenKind, name string, dst *uint32) error {
		id, ok, err := ts.Lookup(ctx, kind, name)
		if err != nil {
			return err
		}
		if !ok {
			if id, err = ts.Create(ctx, kind, name); err != nil {
				return err
			}
		}
		*dst = id
		return nil
	}
	return errors.Join(
		look(record.TokenLabel, labelItem, &s.lItem), look(record.TokenLabel, labelOther, &s.lOther),
		look(record.TokenRelType, relLink, &s.rLink), look(record.TokenPropKey, propV, &s.pV),
		look(record.TokenPropKey, propW, &s.pW), look(record.TokenPropKey, propU, &s.pU))
}

// queries draws the fixed query tables and computes their naive answers from
// the generated records.
func (s *state) queries(r *rand.Rand, srcItem, dstItem []bool) {
	for q := range queryTable {
		s.eqVals[q] = r.Int64N(s.card)
		lo := r.Int64N(s.card)
		s.ranges[q] = rng{lo, min(lo+1+r.Int64N(max(s.card/16, 1)), s.card-1)}
		wl := r.Int64N(maxW)
		s.wRange[q] = rng{wl, min(wl+r.Int64N(10), maxW-1)}
	}
	s.bsiAnswers()
	for i, v := range s.v {
		if !s.item[i] {
			continue
		}
		id := mix(uint64(i) + 1)
		s.itemSum += id
		for q := range queryTable {
			if v == s.eqVals[q] {
				s.expEq[q] += id
			}
			if v >= s.ranges[q].lo && v <= s.ranges[q].hi {
				s.expNode[q] += id
			}
		}
	}
	for j, w := range s.relW {
		id := mix(uint64(j) + 1)
		for q := range queryTable {
			if w >= s.wRange[q].lo && w <= s.wRange[q].hi {
				s.expRel[q] += id
			}
		}
	}
	items := int64(len(s.items))
	s.countQ = []countQuery{
		{nodes: true, label: count.AnyLabel, expected: int64(s.n)},
		{nodes: true, label: s.lItem, expected: items},
		{nodes: true, label: s.lOther, expected: int64(s.n) - items},
	}
	labels := []struct {
		id   uint32
		item bool
	}{{s.lItem, true}, {s.lOther, false}}
	add := func(start, end uint32, match func(j int) bool) {
		q := countQuery{start: start, end: end}
		for j := range s.relW {
			if match(j) {
				q.expected++
			}
		}
		s.countQ = append(s.countQ, q)
	}
	add(count.AnyLabel, count.AnyLabel, func(int) bool { return true })
	for _, a := range labels {
		add(a.id, count.AnyLabel, func(j int) bool { return srcItem[j] == a.item })
		add(count.AnyLabel, a.id, func(j int) bool { return dstItem[j] == a.item })
		for _, b := range labels {
			add(a.id, b.id, func(j int) bool { return srcItem[j] == a.item && dstItem[j] == b.item })
		}
	}
}

// pick returns the query index of worker w's next execution of a task salted
// by salt.
func (s *state) pick(w perf.Worker, salt uint64) int {
	return int(mix(s.seed^salt^uint64(w.Index)<<40^uint64(w.Iter)) % queryTable) //nolint:gosec // G115: bit patterns; result < queryTable
}

// spec returns the index specification and the presence slot of an index
// name.
func (s *state) spec(name string) (paged.IndexSpec, int, error) {
	switch name {
	case nameNode:
		return paged.IndexSpec{Name: nameNode, Token: labelItem, PropKey: propV, Entity: record.SchemaNodes, Kind: 2}, 0, nil
	case nameRel:
		return paged.IndexSpec{Name: nameRel, Token: relLink, PropKey: propW, Entity: record.SchemaRelationships, Kind: 4}, 1, nil
	case nameWrite:
		return paged.IndexSpec{Name: nameWrite, Token: labelItem, PropKey: propU, Entity: record.SchemaNodes, Kind: 2}, 2, nil
	}
	return paged.IndexSpec{}, 0, fmt.Errorf("indexes: unknown index %q", name)
}

// drop drops index name when it exists. Callers hold s.mu.
func (s *state) drop(ctx context.Context, name string) error {
	_, slot, err := s.spec(name)
	if err != nil {
		return err
	}
	id := s.ids[slot].Load()
	if id == 0 {
		return nil
	}
	if err := s.pg.Update(ctx, func(tx *paged.Tx[string, float64]) error { return tx.DropSchema(ctx, id) }); err != nil {
		return err
	}
	s.ids[slot].Store(0)
	return nil
}

// create creates and populates index name; it must be absent. Callers hold
// s.mu.
func (s *state) create(ctx context.Context, name string) error {
	sp, slot, err := s.spec(name)
	if err != nil {
		return err
	}
	id, err := s.pg.CreateIndex(ctx, sp)
	if err != nil {
		return err
	}
	s.ids[slot].Store(id)
	return nil
}

// reader is one execution's pinned view and the kernel at its snapshot.
type reader struct {
	view *paged.ReadView[string, float64]
	k    *kernel.Kernel
}

func (s *state) read(ctx context.Context) (reader, error) {
	v, err := s.pg.View(ctx)
	if err != nil {
		return reader{}, err
	}
	rv, ok := v.(*paged.ReadView[string, float64])
	if !ok {
		v.Close()
		return reader{}, fmt.Errorf("indexes: paged view is %T", v)
	}
	return reader{view: rv, k: rv.PagedKernel()}, nil
}

// seek runs one seek of the index of kind at q and returns its hit count and
// order-free digest (sum of mixed entity ids).
func (s *state) seek(ctx context.Context, kind string, eq bool, q int) (int64, uint64, error) {
	ids, err := s.seekIDs(ctx, kind, eq, q, nil)
	return int64(len(ids)), digestIDs(ids), err
}

// digestIDs is the order-free digest of a set of entity ids: the sum of their
// mixed values.
func digestIDs(ids []uint64) uint64 {
	var d uint64
	for _, id := range ids {
		d += mix(id)
	}
	return d
}

// seekIDs runs one seek of the index of kind at q and appends its hits to
// dst: the measured call, whose output Verify digests (rmp #3277 F5).
func (s *state) seekIDs(ctx context.Context, kind string, eq bool, q int, dst []uint64) ([]uint64, error) {
	r, err := s.read(ctx)
	if err != nil {
		return dst, err
	}
	defer r.view.Close()
	snap := r.view.PagedSnapshot()
	ent, token, key := index.EntityNode, s.lItem, s.pV
	if kind == kindRel {
		ent, token, key = index.EntityRel, s.rLink, s.pW
	}
	idx, ok := r.k.FindIndex(snap, ent, token, key)
	if !ok {
		return dst, fmt.Errorf("%w: %s", ErrNotBuilt, kind)
	}
	c := r.k.IndexSeekCursor()
	defer c.Close()
	switch {
	case eq:
		c.SeekEqual(ctx, snap, idx, lpg.Int64Value(s.eqVals[q]))
	case kind == kindRel:
		c.SeekRange(ctx, snap, idx, &index.Bound{Value: lpg.Int64Value(s.wRange[q].lo)}, &index.Bound{Value: lpg.Int64Value(s.wRange[q].hi)})
	default:
		c.SeekRange(ctx, snap, idx, &index.Bound{Value: lpg.Int64Value(s.ranges[q].lo)}, &index.Bound{Value: lpg.Int64Value(s.ranges[q].hi)})
	}
	for c.Next() {
		dst = append(dst, c.ID())
	}
	return dst, c.Err()
}

// expected returns the naive digest of a seek.
func (s *state) expected(kind string, eq bool, q int) uint64 {
	switch {
	case eq:
		return s.expEq[q]
	case kind == kindRel:
		return s.expRel[q]
	}
	return s.expNode[q]
}

// task adapts closures to perf.Task; nil setup and teardown do nothing.
type task struct {
	setup  func(context.Context, *perf.RunContext) error
	do     func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error)
	verify func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error)
}

var _ perf.Verifier = (*task)(nil)

func (t *task) Setup(ctx context.Context, rc *perf.RunContext) error {
	if t.setup == nil {
		return nil
	}
	return t.setup(ctx, rc)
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

func (t *task) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }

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

var (
	indexPackages = []string{"store/index", "store/btree", "graph/lpg/paged", "store/kernel"}
	seekPackages  = []string{"store/index", "store/btree", "store/kernel"}
)

// Register declares the family's task types.
func Register(reg *perf.Registry) error {
	f := &family{key: perf.NewStateKey[*state]("indexes.graph")}
	kindParam := []perf.ParamSpec{{Name: "kind", Kind: perf.KindString, Default: kindNode, Doc: "node (Item.v) or rel (LINK.w)"}}
	return errors.Join(
		reg.Register(&perf.TaskType{
			Name: "IndexOpen", Unit: "node", Fixture: true, Packages: []string{"store/bulk", "graph/lpg/paged", "bench/perf/fixture"},
			Params: []perf.ParamSpec{{Name: "degree", Kind: perf.KindInt, Default: "4", Doc: "LINK relationships per node"}},
			New:    f.newOpen,
		}),
		reg.Register(&perf.TaskType{
			Name: "IndexBuild", Unit: "entry", Packages: indexPackages,
			Params: []perf.ParamSpec{{Name: "kind", Kind: perf.KindString, Required: true, Doc: "node (Item.v) or rel (LINK.w)"}},
			New:    f.newBuild,
		}),
		reg.Register(&perf.TaskType{Name: "SeekEq", Unit: "query", Packages: seekPackages, New: f.newSeek(true)}),
		reg.Register(&perf.TaskType{Name: "SeekRange", Unit: "query", Packages: seekPackages, Params: kindParam, New: f.newSeek(false)}),
		reg.Register(&perf.TaskType{Name: "LabelScan", Unit: "node", Packages: []string{"store/kernel", "store/index"}, New: f.newLabelScan}),
		reg.Register(&perf.TaskType{Name: "CountLookup", Unit: "query", Packages: []string{"store/kernel", "graph/index/count"}, New: f.newCountLookup}),
		reg.Register(&perf.TaskType{
			Name: "IndexedWrite", Unit: "write", Packages: []string{"graph/lpg/paged", "store/index"},
			Params: []perf.ParamSpec{{Name: "indexes", Kind: perf.KindBool, Default: "true", Doc: "an index on the written property (Item.u) exists and is maintained"}},
			New:    f.newIndexedWrite,
		}),
		reg.Register(&perf.TaskType{Name: "IndexVerify", Unit: "check", Packages: indexPackages, New: f.newVerify}),
		reg.Register(&perf.TaskType{Name: "BSIBuild", Unit: "entry", Packages: bsiPackages, New: f.newBSIBuild}),
		reg.Register(&perf.TaskType{Name: "BSIAggregate", Unit: "query", Packages: bsiPackages, New: f.newBSIAggregate}),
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
	return &task{
		do: func(ctx context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
			scale, err := rc.PropStr(perf.PropScale)
			if err != nil {
				return perf.Result{}, err
			}
			n, err := scaleNodes(scale)
			if err != nil {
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
			logical, err := fixture.Logical(s.fx.Graph())
			if err != nil {
				return 0, err
			}
			return logical, rc.Annotate("indexes/graph", map[string]any{"nodes": s.n, "edges": len(s.relW), "logical": strconv.FormatUint(logical, 16)})
		},
	}, nil
}

// newBuild is CREATE INDEX on the populated graph: Setup drops the index of
// the kind if a previous IndexBuild made it (unmeasured); Do creates and
// populates it (paged.Graph.CreateIndex returns once it is ONLINE); Verify
// runs every query of the kind's range table through it and compares each
// with its naive answer. Count: index entries (Item nodes or LINK
// relationships).
func (f *family) newBuild(p perf.Params) (perf.Task, error) {
	kind, err := p.Str("kind")
	if err != nil {
		return nil, err
	}
	name := nameNode
	switch kind {
	case kindNode:
	case kindRel:
		name = nameRel
	default:
		return nil, fmt.Errorf("%w: IndexBuild(kind: %q): want %s or %s", perf.ErrInvalidValue, kind, kindNode, kindRel)
	}
	var s *state
	return &task{
		setup: func(ctx context.Context, rc *perf.RunContext) error {
			var err error
			if s, err = f.get(rc); err != nil {
				return err
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.drop(ctx, name)
		},
		do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if err := s.create(ctx, name); err != nil {
				return perf.Result{}, err
			}
			entries := int64(len(s.items))
			if kind == kindRel {
				entries = int64(len(s.relW))
			}
			return perf.Result{Count: entries}, nil
		},
		verify: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
			var d uint64
			for q := range queryTable {
				_, got, err := s.seek(ctx, kind, false, q)
				if err != nil {
					return 0, err
				}
				if want := s.expected(kind, false, q); got != want {
					return 0, fmt.Errorf("%w: IndexBuild(%s) range query %d: digest %016x, naive %016x", ErrVerify, kind, q, got, want)
				}
				d += mix(got)
			}
			return d ^ uint64(res.Count), nil //nolint:gosec // G115: count >= 0
		},
	}, nil
}

// newSeek returns the factory of SeekEq (eq: Item.v = x, node index only) and
// SeekRange (eq false: an inclusive range of the kind's property). Do runs one
// seek through the kernel's index-seek cursor at a pinned snapshot and
// consumes every hit; Verify compares its digest with the naive answer.
func (f *family) newSeek(eq bool) func(perf.Params) (perf.Task, error) {
	return func(p perf.Params) (perf.Task, error) {
		kind := kindNode
		if !eq {
			var err error
			if kind, err = p.Str("kind"); err != nil {
				return nil, err
			}
			if kind != kindNode && kind != kindRel {
				return nil, fmt.Errorf("%w: SeekRange(kind: %q): want %s or %s", perf.ErrInvalidValue, kind, kindNode, kindRel)
			}
		}
		salt := uint64(0x5EE0)
		if !eq {
			salt ^= 0xA11
		}
		var (
			s   *state
			q   int
			ids []uint64
		)
		return &task{
			setup: func(_ context.Context, rc *perf.RunContext) error {
				var err error
				s, err = f.get(rc)
				return err
			},
			do: func(ctx context.Context, _ *perf.RunContext, w perf.Worker) (perf.Result, error) {
				q = s.pick(w, salt)
				var err error
				ids, err = s.seekIDs(ctx, kind, eq, q, ids[:0])
				return perf.Result{Count: int64(len(ids))}, err
			},
			verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
				d := digestIDs(ids)
				if want := s.expected(kind, eq, q); d != want {
					return 0, fmt.Errorf("%w: seek %s query %d: digest %016x, naive %016x", ErrVerify, kind, q, d, want)
				}
				return d, nil
			},
		}, nil
	}
}

// newLabelScan scans every Item node through the label token index
// (kernel.LabelScanCursor) at a pinned snapshot; Verify requires the naive
// set.
func (f *family) newLabelScan(perf.Params) (perf.Task, error) {
	var (
		s   *state
		ids []uint64
	)
	return &task{
		setup: func(_ context.Context, rc *perf.RunContext) error {
			var err error
			s, err = f.get(rc)
			return err
		},
		do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
			r, err := s.read(ctx)
			if err != nil {
				return perf.Result{}, err
			}
			defer r.view.Close()
			c := r.k.LabelScanCursor()
			defer c.Close()
			c.InitLabel(ctx, r.view.PagedSnapshot(), s.lItem, 0, 0)
			ids = ids[:0]
			for c.Next() {
				ids = append(ids, c.ID())
			}
			return perf.Result{Count: int64(len(ids))}, c.Err()
		},
		verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
			if d := digestIDs(ids); len(ids) != len(s.items) || d != s.itemSum {
				return 0, fmt.Errorf("%w: label scan %d nodes (digest %016x), naive %d (%016x)", ErrVerify, len(ids), d, len(s.items), s.itemSum)
			}
			return s.itemSum, nil
		},
	}, nil
}

// newCountLookup reads one count-store answer (kernel.CountCursor: node counts
// per label, relationship counts per endpoint labels) at a pinned snapshot;
// the answer must be exact and equal the naive one.
func (f *family) newCountLookup(perf.Params) (perf.Task, error) {
	var (
		s   *state
		q   countQuery
		got int64
	)
	return &task{
		setup: func(_ context.Context, rc *perf.RunContext) error {
			var err error
			s, err = f.get(rc)
			return err
		},
		do: func(ctx context.Context, _ *perf.RunContext, w perf.Worker) (perf.Result, error) {
			q = s.countQ[int(mix(s.seed^0xC0^uint64(w.Index)<<40^uint64(w.Iter))%uint64(len(s.countQ)))] //nolint:gosec // G115: bit patterns; result < len
			r, err := s.read(ctx)
			if err != nil {
				return perf.Result{}, err
			}
			defer r.view.Close()
			cc := r.k.Counts(r.view.PagedSnapshot(), nil)
			var (
				n     int64
				exact bool
			)
			if q.nodes {
				n, exact, err = cc.Nodes(ctx, q.label)
			} else {
				n, exact, err = cc.Relationships(ctx, q.start, s.rLink, q.end)
			}
			if err != nil {
				return perf.Result{}, err
			}
			if !exact {
				return perf.Result{}, fmt.Errorf("%w: count %+v not exact", ErrVerify, q)
			}
			got = n
			return perf.Result{Count: 1}, nil
		},
		verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
			if got != q.expected || got < 0 {
				return 0, fmt.Errorf("%w: count %+v = %d, naive %d", ErrVerify, q, got, q.expected)
			}
			return mix(uint64(got)), nil
		},
	}, nil
}

// newIndexedWrite sets Item.u on one Item node in its own transaction.
// Setup (unmeasured) makes the index on Item.u present (indexes: true) or
// absent (false); the write itself then maintains it or not. Every write
// changes the value of its node (state.writeU), so each one moves an entry of
// the index when it is present.
func (f *family) newIndexedWrite(p perf.Params) (perf.Task, error) {
	indexed, err := p.Bool("indexes")
	if err != nil {
		return nil, err
	}
	var (
		s     *state
		wrote uint64
	)
	return &task{
		setup: func(ctx context.Context, rc *perf.RunContext) error {
			var err error
			if s, err = f.get(rc); err != nil {
				return err
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			present := s.ids[2].Load() != 0
			switch {
			case indexed && !present:
				return s.create(ctx, nameWrite)
			case !indexed && present:
				return s.drop(ctx, nameWrite)
			}
			return nil
		},
		do: func(ctx context.Context, rc *perf.RunContext, w perf.Worker) (perf.Result, error) {
			id, u, err := s.writeU(ctx, rc.Round(), w)
			if err != nil {
				return perf.Result{}, err
			}
			wrote = id ^ uint64(u)
			return perf.Result{Count: 1}, nil
		},
		verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
			return mix(wrote), nil
		},
	}, nil
}

// valuesU is the number of distinct values IndexedWrite gives Item.u.
const valuesU = 1024

// writeU runs one IndexedWrite operation: it sets Item.u of the next node of
// worker w to a value other than the one the node has, in its own
// transaction, and returns the node and the value. Worker Index owns items
// Index, Index+Width, …: concurrent writers of one block never touch one node,
// whatever the item count.
func (s *state) writeU(ctx context.Context, round int, w perf.Worker) (id uint64, u uint32, err error) {
	width := int64(max(w.Width, 1))
	per := int64(len(s.items)) / width
	if per < 1 {
		return 0, 0, fmt.Errorf("indexes: %d Item nodes cannot give each of %d workers its own node; raise %s", len(s.items), width, perf.PropScale)
	}
	slot := int64(w.Index) + (w.Iter%per)*width
	id = s.items[slot]
	// A step of 1 to valuesU-1 from the last value, so the value always
	// changes. The first write to an item always changes it: it has no u.
	step := 1 + mix(uint64(round)<<48^uint64(w.Iter/per)<<32^uint64(slot))%(valuesU-1) //nolint:gosec // G115: bit patterns
	u = (s.lastU[slot].Load() + uint32(step)) % valuesU                                //nolint:gosec // G115: step < valuesU
	if err := s.pg.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		return tx.SetNodeProperty(ctx, id, propU, lpg.Int64Value(int64(u)))
	}); err != nil {
		return 0, 0, err
	}
	s.lastU[slot].Store(u)
	return id, u, nil
}

// newVerify checks the index on Item.u against the store, when it exists:
// for every Item node holding u, an equality seek of its value finds it, and
// the index holds exactly as many entries as nodes hold u. Every built
// property index is also checked against its naive range answers.
func (f *family) newVerify(perf.Params) (perf.Task, error) {
	return &task{do: func(ctx context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
		s, err := f.get(rc)
		if err != nil {
			return perf.Result{}, err
		}
		var checks int64
		for _, b := range []struct {
			slot int
			kind string
		}{{0, kindNode}, {1, kindRel}} {
			if s.ids[b.slot].Load() == 0 {
				continue
			}
			for q := range queryTable {
				_, got, err := s.seek(ctx, b.kind, false, q)
				if err != nil {
					return perf.Result{}, err
				}
				if want := s.expected(b.kind, false, q); got != want {
					return perf.Result{}, fmt.Errorf("%w: %s range query %d: digest %016x, naive %016x", ErrVerify, b.kind, q, got, want)
				}
				checks++
			}
		}
		if s.ids[2].Load() != 0 {
			n, err := s.verifyWrite(ctx)
			if err != nil {
				return perf.Result{}, err
			}
			checks += n
		}
		return perf.Result{Count: checks}, nil
	}}, nil
}

// verifyWrite checks the Item.u index against every Item node's stored u.
func (s *state) verifyWrite(ctx context.Context) (int64, error) {
	r, err := s.read(ctx)
	if err != nil {
		return 0, err
	}
	defer r.view.Close()
	snap := r.view.PagedSnapshot()
	idx, ok := r.k.FindIndex(snap, index.EntityNode, s.lItem, s.pU)
	if !ok {
		return 0, fmt.Errorf("%w: %s", ErrNotBuilt, nameWrite)
	}
	nc, pc, sc := r.k.NodeCursor(), r.k.PropertyCursor(), r.k.IndexSeekCursor()
	defer nc.Close()
	defer pc.Close()
	defer sc.Close()
	var holders int64
	for _, id := range s.items {
		ok, err := nc.Single(ctx, snap, id)
		if err != nil || !ok {
			return 0, errors.Join(fmt.Errorf("%w: Item node %d missing", ErrVerify, id), err)
		}
		if err := nc.Properties(pc); err != nil {
			return 0, err
		}
		found, err := pc.Find(s.pU)
		if err != nil {
			return 0, err
		}
		if !found {
			continue
		}
		u, err := pc.Value()
		if err != nil {
			return 0, err
		}
		holders++
		sc.SeekEqual(ctx, snap, idx, u)
		hit := false
		for sc.Next() {
			hit = hit || sc.ID() == id
		}
		if err := sc.Err(); err != nil {
			return 0, err
		}
		if !hit {
			return 0, fmt.Errorf("%w: node %d holds u but the index does not find it", ErrVerify, id)
		}
	}
	all := r.k.IndexSeekCursor()
	defer all.Close()
	all.SeekRange(ctx, snap, idx, nil, nil)
	var entries int64
	for all.Next() {
		entries++
	}
	if err := all.Err(); err != nil {
		return 0, err
	}
	if entries != holders {
		return 0, fmt.Errorf("%w: index %s holds %d entries, %d nodes hold u", ErrVerify, nameWrite, entries, holders)
	}
	return holders, nil
}
