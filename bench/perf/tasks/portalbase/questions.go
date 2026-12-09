package portalbase

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"slices"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/feed"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// The question catalogue of docs/benchmarks/portalbase-questions.md (rmp
// #3300): 100 questions over the loaded Portal BASE graph, each a measured
// task. Three task types run it:
//
//   - PortalBaseQuestions (fixture build, unit row) builds the run's question
//     state over the opened store: the parameter pools of the catalogue's § 3,
//     the P1 and P2 projections of § 9.1, and (in Verify) the baseline label
//     and relationship-type counts that the write block must restore.
//   - PortalBaseQuestion(id) (unit question) runs one read or algorithm
//     question; it is safe in parallel blocks.
//   - PortalBaseWrite(id) (Serial, unit question) runs one write question
//     (section G) through Engine.RunInTx.
//
// One execution counts 1. SetupWorker draws the parameters, Do runs the
// query or the algorithm only, Verify digests the result and runs the
// question's own check, and Teardown compares the result with the section's
// golden file at scale tiny.

// QuestionUnit is the unit of PortalBaseQuestion and PortalBaseWrite: one
// execution of one question.
const QuestionUnit = "question"

// Question kinds.
type qKind uint8

const (
	qRead  qKind = iota + 1 // Cypher through Engine.Run
	qWrite                  // Cypher through Engine.RunInTx (PortalBaseWrite)
	qAlgo                   // a GoGraph Go API call on a projection
)

// question is one catalogue entry. Every field is fixed at declaration; a
// question value is immutable and safe for concurrent reads.
//
// A read or write question sets cypher; an algorithm question sets run and
// rows. pools lists the parameter pools (questions_pools.go) whose sizes bound
// the drawn tuple, one element per pool, in order; params turns the drawn
// tuple into the query parameters (nil: the question has none).
type question struct {
	id      string // "Q001" … "Q100"
	section byte   // 'A' … 'G'
	kind    qKind
	cypher  string
	pools   []string
	params  func(d *draw) (map[string]expr.Value, error)
	// ordered marks a result whose row order is defined (a final ORDER BY,
	// or a single row): the digest is then order-sensitive; otherwise rows
	// are digested as a multiset.
	ordered bool
	// setCols names list columns whose element order is undefined (pattern
	// comprehensions, collect without ORDER BY): their elements are digested
	// as a multiset.
	setCols []string
	// prepare, when set, runs once per question state before the first
	// execution, unmeasured (SetupWorker); its value is passed to run, rows
	// and check. Use it for per-question projections or lookups.
	prepare func(ctx context.Context, s *questionState) (any, error)
	// run is the measured body of an algorithm question; rows renders its
	// output as result rows (columns, then row-major values) after the clock
	// stops.
	run  func(ctx context.Context, s *questionState, prep any, args map[string]expr.Value) (any, error)
	rows func(s *questionState, prep, out any, args map[string]expr.Value) (cols []string, vals [][]expr.Value, err error)
	// check, when set, runs in Verify after the digest, for example Q100's
	// restoration check; an error fails the run.
	check func(ctx context.Context, s *questionState, res *qResult) error
}

// sections lists the catalogue's sections in order. Each section function
// lives in its own file, questions_<section>.go, and returns its questions in
// catalogue order.
func sections() [][]question {
	return [][]question{sectionA(), sectionB(), sectionC(), sectionD(), sectionE(), sectionF(), sectionG()}
}

// catalogue is the immutable question catalogue, in catalogue order, and its
// index by id.
type catalogue struct {
	list []question
	byID map[string]int
}

var questionCatalogue = sync.OnceValues(func() (*catalogue, error) {
	c := &catalogue{byID: map[string]int{}}
	for _, sec := range sections() {
		for _, q := range sec {
			if err := q.validate(); err != nil {
				return nil, err
			}
			if _, dup := c.byID[q.id]; dup {
				return nil, fmt.Errorf("portalbase: question %s declared twice", q.id)
			}
			c.byID[q.id] = len(c.list)
			c.list = append(c.list, q)
		}
	}
	return c, nil
})

// lookupQuestion returns the question with id.
func lookupQuestion(id string) (*question, error) {
	c, err := questionCatalogue()
	if err != nil {
		return nil, err
	}
	i, ok := c.byID[id]
	if !ok {
		return nil, fmt.Errorf("%w: question %q is not in the catalogue", perf.ErrInvalidValue, id)
	}
	return &c.list[i], nil
}

