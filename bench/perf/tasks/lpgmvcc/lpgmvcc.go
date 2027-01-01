// Package lpgmvcc is the benchmark task family of the labelled property graph
// (graph/lpg) on the paged engine (graph/lpg/paged, sprint 382) and its MVCC
// machinery (graph/mvcc, undo-based versions): versioned write transactions,
// snapshot reads and constraint-checked writes. Old versions are purged in the
// background by the store's purger; the in-memory engine's synchronous vacuum
// task was retired with that engine's version chains (rmp #3484).
//
// Responsibility: measure graph/lpg, graph/lpg/paged and graph/mvcc at the
// published concurrency levels, separating mechanism cost (keys "disjoint":
// every worker writes its own nodes) from data contention (keys "hot": every
// worker writes the same few nodes). Under hot keys a serialization conflict is
// an expected outcome, counted in Record.Expected and never hidden; under
// disjoint keys a conflict, like any other error, fails the run. Durability
// (rmp #3252) and indexes (rmp #3244) belong to other families.
//
// Every write runs in Graph.ApplyVersionedCtx through Graph.Writer; a failed
// closure abandons its transaction so a partial write is never published. The
// run state counts the commits and aborts the tasks caused, and MVCCVerify
// checks them against the engine's own counters (paged.Graph.WriteCounts), so a lost
// or phantom commit fails the run. Inputs are a pure function of (round,
// Worker.Index, Worker.Iter), never of scheduling (Lucene §11 #13, #14).
//
// Concurrency: task instances are per worker (perf.Task); the run state is
// shared through the RunContext and safe for concurrent use: the graph is
// lpg.Graph (safe for concurrent use), the counters are atomics, and the
// pinned snapshot is guarded by a mutex.
package lpgmvcc

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// Properties registered by Register.
const (
	// PropFailRound makes every write task fail with ErrInjected in that
	// round (-1: never), to prove that an unexpected error fails the run.
	PropFailRound = "lpgmvcc.fail.round"
)

// Sentinel errors.
var (
	// ErrInjected is the unexpected failure PropFailRound injects.
	ErrInjected = errors.New("lpgmvcc: injected failure")
	// ErrNoState is returned by a task that runs before MVCCOpen.
	ErrNoState = errors.New("lpgmvcc: no graph: run MVCCOpen first")
	// ErrVerify is wrapped by every verification failure.
	ErrVerify = errors.New("lpgmvcc: verification failed")
)

// Key modes.
const (
	keysDisjoint = "disjoint"
	keysHot      = "hot"
)

// Labels and property keys of the generated graph.
const (
	labelItem    = "Item"
	labelCreated = "Created"
	labelTag     = "Tag"
	relLink      = "LINK"
	propV        = "v"
	propW        = "w" // the property EdgeCreate creates its relationship with
)

// scaleNodes maps a scale name to the base node count.
func scaleNodes(scale string) (int, error) {
	switch scale {
	case perf.ScaleTiny:
		return 1 << 10, nil
	case perf.ScaleSmall:
		return 1 << 14, nil
	case perf.ScaleLarge:
		return 1 << 18, nil
	}
	return 0, fmt.Errorf("lpgmvcc: %s %q is not tiny, small or large", perf.PropScale, scale)
}

// mix is the splitmix64 finaliser.
func mix(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	return x ^ x>>31
}

// strHash is FNV-1a over s: a deterministic, process-independent hash.
func strHash(s string) uint64 {
	h := uint64(0xcbf29ce484222325)
	for i := range len(s) {
		h ^= uint64(s[i])
		h *= 0x100000001b3
	}
	return h
}

// state is the run state: the graph, its base node keys and the outcome
// counters. Safe for concurrent use (see the package documentation).
type state struct {
	g       *lpg.Graph[string, float64]
	keys    []string
	hot     int
	schema  bool
	base    mvcc.WriteCounts
	nodes0  uint64 // live nodes after open
	commits atomic.Int64
	aborts  atomic.Int64
	churn   atomic.Int64
	created atomic.Int64 // nodes created by committed NodeCreate executions

	mu        sync.Mutex
	pin       *lpg.Snapshot
	pinN      int
	pinDigest uint64
	pinChurn  int64
}

// Close releases a pinned snapshot and stops the graph's vacuum goroutine.
func (s *state) Close() error {
	s.mu.Lock()
	if s.pin != nil {
		s.g.EndRead(s.pin)
		s.pin = nil
	}
	s.mu.Unlock()
	return s.g.Close()
}

// node returns the base node a worker targets in its k-th slot: under disjoint
// keys worker w owns the nodes j ≡ w (mod maxWorkers) at every sweep level, so
// the relationships it creates join only its own nodes and no two workers ever
// write adjacent nodes, whatever the width (sprint 382 decision D598: with
// ownership j ≡ w (mod width), relationships made at one level joined nodes
// that two workers relabelled concurrently at the next, a real write skew on
// the label-pair counters). Under hot keys every worker shares the first hot
// nodes.
func (s *state) node(keys string, w perf.Worker, k int64) (string, error) {
	n := int64(len(s.keys))
	if keys == keysHot {
		return s.keys[k%int64(s.hot)], nil
	}
	if w.Index >= maxWorkers {
		return "", fmt.Errorf("lpgmvcc: worker %d beyond the %d disjoint node sets", w.Index, maxWorkers)
	}
	per := n / maxWorkers
	if per < 1 {
		return "", fmt.Errorf("lpgmvcc: %d base nodes cannot give each of %d workers its own node; raise %s", n, maxWorkers, perf.PropScale)
	}
	return s.keys[int64(w.Index)+(k%per)*maxWorkers], nil
}