func (q *question) validate() error {
	bad := func(why string) error { return fmt.Errorf("portalbase: question %s: %s", q.id, why) }
	if len(q.id) != 4 || q.id[0] != 'Q' || q.section < 'A' || q.section > 'G' {
		return bad("id must be Qnnn and section A–G")
	}
	switch q.kind {
	case qRead, qWrite:
		if q.cypher == "" || q.run != nil || q.rows != nil {
			return bad("a Cypher question sets cypher only")
		}
	case qAlgo:
		if q.cypher != "" || q.run == nil || q.rows == nil {
			return bad("an algorithm question sets run and rows, not cypher")
		}
	default:
		return bad("unknown kind")
	}
	if (len(q.pools) > 0) != (q.params != nil) {
		return bad("pools and params go together")
	}
	for i, p := range q.pools {
		base, other := poolRef(p)
		if !slices.Contains(poolNames(), base) {
			return bad("unknown pool " + p)
		}
		if other && (i == 0 || mustBase(q.pools[i-1]) != base) {
			return bad(p + " must follow an element of the same pool")
		}
	}
	return nil
}

func mustBase(p string) string { b, _ := poolRef(p); return b }

// questionState is the run state of the question tasks, built by
// PortalBaseQuestions over the opened store.
//
// Concurrency: every field is immutable once PortalBaseQuestions' Verify has
// returned, except prep, whose entries are filled once each under their
// sync.Once; the engine is safe for concurrent queries and the projections
// are immutable, so any number of question workers may share the state.
type questionState struct {
	engine   *cypher.Engine
	graph    *lpg.Graph[string, float64]
	scale    string
	seed     uint64
	pools    map[string][]expr.Value
	p1, p2   *projection
	baseline Volumes
	prep     map[string]*prepared
}

type prepared struct {
	once sync.Once
	v    any
	err  error
}

// Close implements io.Closer; the state holds no resource of its own (the
// store belongs to Store).
func (*questionState) Close() error { return nil }

var _ io.Closer = (*questionState)(nil)

// prepared returns q's prepared value, computing it once.
func (s *questionState) prepared(ctx context.Context, q *question) (any, error) {
	if q.prepare == nil {
		return nil, nil
	}
	p := s.prep[q.id]
	p.once.Do(func() { p.v, p.err = q.prepare(ctx, s) })
	return p.v, p.err
}

// newQuestionState builds the state over e and g: pools and projections
// (the measured work of PortalBaseQuestions). It returns the rows read.
func newQuestionState(ctx context.Context, e *cypher.Engine, g *lpg.Graph[string, float64], scale string, seed uint64) (*questionState, int64, error) {
	c, err := questionCatalogue()
	if err != nil {
		return nil, 0, err
	}
	s := &questionState{engine: e, graph: g, scale: scale, seed: seed, prep: make(map[string]*prepared, len(c.list))}
	for i := range c.list {
		s.prep[c.list[i].id] = &prepared{}
	}
	var rows int64
	if s.pools, rows, err = buildPools(ctx, e); err != nil {
		return nil, 0, err
	}
	var n1, n2 int64
	if s.p1, n1, err = buildAwardProjection(ctx, e); err != nil {
		return nil, 0, err
	}
	if s.p2, n2, err = buildCoBiddingProjection(ctx, e); err != nil {
		return nil, 0, err
	}
	return s, rows + n1 + n2, nil
}

// draw is one execution's parameter draw: item Item of the question's
// parameter feed, the drawn tuple (one index per pool), and the worker.
type draw struct {
	Item  int64
	W     perf.Worker
	tuple []int64
	pools []string
	s     *questionState
}

// Value returns the pool value that tuple element k selects. For a pool
// reference "<pool>/other" it is a different element of the same pool than
// element k-1's.
func (d *draw) Value(k int) expr.Value {
	base, other := poolRef(d.pools[k])
	i := d.tuple[k]
	if other && i >= d.tuple[k-1] {
		i++
	}
	return d.s.pools[base][i]
}

// questionSeed is the seed of question id's parameter feed under the run
// seed: distinct questions draw independently.
func questionSeed(seed uint64, id string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(id)) // hash.Hash.Write never fails
	return seed ^ h.Sum64()
}