// value returns a property value unique to (round, worker, iteration,
// variant), never equal to a seeded value, so every write changes the node.
func value(round int, w perf.Worker, variant int64) int64 {
	return 1<<56 | int64(round&0xff)<<44 | int64(w.Index&0xfff)<<32 | variant<<28 | w.Iter&0xfffffff
}

// write runs fn in one versioned write transaction of session sess and
// accounts its outcome:
// a commit when it versioned something and succeeded, an abort when fn failed
// or abandon is set. A conflict is returned as is under hot keys (an expected
// outcome) and re-wrapped without %w under disjoint keys, so it fails the run.
//
// The session is what makes a worker's consecutive transactions on one node
// legal: without its read floor, a transaction can start below the commit
// frontier and refuse the worker's own previous commit as a conflict.
func (s *state) write(ctx context.Context, sess *lpg.Session[string, float64], keys string, abandon bool, fn func(lpg.WriteView[string, float64]) error) error {
	var o txOutcome
	err := sess.ApplyVersionedCtx(ctx, o.body(s.g, abandon, fn))
	// On the paged engine the transaction is one paged.Tx (D565): a body that
	// succeeded commits when ApplyVersionedCtx returns nil, and a commit-time
	// refusal (a write-write conflict found at commit) is an abort.
	if errors.Is(err, mvcc.ErrNoUndoStream) {
		o.ran = false // no transaction began: neither a commit nor an abort
	}
	o.committed = o.ran && o.ferr == nil && !abandon && err == nil
	if o.ran && o.ferr == nil && !abandon && err != nil {
		o.ferr = err
	}
	s.account(&o, abandon)
	return classify(keys, err)
}

// txOutcome is what one versioned write transaction did: whether its body
// ran, whether it committed versions, and the body's own error.
type txOutcome struct {
	ran, committed bool
	ferr           error
}

// body returns the transaction function of fn: it runs fn through the
// graph's writer, abandons the transaction when fn failed or abandon is set,
// and records the outcome in o.
func (o *txOutcome) body(g *lpg.Graph[string, float64], abandon bool, fn func(lpg.WriteView[string, float64]) error) func(lpg.WriteTx) error {
	return func(tx lpg.WriteTx) error {
		o.ran = true
		o.ferr = fn(g.Writer(tx))
		if o.ferr == nil {
			o.ferr = tx.Err()
		}
		if o.ferr != nil || abandon {
			tx.Abandon()
			return o.ferr
		}
		return nil
	}
}

// account adds o to the run's commit and abort counters.
func (s *state) account(o *txOutcome, abandon bool) {
	switch {
	case o.ran && (o.ferr != nil || abandon):
		s.aborts.Add(1)
	case o.committed:
		s.commits.Add(1)
	}
}

// classify returns a write's error: a conflict as is under hot keys (an
// expected outcome) and re-wrapped without %w under disjoint keys, so it
// fails the run.
func classify(keys string, err error) error {
	if err != nil && keys == keysDisjoint &&
		(errors.Is(err, mvcc.ErrSerializationConflict)) {
		return fmt.Errorf("lpgmvcc: conflict under disjoint keys: %v", err) //nolint:errorlint // deliberately not wrapped: a disjoint-key conflict must not match TaskType.Expected
	}
	return err
}

// verifyNodes checks that the graph gained exactly the nodes the committed
// NodeCreate executions counted.
func (s *state) verifyNodes() error {
	got, err := s.g.Order(context.Background())
	if err != nil {
		return err
	}
	if want := s.nodes0 + uint64(s.created.Load()); got != want { //nolint:gosec // G115: counter >= 0
		return fmt.Errorf("%w: the graph holds %d live nodes; open left %d and NodeCreate counted %d created", ErrVerify, got, s.nodes0, s.created.Load())
	}
	return nil
}

// scan returns the digest of property v over the first n base nodes, read as
// of snap (nil: the present).
func (s *state) scan(n int, snap *lpg.Snapshot) uint64 {
	vals, oks := make([]lpg.PropertyValue, n), make([]bool, n)
	s.read(vals, oks, snap)
	return digestValues(vals, oks)
}

// read reads property v of the first len(vals) base nodes as of snap (nil:
// the present) into vals and oks: the measured scan, which keeps what the
// graph returned and computes nothing.
func (s *state) read(vals []lpg.PropertyValue, oks []bool, snap *lpg.Snapshot) {
	for i, k := range s.keys[:len(vals)] {
		vals[i], oks[i] = s.g.GetNodePropertyAsOf(k, propV, snap)
	}
}

// digestValues is the digest of a scan read: an absent value counts as -1.
func digestValues(vals []lpg.PropertyValue, oks []bool) uint64 {
	var d uint64
	for i, v := range vals {
		x, _ := v.Int64()
		if !oks[i] {
			x = -1
		}
		d += mix(uint64(i)<<40 ^ uint64(x)) //nolint:gosec // G115: bit patterns
	}
	return d
}

// task adapts closures to perf.Task, perf.WorkerSetup and perf.Verifier; nil
// setup, setupWorker, verify and teardown do nothing (verify keeps Do's
// digest). setupWorker, when non-nil, replaces setup and receives the
// execution's Worker, so the execution's input is prepared before the clock
// starts; verify digests the output after it stops.
type task struct {
	setup       func(context.Context, *perf.RunContext) error
	setupWorker func(context.Context, *perf.RunContext, perf.Worker) error
	do          func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error)
	verify      func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error)
	teardown    func(context.Context, *perf.RunContext, perf.Result) error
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

func (t *task) Verify(ctx context.Context, rc *perf.RunContext, w perf.Worker, res perf.Result) (uint64, error) {
	if t.verify == nil {
		return res.Digest, nil
	}
	return t.verify(ctx, rc, w, res)
}

func (t *task) Do(ctx context.Context, rc *perf.RunContext, w perf.Worker) (perf.Result, error) {
	return t.do(ctx, rc, w)
}

func (t *task) Teardown(ctx context.Context, rc *perf.RunContext, res perf.Result) error {
	if t.teardown == nil {
		return nil
	}
	return t.teardown(ctx, rc, res)
}

// family holds the state key shared by the task constructors of one registry.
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

// session returns the run state and a session of the task instance's own,
// created on the instance's first execution against that state: one session
// per worker, as one per client connection.
func (f *family) session(rc *perf.RunContext, s *state, sess *lpg.Session[string, float64]) (*state, *lpg.Session[string, float64], error) {
	cur, err := f.get(rc)
	if err != nil {
		return nil, nil, err
	}
	if cur != s || sess == nil {
		sess = cur.g.NewSession()
	}
	return cur, sess, nil
}

// injected reports ErrInjected when the current round is PropFailRound.
func injected(rc *perf.RunContext) error {
	r, err := rc.PropInt(PropFailRound)
	if err != nil {
		return err
	}
	if int64(rc.Round()) == r {
		return ErrInjected
	}
	return nil
}

// Register declares the family's properties and task types.
func Register(reg *perf.Registry) error {
	f := &family{key: perf.NewStateKey[*state]("lpgmvcc.graph")}
	pkgs := []string{"graph/lpg", "graph/mvcc"}
	// The single-key operations also name the paged-engine record store they
	// read and write, and the undo store when they overwrite or roll back
	// records in place (measured per task with a coverage build, rmp #3592).
	recordPkgs := []string{"graph/lpg", "graph/mvcc", "store/record"}
	undoPkgs := []string{"graph/lpg", "graph/mvcc", "store/record", "store/undo"}
	// mvcc.ErrNoUndoStream is the paged engine's typed backpressure when more
	// transactions write at once than it has undo streams (paged.Options.
	// Streams, default 256; sprint decision D560: retryable): at 1024 workers
	// it is an expected, counted outcome under either key mode, never a
	// hidden one.
	expected := []error{mvcc.ErrSerializationConflict, mvcc.ErrNoUndoStream}
	keysParam := perf.ParamSpec{Name: "keys", Kind: perf.KindString, Default: keysDisjoint, Doc: "disjoint (per-worker nodes) or hot (shared nodes)"}
	nParam := perf.ParamSpec{Name: "n", Kind: perf.KindInt, Default: "256", Doc: "base nodes scanned"}

	errs := make([]error, 0, 20)
	errs = append(errs,
		reg.RegisterProperty(perf.ParamSpec{Name: PropFailRound, Kind: perf.KindInt, Default: "-1", Doc: "round in which write tasks fail (-1: never)"}),
		reg.Register(&perf.TaskType{
			Name: "MVCCOpen", Unit: "node", Fixture: true, Packages: []string{"graph/lpg", "graph/lpg/paged", "store/index"},
			Params: []perf.ParamSpec{
				{Name: "hot", Kind: perf.KindInt, Default: "4", Doc: "nodes shared by every worker under hot keys"},
				{Name: "schema", Kind: perf.KindBool, Default: "false", Doc: "declare Item.v as required INTEGER (store constraints)"},
			},
			New: f.newOpen,
		}),
	)
	for _, w := range []struct {
		name, unit string
		pkgs       []string
		nodes      int64
		check      func(perf.Params) error
		fn         func(*state, perf.Worker, int, string) (func(lpg.WriteView[string, float64]) error, uint64, bool, error)
	}{
		{"NodeCreate", "node", recordPkgs, 1, checkNodeCreate, f.nodeCreate},
		{"EdgeCreate", "edge", recordPkgs, 0, nil, f.edgeCreate},
		{"PropSet", "write", recordPkgs, 0, nil, f.propSet},
		{"LabelAddRemove", "write", undoPkgs, 0, nil, f.labelAddRemove},
		{"CommitAbortMix", "tx", undoPkgs, 0, nil, f.commitAbort},
		{"SchemaValidatedWrite", "write", []string{"graph/lpg", "graph/lpg/paged", "store/index", "graph/mvcc"}, 0, nil, f.schemaWrite},
	} {
		errs = append(errs, reg.Register(&perf.TaskType{
			Name: w.name, Unit: w.unit, Packages: w.pkgs, Expected: expected,
			Params: []perf.ParamSpec{keysParam}, Check: w.check, New: f.newWrite(w.nodes, w.fn),
		}))
	}
	errs = append(errs,
		reg.Register(&perf.TaskType{Name: "PropGet", Unit: "read", Packages: recordPkgs, Params: []perf.ParamSpec{keysParam}, New: f.newPropGet}),
		reg.Register(&perf.TaskType{Name: "MVCCChurn", Unit: "write", Packages: pkgs, Params: []perf.ParamSpec{nParam}, New: f.newChurn}),
		reg.Register(&perf.TaskType{Name: "SnapshotPin", Unit: "node", Packages: pkgs, Params: []perf.ParamSpec{nParam}, New: f.newPin}),
		reg.Register(&perf.TaskType{
			Name: "SnapshotRead", Unit: "node", Packages: pkgs,
			Params: []perf.ParamSpec{nParam, {Name: "pinned", Kind: perf.KindBool, Default: "false", Doc: "read through the snapshot SnapshotPin opened"}},
			New:    f.newSnapshotRead,
		}),
		reg.Register(&perf.TaskType{
			Name: "SnapshotCheck", Unit: "check", Packages: pkgs,
			Params: []perf.ParamSpec{{Name: "wait", Kind: perf.KindDuration, Default: "10s", Doc: "longest wait for a background commit"}},
			New:    f.newSnapshotCheck,
		}),
		reg.Register(&perf.TaskType{Name: "SnapshotRelease", Unit: "node", Packages: pkgs, New: f.newSnapshotRelease}),
		reg.Register(&perf.TaskType{Name: "MVCCVerify", Unit: "check", Packages: pkgs, New: f.newVerify}),
	)
	return errors.Join(errs...)
}