// drawer draws the parameter tuples of one question for one task instance:
// item Iter·Width + Index of feed.NewParams(questionSeed, bounds, 0), so the
// draw depends only on (seed, question, Worker). It keeps the feed between
// executions so consecutive iterations cost one Next each.
type drawer struct {
	g     *feed.Gen[[]int64]
	width int
	next  int64 // the Iter the next g.Next(index) returns
	index int
}

func (dr *drawer) draw(s *questionState, q *question, w perf.Worker) (draw, error) {
	d := draw{Item: w.Iter*int64(w.Width) + int64(w.Index), W: w, pools: q.pools, s: s}
	if len(q.pools) == 0 {
		return d, nil
	}
	if dr.g == nil || dr.width != w.Width || dr.index != w.Index || dr.next > w.Iter {
		bounds := make([]int64, len(q.pools))
		for k, p := range q.pools {
			base, other := poolRef(p)
			n := int64(len(s.pools[base]))
			if other {
				n--
			}
			if n < 1 {
				return d, fmt.Errorf("%w: question %s: pool %s has too few values (%d)", ErrNoState, q.id, p, len(s.pools[base]))
			}
			bounds[k] = n
		}
		g, err := feed.NewParams(questionSeed(s.seed, q.id), bounds, 0)
		if err != nil {
			return d, err
		}
		if err := g.Bind(w.Width); err != nil {
			return d, err
		}
		dr.g, dr.width, dr.index, dr.next = g, w.Width, w.Index, 0
	}
	for {
		t, err := dr.g.Next(w.Index)
		if err != nil {
			return d, err
		}
		dr.next++
		if dr.next > w.Iter {
			d.tuple = t
			return d, nil
		}
	}
}

// args returns q's parameters for d.
func (q *question) args(d *draw) (map[string]expr.Value, error) {
	if q.params == nil {
		return nil, nil
	}
	return q.params(d)
}

// qResult is the output of one execution: the result rows, row-major.
// Do fills it inside the measured region; Verify digests it.
type qResult struct {
	cols []string
	vals []expr.Value
	rows int64
	out  any // an algorithm's raw output, rendered by question.rows in Verify
}

// Row returns row i.
func (r *qResult) Row(i int64) []expr.Value {
	n := int64(len(r.cols))
	return r.vals[i*n : (i+1)*n]
}

// drain runs a Cypher question and consumes every row (Engine.Run for reads,
// Engine.RunInTx for writes): the measured body, as for CypherQuery
// (docs/benchmark-framework.md § 5.2).
func (r *qResult) drain(ctx context.Context, e *cypher.Engine, write bool, text string, args map[string]expr.Value) error {
	r.vals, r.cols, r.rows, r.out = r.vals[:0], nil, 0, nil
	run := e.Run
	if write {
		run = e.RunInTx
	}
	res, err := run(ctx, text, args)
	if err != nil {
		return err
	}
	r.cols = res.Columns()
	for res.Next() {
		r.rows++
		for i := range r.cols {
			r.vals = append(r.vals, res.ValueAt(i))
		}
	}
	return errors.Join(res.Err(), res.Close())
}

// execute runs q once with args: the measured work of a question execution.
func (s *questionState) execute(ctx context.Context, q *question, prep any, args map[string]expr.Value, r *qResult) error {
	switch q.kind {
	case qAlgo:
		r.vals, r.cols, r.rows = r.vals[:0], nil, 0
		out, err := q.run(ctx, s, prep, args)
		r.out = out
		return err
	default:
		return r.drain(ctx, s.engine, q.kind == qWrite, q.cypher, args)
	}
}

// finish renders an algorithm's output into rows, then digests the result
// and runs q's check: the unmeasured verification of one execution.
func (s *questionState) finish(ctx context.Context, q *question, prep any, args map[string]expr.Value, r *qResult) (golden, error) {
	if q.kind == qAlgo {
		cols, rows, err := q.rows(s, prep, r.out, args)
		if err != nil {
			return golden{}, err
		}
		r.cols, r.vals, r.rows = cols, r.vals[:0], int64(len(rows))
		for _, row := range rows {
			if len(row) != len(cols) {
				return golden{}, fmt.Errorf("portalbase: %s: a row has %d values for %d columns", q.id, len(row), len(cols))
			}
			r.vals = append(r.vals, row...)
		}
	}
	g := digestResult(s.graph, q, r)
	if q.check != nil {
		if err := q.check(ctx, s, r); err != nil {
			return golden{}, fmt.Errorf("portalbase: %s: %w", q.id, err)
		}
	}
	return g, nil
}