func (f *family) newOpen(p perf.Params) (perf.Task, error) {
	hot, err1 := p.Int("hot")
	withSchema, err2 := p.Bool("schema")
	if err := errors.Join(err1, err2); err != nil {
		return nil, err
	}
	if hot < 1 {
		return nil, fmt.Errorf("lpgmvcc: hot must be >= 1, got %d", hot)
	}
	return &task{do: func(ctx context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
		scale, err := rc.PropStr(perf.PropScale)
		if err != nil {
			return perf.Result{}, err
		}
		n, err := scaleNodes(scale)
		if err != nil {
			return perf.Result{}, err
		}
		s, err := open(ctx, n, int(hot), withSchema)
		if err != nil {
			return perf.Result{}, err
		}
		if err := f.key.Put(rc, s); err != nil {
			return perf.Result{}, errors.Join(err, s.Close())
		}
		return perf.Result{Count: int64(n), Digest: mix(uint64(n))}, nil //nolint:gosec // G115: n > 0
	}}, nil
}

// maxWorkers is the largest published concurrency level (1, 8, 64, 256, 1024).
const maxWorkers = 1024

// open builds the base graph on the paged engine's in-memory mode
// (fixture.NewStringGraph): n nodes "b<i>" labelled Item with v = i, written
// in batched versioned transactions (one paged transaction each), then
// optionally declares the schema as store constraints: Item.v IS NOT NULL and
// Item.v IS :: INTEGER, enforced by the paged write path at every commit.
func open(ctx context.Context, n, hot int, withSchema bool) (*state, error) {
	// Streams = 1024: one undo stream per writer at the largest published
	// level, so a run measures 1024 concurrent writers rather than the
	// engine's backpressure at 256 (paged.DefaultStreams), which would make
	// the work of a run depend on scheduling.
	g, err := fixture.NewGraph[string, float64](ctx, txn.NewStringCodec(), txn.NewFloat64WeightCodec(), &paged.Options{Streams: maxWorkers})
	if err != nil {
		return nil, err
	}
	s := &state{g: g, keys: make([]string, n), hot: min(hot, n), schema: withSchema}
	for i := range n {
		s.keys[i] = "b" + strconv.Itoa(i)
	}
	const batch = 4096
	for lo := 0; lo < n; lo += batch {
		hi := min(lo+batch, n)
		err := g.ApplyVersionedCtx(ctx, func(tx lpg.WriteTx) error {
			wv := g.Writer(tx)
			for i := lo; i < hi; i++ {
				k := s.keys[i]
				if err := errors.Join(wv.AddNode(k), wv.SetNodeLabel(k, labelItem), wv.SetNodeProperty(k, propV, lpg.Int64Value(int64(i)))); err != nil {
					tx.Abandon()
					return err
				}
			}
			return tx.Err()
		})
		if err != nil {
			return nil, errors.Join(fmt.Errorf("lpgmvcc: seed: %w", err), g.Close())
		}
	}
	pg := fixture.PagedOf(g)
	if withSchema {
		_, err1 := pg.CreateConstraint(ctx, paged.ConstraintSpec{Name: "item_v_required", Token: labelItem, PropKey: propV,
			Entity: record.SchemaNodes, Kind: index.ConstraintNotNull})
		_, err2 := pg.CreateConstraint(ctx, paged.ConstraintSpec{Name: "item_v_integer", Token: labelItem, PropKey: propV,
			TypeText: "INTEGER", Entity: record.SchemaNodes, Kind: index.ConstraintPropertyType})
		if err := errors.Join(err1, err2); err != nil {
			return nil, errors.Join(err, g.Close())
		}
	}
	s.base = pg.WriteCounts()
	if s.nodes0, err = g.Order(ctx); err != nil {
		return nil, errors.Join(err, g.Close())
	}
	return s, nil
}