// goldenScope is the golden-file scope of a run: the synthetic sample of seed.
func goldenScope(seed uint64) string { return fmt.Sprintf("tiny-s%d", seed) }

// goldenItem returns the golden-file item that holds the result of draw
// item: a question without pools takes no parameter, so every draw has the
// result of item 0 and the golden file holds that item only.
func (q *question) goldenItem(item int64) int64 {
	if len(q.pools) == 0 {
		return 0
	}
	return item
}

// goldenName is the golden-file name of item item of question id.
func goldenName(id string, item int64) string { return fmt.Sprintf("%s@%d", id, item) }

// ---- task types ---------------------------------------------------------------

var questionPackages = []string{"cypher", "cypher/exec", "cypher/expr", "graph/lpg", "graph/index",
	"graph/csr", "search", "search/centrality", "search/community"}

func (f *family) questionTypes() []*perf.TaskType {
	idParam := []perf.ParamSpec{{Name: "id", Kind: perf.KindString, Required: true, Doc: "question id, Q001–Q100 (docs/benchmarks/portalbase-questions.md)"}}
	checkKind := func(write bool) func(perf.Params) error {
		return func(p perf.Params) error {
			id, err := p.Str("id")
			if err != nil {
				return err
			}
			q, err := lookupQuestion(id)
			if err != nil {
				return err
			}
			if (q.kind == qWrite) != write {
				want := "PortalBaseQuestion"
				if q.kind == qWrite {
					want = "PortalBaseWrite"
				}
				return fmt.Errorf("%w: question %s runs with %s", perf.ErrInvalidValue, id, want)
			}
			return nil
		}
	}
	return []*perf.TaskType{
		{Name: "PortalBaseQuestions", Unit: "row", Serial: true, Fixture: true, Packages: []string{"cypher", "graph/adjlist", "graph/csr"}, New: f.newQuestions},
		{Name: "PortalBaseQuestion", Unit: QuestionUnit, Packages: questionPackages, Params: idParam, Check: checkKind(false), New: f.newQuestion},
		{Name: "PortalBaseWrite", Unit: QuestionUnit, Serial: true, Packages: []string{"cypher", "cypher/exec", "graph/lpg", "graph/mvcc", "store/txn", "store/wal"},
			Params: idParam, Check: checkKind(true), New: f.newQuestion},
	}
}

// newQuestions builds the question state over the opened store. Count: rows
// read for the pools and projections. Verify records the baseline volumes the
// write block must restore and annotates the pool sizes.
func (f *family) newQuestions(perf.Params) (perf.Task, error) {
	var (
		st   *Store
		qs   *questionState
		seed uint64
	)
	t := &task{}
	t.setup = func(_ context.Context, rc *perf.RunContext) error {
		var err error
		if st, err = f.located(rc); err != nil {
			return err
		}
		if st.Engine() == nil {
			return fmt.Errorf("%w: run PortalBaseOpen first", ErrNoState)
		}
		if seed, err = rc.Seed(); err != nil {
			return err
		}
		return f.k.Questions.Close(rc)
	}
	t.do = func(ctx context.Context, rc *perf.RunContext) (perf.Result, error) {
		var (
			n   int64
			err error
		)
		if qs, n, err = newQuestionState(ctx, st.Engine(), st.Graph(), st.Scale(), seed); err != nil {
			return perf.Result{}, err
		}
		if err := f.k.Questions.Put(rc, qs); err != nil {
			return perf.Result{}, err
		}
		return perf.Result{Count: n}, nil
	}
	t.verify = func(ctx context.Context, rc *perf.RunContext, _ perf.Result) (uint64, error) {
		var err error
		if qs.baseline, err = graphVolumes(ctx, qs.engine); err != nil {
			return 0, err
		}
		sizes := map[string]int{}
		d := newDigest()
		for _, p := range poolNames() {
			sizes[p] = len(qs.pools[p])
			d.str(p)
			d.u64(uint64(len(qs.pools[p])))
		}
		d.u64(uint64(qs.p1.edges)) //nolint:gosec // G115: a count
		d.u64(uint64(qs.p2.edges)) //nolint:gosec // G115: a count
		return uint64(d), errors.Join(rc.Annotate("portalbase/question_pools", sizes),
			rc.Annotate("portalbase/projections", map[string]int64{"p1_nodes": qs.p1.nodes, "p1_pairs": qs.p1.edges, "p2_nodes": qs.p2.nodes, "p2_pairs": qs.p2.edges}))
	}
	return t, nil
}

// questionTask is PortalBaseQuestion and PortalBaseWrite: one question per
// execution. One instance per worker (perf.Task).
type questionTask struct {
	f    *family
	q    *question
	s    *questionState
	dr   drawer
	d    draw
	args map[string]expr.Value
	prep any
	res  qResult
	got  golden
	ran  bool
}

var (
	_ perf.WorkerSetup = (*questionTask)(nil)
	_ perf.Verifier    = (*questionTask)(nil)
)

func (f *family) newQuestion(p perf.Params) (perf.Task, error) {
	id, err := p.Str("id")
	if err != nil {
		return nil, err
	}
	q, err := lookupQuestion(id)
	if err != nil {
		return nil, err
	}
	return &questionTask{f: f, q: q}, nil
}

func (t *questionTask) Setup(context.Context, *perf.RunContext) error {
	return errors.New("portalbase: question tasks are prepared with SetupWorker")
}

// SetupWorker draws the execution's parameters and runs the question's
// preparation, outside the measured region.
func (t *questionTask) SetupWorker(ctx context.Context, rc *perf.RunContext, w perf.Worker) error {
	s, ok := t.f.k.Questions.Get(rc)
	if !ok {
		return fmt.Errorf("%w: run PortalBaseQuestions first", ErrNoState)
	}
	t.s, t.ran = s, false
	var err error
	if t.d, err = t.dr.draw(s, t.q, w); err != nil {
		return err
	}
	if t.args, err = t.q.args(&t.d); err != nil {
		return fmt.Errorf("portalbase: %s: %w", t.q.id, err)
	}
	t.prep, err = s.prepared(ctx, t.q)
	return err
}

// Do runs the question once: Engine.Run (or RunInTx) and every row read, or
// the algorithm call.
func (t *questionTask) Do(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
	if err := t.s.execute(ctx, t.q, t.prep, t.args, &t.res); err != nil {
		return perf.Result{}, fmt.Errorf("portalbase: %s: %w", t.q.id, err)
	}
	return perf.Result{Count: 1}, nil
}

// Verify digests the result and runs the question's check.
func (t *questionTask) Verify(ctx context.Context, _ *perf.RunContext, _ perf.Worker, _ perf.Result) (uint64, error) {
	g, err := t.s.finish(ctx, t.q, t.prep, t.args, &t.res)
	if err != nil {
		return 0, err
	}
	t.got, t.ran = g, true
	return g.Digest, nil
}

// Teardown compares the result with the section's golden file at scale tiny
// (the synthetic sample); real data has no golden results.
func (t *questionTask) Teardown(context.Context, *perf.RunContext, perf.Result) error {
	if !t.ran || t.s.scale != perf.ScaleTiny {
		return nil
	}
	t.ran = false
	gf, err := sectionGolden(t.q.section)
	if err != nil {
		return err
	}
	return gf.check(goldenScope(t.s.seed), goldenName(t.q.id, t.q.goldenItem(t.d.Item)), t.got)
}

// ---- parameter helpers ------------------------------------------------------------

// poolParams returns a params function that binds tuple element k to the
// parameter names[k]. An element drawn from WINDOWS binds $from and $to (its
// name must be "").
func poolParams(names ...string) func(d *draw) (map[string]expr.Value, error) {
	return func(d *draw) (map[string]expr.Value, error) {
		if len(names) != len(d.pools) {
			return nil, fmt.Errorf("%d parameter names for %d pools", len(names), len(d.pools))
		}
		out := make(map[string]expr.Value, len(names)+1)
		for k, n := range names {
			if base, _ := poolRef(d.pools[k]); base == PoolWindows {
				from, to, err := window(d.Value(k))
				if err != nil {
					return nil, err
				}
				out["from"], out["to"] = from, to
				continue
			}
			out[n] = d.Value(k)
		}
		return out, nil
	}
}

// oneParam is poolParams for a question with one pool.
func oneParam(name string) func(d *draw) (map[string]expr.Value, error) { return poolParams(name) }