// checkNodeCreate rejects NodeCreate(keys: "hot"): a creation targets a fresh
// key, so under "hot" it could only rewrite the few shared nodes and would
// count a node per execution that created none.
func checkNodeCreate(p perf.Params) error {
	keys, err := checkKeys(p)
	if err == nil && keys == keysHot {
		err = fmt.Errorf("%w: NodeCreate creates a fresh node per execution and has no hot-key form; use keys %q", perf.ErrInvalidValue, keysDisjoint)
	}
	return err
}

func checkKeys(p perf.Params) (string, error) {
	keys, err := p.Str("keys")
	if err != nil {
		return "", err
	}
	if keys != keysDisjoint && keys != keysHot {
		return "", fmt.Errorf("lpgmvcc: keys %q is neither %s nor %s", keys, keysDisjoint, keysHot)
	}
	return keys, nil
}

// newWrite builds a write task from a planner that returns the transaction
// body, the execution's digest and whether to abandon the transaction.
// nodes is the number of nodes one committed execution creates.
//
// The timed Do is the versioned write alone: SetupWorker reads the failure
// property and plans the execution (its key, value, body and digest), Do runs
// the transaction, Verify returns the planned digest, and Teardown adds the
// outcome Do recorded on the task instance to the run's counters.
func (f *family) newWrite(nodes int64, plan func(*state, perf.Worker, int, string) (func(lpg.WriteView[string, float64]) error, uint64, bool, error)) func(perf.Params) (perf.Task, error) {
	return func(p perf.Params) (perf.Task, error) {
		keys, err := checkKeys(p)
		if err != nil {
			return nil, err
		}
		w := &writeTask{f: f, keys: keys, nodes: nodes, plan: plan, inject: true}
		return &task{setupWorker: w.setupWorker, do: w.do, verify: w.verify, teardown: w.teardown}, nil
	}
}

// writeTask is one worker's write task instance: the planned execution and
// the outcome of its transaction. Not shared between goroutines (perf.Task).
type writeTask struct {
	f      *family
	keys   string
	nodes  int64
	plan   func(*state, perf.Worker, int, string) (func(lpg.WriteView[string, float64]) error, uint64, bool, error)
	after  func(*state) // run in Teardown after a successful execution; nil: none
	inject bool         // the task fails with ErrInjected in round lpgmvcc.fail.round

	s    *state
	sess *lpg.Session[string, float64]

	fail    bool // the round is lpgmvcc.fail.round
	body    func(lpg.WriteView[string, float64]) error
	digest  uint64
	abandon bool
	o       txOutcome
	tx      func(lpg.WriteTx) error
	g       *lpg.Graph[string, float64] // the graph tx writes through
}

func (t *writeTask) setupWorker(_ context.Context, rc *perf.RunContext, w perf.Worker) error {
	s, sess, err := t.f.session(rc, t.s, t.sess)
	if err != nil {
		return err
	}
	fail := false
	if t.inject {
		switch err := injected(rc); {
		case errors.Is(err, ErrInjected):
			fail = true
		case err != nil:
			return err
		}
	}
	return t.prepare(s, sess, w, rc.Round(), fail)
}

// prepare plans worker w's execution in round against s through sess: its
// body, digest and abandon flag, and the transaction function Do runs. fail
// makes Do return ErrInjected instead.
func (t *writeTask) prepare(s *state, sess *lpg.Session[string, float64], w perf.Worker, round int, fail bool) error {
	t.s, t.sess, t.fail, t.o = s, sess, fail, txOutcome{}
	var err error
	if t.body, t.digest, t.abandon, err = t.plan(s, w, round, t.keys); err != nil {
		return err
	}
	if t.g != s.g {
		t.g = s.g
		t.tx = func(tx lpg.WriteTx) error {
			t.o.ran = true
			t.o.ferr = t.body(t.g.Writer(tx))
			if t.o.ferr == nil {
				t.o.ferr = tx.Err()
			}
			if t.o.ferr != nil || t.abandon {
				tx.Abandon()
				return t.o.ferr
			}
			return nil
		}
	}
	return nil
}

func (t *writeTask) do(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
	if t.fail {
		return perf.Result{}, ErrInjected
	}
	err := t.sess.ApplyVersionedCtx(ctx, t.tx)
	// One paged transaction (D565): a body that succeeded commits when
	// ApplyVersionedCtx returns nil; a commit-time refusal is an abort.
	if errors.Is(err, mvcc.ErrNoUndoStream) {
		t.o.ran = false // no transaction began: neither a commit nor an abort
	}
	t.o.committed = t.o.ran && t.o.ferr == nil && !t.abandon && err == nil
	if t.o.ran && t.o.ferr == nil && !t.abandon && err != nil {
		t.o.ferr = err
	}
	if err != nil {
		return perf.Result{}, classify(t.keys, err)
	}
	return perf.Result{Count: 1}, nil
}

func (t *writeTask) verify(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
	return t.digest, nil
}

// teardown accounts the execution's outcome. res.Count is 1 exactly when Do
// succeeded: the engine passes Do's own Result, before any "-" zeroing.
func (t *writeTask) teardown(_ context.Context, _ *perf.RunContext, res perf.Result) error {
	if t.fail {
		return nil
	}
	t.s.account(&t.o, t.abandon)
	if res.Count == 1 {
		if t.nodes != 0 && !t.abandon {
			t.s.created.Add(t.nodes)
		}
		if t.after != nil {
			t.after(t.s)
		}
	}
	return nil
}

// nodeCreate creates a node whose key is unique to (round, worker, width,
// iteration). A creation always targets a fresh key, so it has no hot-key
// form: NodeCreate rejects keys "hot" at bind (checkNodeCreate), and creation
// contention is what disjoint keys measure at high worker counts.
func (f *family) nodeCreate(_ *state, w perf.Worker, round int, _ string) (func(lpg.WriteView[string, float64]) error, uint64, bool, error) {
	k := fmt.Sprintf("c%d.%d/%d.%d", round, w.Index, w.Width, w.Iter)
	v := value(round, w, 0)
	return func(wv lpg.WriteView[string, float64]) error {
		return errors.Join(wv.AddNode(k), wv.SetNodeLabel(k, labelCreated), wv.SetNodeProperty(k, propV, lpg.Int64Value(v)))
	}, mix(strHash(k) ^ uint64(v)), false, nil //nolint:gosec // G115: bit pattern
}

func (f *family) edgeCreate(s *state, w perf.Worker, _ int, keys string) (func(lpg.WriteView[string, float64]) error, uint64, bool, error) {
	src, err1 := s.node(keys, w, w.Iter)
	dst, err2 := s.node(keys, w, w.Iter+1)
	if err := errors.Join(err1, err2); err != nil {
		return nil, 0, false, err
	}
	// The relationship is typed at creation: a stored relationship's type is
	// immutable on the paged engine (D565), and the write view's typed create
	// carries one property, here w = 1.
	return func(wv lpg.WriteView[string, float64]) error {
		return wv.AddEdgeLabeledWithProperty(src, dst, 1, relLink, propW, lpg.Int64Value(1))
	}, mix(strHash(src)*31 ^ strHash(dst)), false, nil
}

func (f *family) propSet(s *state, w perf.Worker, round int, keys string) (func(lpg.WriteView[string, float64]) error, uint64, bool, error) {
	k, err := s.node(keys, w, w.Iter)
	if err != nil {
		return nil, 0, false, err
	}
	v := value(round, w, 1)
	return func(wv lpg.WriteView[string, float64]) error {
		return wv.SetNodeProperty(k, propV, lpg.Int64Value(v))
	}, mix(strHash(k) ^ uint64(v)), false, nil //nolint:gosec // G115: bit pattern
}

// labelAddRemove adds Tag on even iterations and removes it on the next odd
// one, from the same node.
func (f *family) labelAddRemove(s *state, w perf.Worker, _ int, keys string) (func(lpg.WriteView[string, float64]) error, uint64, bool, error) {
	k, err := s.node(keys, w, w.Iter/2)
	if err != nil {
		return nil, 0, false, err
	}
	add := w.Iter%2 == 0
	return func(wv lpg.WriteView[string, float64]) error {
		if add {
			return wv.SetNodeLabel(k, labelTag)
		}
		return wv.RemoveNodeLabel(k, labelTag)
	}, mix(strHash(k) ^ uint64(w.Iter&1)), false, nil
}

// commitAbort writes like PropSet and abandons every odd iteration.
func (f *family) commitAbort(s *state, w perf.Worker, round int, keys string) (func(lpg.WriteView[string, float64]) error, uint64, bool, error) {
	k, err := s.node(keys, w, w.Iter)
	if err != nil {
		return nil, 0, false, err
	}
	v := value(round, w, 2)
	abort := w.Iter%2 == 1
	return func(wv lpg.WriteView[string, float64]) error {
		return wv.SetNodeProperty(k, propV, lpg.Int64Value(v))
	}, mix(strHash(k) ^ uint64(v) ^ uint64(w.Iter&1)), abort, nil //nolint:gosec // G115: bit pattern
}

// schemaWrite is PropSet on a graph whose schema is declared as store
// constraints (MVCCOpen(schema: true)): the paged commit checks Item.v's
// existence and type.
func (f *family) schemaWrite(s *state, w perf.Worker, round int, keys string) (func(lpg.WriteView[string, float64]) error, uint64, bool, error) {
	if !s.schema {
		return nil, 0, false, errors.New("lpgmvcc: SchemaValidatedWrite needs MVCCOpen(schema: true)")
	}
	k, err := s.node(keys, w, w.Iter)
	if err != nil {
		return nil, 0, false, err
	}
	v := value(round, w, 3)
	return func(wv lpg.WriteView[string, float64]) error {
		return wv.SetNodeProperty(k, propV, lpg.Int64Value(v))
	}, mix(strHash(k) ^ uint64(v)), false, nil //nolint:gosec // G115: bit pattern
}

// newPropGet reads one node's v through a snapshot read: Session.BeginReadCtx,
// Graph.GetNodePropertyAsOf and Graph.EndRead. A read takes no write
// transaction, so it never conflicts and never enters the commit path.
func (f *family) newPropGet(p perf.Params) (perf.Task, error) {
	keys, err := checkKeys(p)
	if err != nil {
		return nil, err
	}
	var s *state
	var sess *lpg.Session[string, float64]
	var k string
	var v lpg.PropertyValue
	var ok bool
	return &task{
		// SetupWorker picks the node; Do is the snapshot read alone; Verify
		// checks and digests the value read.
		setupWorker: func(_ context.Context, rc *perf.RunContext, w perf.Worker) (err error) {
			if s, sess, err = f.session(rc, s, sess); err != nil {
				return err
			}
			k, err = s.node(keys, w, w.Iter)
			return err
		},
		do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
			snap, err := sess.BeginReadCtx(ctx)
			if err != nil {
				return perf.Result{}, err
			}
			v, ok = s.g.GetNodePropertyAsOf(k, propV, snap)
			s.g.EndRead(snap)
			return perf.Result{Count: 1}, nil
		},
		verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
			x, isInt := v.Int64()
			if !ok || !isInt {
				return 0, fmt.Errorf("%w: %s has no integer %s", ErrVerify, k, propV)
			}
			return mix(strHash(k) ^ uint64(x)), nil //nolint:gosec // G115: bit pattern
		},
	}, nil
}

func scanParam(p perf.Params) (int, error) {
	n, err := p.Int("n")
	if err != nil {
		return 0, err
	}
	if n < 1 {
		return 0, fmt.Errorf("lpgmvcc: n must be >= 1, got %d", n)
	}
	return int(n), nil
}

func (s *state) checkN(n int) error {
	if n > len(s.keys) {
		return fmt.Errorf("lpgmvcc: n %d exceeds the %d base nodes", n, len(s.keys))
	}
	return nil
}

// newChurn is the background writer: each execution sets v of one of the first
// n base nodes to a fresh value, in its own committed transaction.
func (f *family) newChurn(p perf.Params) (perf.Task, error) {
	n, err := scanParam(p)
	if err != nil {
		return nil, err
	}
	// The write runs through writeTask, so its key, value and body are
	// planned before the clock starts; the churn counter, which
	// SnapshotCheck waits on, advances in Teardown after each commit.
	var k string
	var v int64
	body := func(wv lpg.WriteView[string, float64]) error {
		return wv.SetNodeProperty(k, propV, lpg.Int64Value(v))
	}
	w := &writeTask{f: f, keys: keysHot, after: func(s *state) { s.churn.Add(1) },
		plan: func(s *state, w perf.Worker, _ int, _ string) (func(lpg.WriteView[string, float64]) error, uint64, bool, error) {
			if err := s.checkN(n); err != nil {
				return nil, 0, false, err
			}
			k, v = s.keys[w.Iter%int64(n)], 1<<57|s.churn.Load()<<1|1
			return body, 0, false, nil
		}}
	return &task{setupWorker: w.setupWorker, do: w.do, teardown: w.teardown}, nil
}

// newPin opens the plain snapshot later SnapshotRead(pinned: true) and
// SnapshotCheck read through, and records its digest over n nodes.
func (f *family) newPin(p perf.Params) (perf.Task, error) {
	n, err := scanParam(p)
	if err != nil {
		return nil, err
	}
	return &task{do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
		s, err := f.get(rc)
		if err != nil {
			return perf.Result{}, err
		}
		if err := s.checkN(n); err != nil {
			return perf.Result{}, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.pin != nil {
			return perf.Result{}, errors.New("lpgmvcc: a snapshot is already pinned; SnapshotCheck releases it")
		}
		s.pin = s.g.BeginRead()
		s.pinN = n
		s.pinDigest = s.scan(n, s.pin)
		s.pinChurn = s.churn.Load()
		return perf.Result{Count: int64(n), Digest: s.pinDigest}, nil
	}}, nil
}

// newSnapshotRead scans n nodes: through the pinned snapshot, whose digest must
// never change, or through a fresh snapshot per execution.
func (f *family) newSnapshotRead(p perf.Params) (perf.Task, error) {
	n, err := scanParam(p)
	if err != nil {
		return nil, err
	}
	pinned, err := p.Bool("pinned")
	if err != nil {
		return nil, err
	}
	var s *state
	var snap *lpg.Snapshot // the pinned snapshot (pinned: true)
	var want uint64
	vals := make([]lpg.PropertyValue, n)
	oks := make([]bool, n)
	return &task{
		// SetupWorker fetches the pinned snapshot; Do reads the n values,
		// keeping them; Verify digests them and, pinned, checks the digest
		// against the pin's.
		setup: func(_ context.Context, rc *perf.RunContext) (err error) {
			if s, err = f.get(rc); err != nil {
				return err
			}
			if err := s.checkN(n); err != nil || !pinned {
				return err
			}
			s.mu.Lock()
			pn := s.pinN
			snap, want = s.pin, s.pinDigest
			s.mu.Unlock()
			if snap == nil || pn != n {
				return fmt.Errorf("lpgmvcc: SnapshotRead(pinned: true, n: %d) needs SnapshotPin(n: %d) first", n, n)
			}
			return nil
		},
		do: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
			if pinned {
				s.read(vals, oks, snap)
				return perf.Result{Count: int64(n)}, nil
			}
			fresh := s.g.BeginRead()
			s.read(vals, oks, fresh)
			s.g.EndRead(fresh)
			return perf.Result{Count: int64(n)}, nil
		},
		verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
			d := digestValues(vals, oks)
			if pinned && d != want {
				return 0, fmt.Errorf("%w: pinned snapshot read %016x, pinned at %016x", ErrVerify, d, want)
			}
			return d, nil
		},
	}, nil
}

// newSnapshotCheck runs while the background writer runs: it waits until the
// writer has committed since the pin, then requires the pinned read to be
// unchanged and a fresh read to differ.
func (f *family) newSnapshotCheck(p perf.Params) (perf.Task, error) {
	wait, err := p.Duration("wait")
	if err != nil {
		return nil, err
	}
	return &task{do: func(ctx context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
		s, err := f.get(rc)
		if err != nil {
			return perf.Result{}, err
		}
		s.mu.Lock()
		snap, want, n, churn0 := s.pin, s.pinDigest, s.pinN, s.pinChurn
		s.mu.Unlock()
		if snap == nil {
			return perf.Result{}, errors.New("lpgmvcc: SnapshotCheck needs SnapshotPin first")
		}
		if err := awaitChurn(ctx, s, churn0, wait); err != nil {
			return perf.Result{}, err
		}
		if d := s.scan(n, snap); d != want {
			return perf.Result{}, fmt.Errorf("%w: pinned snapshot read %016x after concurrent commits, pinned at %016x", ErrVerify, d, want)
		}
		if s.scan(n, nil) == want {
			return perf.Result{}, fmt.Errorf("%w: the background commits are not visible to a fresh read", ErrVerify)
		}
		return perf.Result{Count: 1, Digest: want}, nil
	}}, nil
}

// newSnapshotRelease runs after the background writer stopped: it restores the
// scanned nodes to their pinned values, so the data that follow do not depend
// on how far the writer got, and releases the pin.
func (f *family) newSnapshotRelease(perf.Params) (perf.Task, error) {
	return &task{do: func(ctx context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
		s, err := f.get(rc)
		if err != nil {
			return perf.Result{}, err
		}
		s.mu.Lock()
		snap, want, n := s.pin, s.pinDigest, s.pinN
		s.pin = nil
		s.mu.Unlock()
		if snap == nil {
			return perf.Result{}, errors.New("lpgmvcc: SnapshotRelease needs SnapshotPin first")
		}
		defer s.g.EndRead(snap)
		vals := make([]lpg.PropertyValue, n)
		for i, k := range s.keys[:n] {
			vals[i], _ = s.g.GetNodePropertyAsOf(k, propV, snap)
		}
		err = s.write(ctx, s.g.NewSession(), keysDisjoint, false, func(wv lpg.WriteView[string, float64]) error {
			for i, k := range s.keys[:n] {
				if err := wv.SetNodeProperty(k, propV, vals[i]); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return perf.Result{}, fmt.Errorf("lpgmvcc: restore pinned values: %w", err)
		}
		if d := s.scan(n, nil); d != want {
			return perf.Result{}, fmt.Errorf("%w: restored values read %016x, pinned %016x", ErrVerify, d, want)
		}
		return perf.Result{Count: int64(n), Digest: want}, nil
	}}, nil
}

// awaitChurn waits, up to wait, for the background writer to commit after the
// pin.
func awaitChurn(ctx context.Context, s *state, churn0 int64, wait time.Duration) error {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for s.churn.Load() <= churn0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("%w: no background commit within %s of the pin; run MVCCChurn in the background (&)", ErrVerify, wait)
		case <-tick.C:
		}
	}
	return nil
}

// newVerify checks that the engine committed and aborted exactly the
// transactions the tasks accounted for since MVCCOpen.
func (f *family) newVerify(perf.Params) (perf.Task, error) {
	return &task{do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
		s, err := f.get(rc)
		if err != nil {
			return perf.Result{}, err
		}
		wc := fixture.PagedOf(s.g).WriteCounts()
		commits, aborts := wc.Commits-s.base.Commits, wc.Aborts-s.base.Aborts
		wantC, wantA := uint64(s.commits.Load()), uint64(s.aborts.Load()) //nolint:gosec // G115: counters >= 0
		if commits != wantC || aborts != wantA {
			return perf.Result{}, fmt.Errorf("%w: engine committed %d and aborted %d transactions, tasks accounted %d and %d", ErrVerify, commits, aborts, wantC, wantA)
		}
		if wc.Writers != 0 {
			return perf.Result{}, fmt.Errorf("%w: %d write transactions still in flight", ErrVerify, wc.Writers)
		}
		if err := s.verifyNodes(); err != nil {
			return perf.Result{}, err
		}
		return perf.Result{Count: 1}, nil
	}}, nil
}
