// Package durability is the benchmark task family of the durable store: WAL
// appends, transaction commits (serial and group commit), checkpoint folds,
// snapshot writes and reads, recovery replay and store open. Every run that
// opens a store proves durability before it ends: StoreOpen closes the store,
// reopens it from disk, and fails the run unless every acknowledged commit is
// recovered, no unacknowledged one is, and the recovered graph's logical
// fingerprint equals the in-memory graph's before the close.
//
// Responsibility: task types over store, store/wal, store/txn,
// store/checkpoint, store/snapshot and store/recovery. It does not build
// fixtures (bench/perf/fixture), run tasks (bench/perf) or report
// (bench/perf/report). Crash injection (internal/crashinject) and real-disk
// fsync measurement are out of scope.
//
// Medium: graph data live under data.dir, the RAM drive (CLAUDE.md, Tests and
// validation). Every run annotates its header with that notice: the figures
// measure the code path, and no production durability or fsync conclusion may
// be drawn from them. Where the fsync window matters, scripts set
// fsync.latency = true with a non-zero fsync.seed (seeded latency of 1 ms to
// internal/synclatency.Max per fsync); CPU and allocation scripts leave it off.
//
// The design follows Lucene's CommitIndexTask (commit as a measured task) and
// PerfRunData.reinit (explicit reopen between phases): Lucene 10.6.0,
// lucene/benchmark/src/java/org/apache/lucene/benchmark/byTask/tasks/
// CommitIndexTask.java and PerfRunData.java; study
// /Volumes/DataAUX/refs/lucene-benchmark-study.md §11 #8, #19, #21.
//
// Concurrency: task instances are per worker (perf.Task). The StoreDB, WALOpen
// and RecoveryLog states are shared through the RunContext. Commit, WALAppend,
// StoreSnapshotRead and Recovery executions are safe from any number of
// workers; Checkpoint and StoreSnapshotWrite are serialised by the state;
// StoreOpen swaps the opened store and must not overlap any other task of its
// state (a script error, which fails loudly with wal.ErrWriterClosed).
//
// Task names are global to a registry: the snapshot tasks are StoreSnapshotWrite
// and StoreSnapshotRead because SnapshotRead belongs to the lpgmvcc family.
package durability

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/recovery"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Sentinel errors.
var (
	// ErrDurability is wrapped by every failed durability check: an
	// acknowledged commit missing after reopen, a phantom node, a logical
	// fingerprint mismatch, or an unclean recovery.
	ErrDurability = errors.New("durability: verification failed")
	// ErrNoState is returned by a task whose state task has not run.
	ErrNoState = errors.New("durability: state not opened")
)

// Property names registered by Register.
const (
	// PropFaultDrop is a fault hook for testing the verifier itself: the
	// commit with that 0-based sequence number is rolled back but counted as
	// acknowledged, so StoreOpen's check must fail the run. -1 (the default)
	// never drops.
	PropFaultDrop = "durability.fault.drop"
)

// Notice is the header annotation every store-opening run carries.
const Notice = "RAM-drive medium: figures measure the code path; no production durability or fsync conclusion may be drawn"

const (
	commitLabel = "Commit"
	keyPrefix   = "c/"
)

// task adapts closures to perf.Task and perf.Verifier; nil setup, verify or
// teardown does nothing (verify keeps Do's digest).
type task struct {
	setup    func(context.Context, *perf.RunContext) error
	do       func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error)
	verify   func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error)
	teardown func(context.Context, *perf.RunContext, perf.Result) error
}

var _ perf.Verifier = (*task)(nil)

// Verify implements perf.Verifier: verify, else Do's digest unchanged.
func (t *task) Verify(ctx context.Context, rc *perf.RunContext, w perf.Worker, res perf.Result) (uint64, error) {
	if t.verify == nil {
		return res.Digest, nil
	}
	return t.verify(ctx, rc, w, res)
}

func (t *task) Setup(ctx context.Context, rc *perf.RunContext) error {
	if t.setup == nil {
		return nil
	}
	return t.setup(ctx, rc)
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

// mix is the splitmix64 finaliser.
func mix(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	return x ^ x>>31
}

// workDigest identifies one execution by its position in the run, never by
// scheduling, so parallel blocks digest identically across runs.
func workDigest(rc *perf.RunContext, w perf.Worker) uint64 {
	return mix(uint64(rc.Round())<<48 ^ uint64(w.Index)<<32 ^ uint64(w.Iter)) //nolint:gosec // G115: bit patterns
}

// sizes per scale: fixture nodes, fixture degree, recovery transactions.
var scales = map[string][3]int{
	"tiny":  {200, 4, 200},
	"small": {10_000, 8, 10_000},
	"large": {200_000, 8, 200_000},
}

// scaled returns v when positive, otherwise the scale's value at index i.
func scaled(rc *perf.RunContext, v int64, i int) (int, error) {
	if v > 0 {
		return int(v), nil
	}
	name, err := rc.PropStr(perf.PropScale)
	if err != nil {
		return 0, err
	}
	s, ok := scales[name]
	if !ok {
		return 0, fmt.Errorf("durability: scale %q is not tiny, small or large", name)
	}
	return s[i], nil
}

// syncLatency returns the seeded fsync latency the run's properties ask for,
// or nil. A latency without a seed is refused: the seed is mandatory.
func syncLatency(rc *perf.RunContext) (*wal.SyncLatency, error) {
	on, err := rc.PropBool(fixture.PropFsyncLatency)
	if err != nil || !on {
		return nil, err
	}
	seed, err := rc.PropInt(fixture.PropFsyncSeed)
	if err != nil {
		return nil, err
	}
	if seed == 0 {
		return nil, fmt.Errorf("durability: %s = true needs a non-zero %s", fixture.PropFsyncLatency, fixture.PropFsyncSeed)
	}
	return wal.NewSyncLatency(uint64(seed), synclatency.Floor, synclatency.Max), nil //nolint:gosec // G115: a seed is a bit pattern
}

// privateDir creates a directory of this process under data.dir.
func privateDir(rc *perf.RunContext, pattern string) (string, error) {
	dataDir, err := rc.PropStr(fixture.PropDataDir)
	if err != nil {
		return "", err
	}
	if dataDir == "" {
		return "", fixture.ErrNoDataDir
	}
	proc := fixture.ProcDir(dataDir)
	if err := os.MkdirAll(proc, 0o750); err != nil {
		return "", err
	}
	return os.MkdirTemp(proc, pattern)
}

// dirBytes sums the sizes of the regular files under path; a missing path
// counts zero.
func dirBytes(path string) (int64, error) {
	var n int64
	err := filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.Type().IsRegular() {
			fi, err := d.Info()
			if err != nil {
				return err
			}
			n += fi.Size()
		}
		return nil
	})
	return n, err
}

// walBytes sums the WAL files at walPath: the seal stub, the control file and
// the segment directory.
func walBytes(walPath string) (int64, error) {
	var total int64
	for _, p := range []string{walPath, wal.ControlPath(walPath), wal.SegmentDir(walPath)} {
		n, err := dirBytes(p)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// openOptions are the store fixture's own options (fixture.StoreOptions):
// a reopen must decode the weighted edges the opened store wrote.
func openOptions(lat *wal.SyncLatency) store.Options[string, float64] {
	return fixture.StoreOptions(lat)
}

// generation is one opened instance of the store and the checkpointer bound
// to it. The checkpointer is built on first use and never started: Checkpoint
// drives it synchronously, so it owns no goroutine.
type generation struct {
	opened *store.Opened[string, float64]
	own    bool // opened by StoreOpen, not by the fixture
	cpMu   sync.Mutex
	cp     *checkpoint.Checkpointer[string, float64]
}

// External is a commit ledger kept by code outside this package that commits
// through the store returned by [StoreDB.Opened] (for example Cypher writes in
// the mixed load test). [StoreDB.Verify] adds Nodes and Edges to the node and
// edge counts it expects after a reopen, then calls Verify on the reopened
// graph.
//
// Implementations must be safe for concurrent use: Nodes may be read while
// the external writers still commit, although Verify only calls it once they
// have stopped.
type External interface {
	// Nodes returns the number of live nodes the acknowledged external
	// commits added to the graph.
	Nodes() uint64
	// Edges returns the number of edges (relationships) the acknowledged
	// external commits added to the graph.
	Edges() uint64
	// Verify checks that the reopened graph holds exactly the acknowledged
	// external commits. It must not close g.
	Verify(g *lpg.Graph[string, float64]) error
}

// StoreDB is the state of a durable store opened from a store fixture copy,
// with its commit ledger.
//
// Concurrency: Commit, PlanCommit, RunCommit, Ack and Abandon are safe from
// any number of goroutines (an atomic generation pointer and atomic counters;
// Abandon takes a mutex). Opened, Spec, Graph, Acknowledged and AddExternal
// are safe from any number of goroutines. Checkpoint serialises itself;
// WriteSnapshot and the snapshot steps write each snapshot to a directory of
// its own and publish it under a mutex. Reopen, Verify, Close
// and Erase must not run concurrently with any other method.
type StoreDB struct {
	fx       *fixture.Fixture
	lat      *wal.SyncLatency
	drop     int64
	base     uint64 // LiveOrder at open
	baseE    uint64 // edge count at open
	cur      atomic.Pointer[generation]
	next     atomic.Uint64 // sequence numbers allocated
	acked    atomic.Uint64 // commits acknowledged
	snapRoot string
	snapSeq  atomic.Uint64 // snapshot directories allocated
	snapMu   sync.Mutex
	snapCur  string        // directory of the last published snapshot ("": none); guarded by snapMu
	snapN    atomic.Uint64 // node count of the last written snapshot
	snapE    atomic.Uint64 // edge count of the last written snapshot
	abandMu  sync.Mutex
	aband    map[uint64]bool // sequence numbers allocated but never committed; guarded by abandMu
	preLog   uint64          // logical fingerprint before the last close
	extMu    sync.Mutex
	ext      []External // ledgers of commits made by other code
}

// StoreDBPlan is what opening a StoreDB needs from the run, read and
// prepared by PlanStoreDB in an unmeasured Setup: the fixture spec and opener,
// the fsync latency, the fault hook and the snapshot directory.
//
// A StoreDBPlan is a plain value; Open must be called once.
type StoreDBPlan struct {
	spec     fixture.Spec
	open     fixture.Opener
	lat      *wal.SyncLatency
	drop     int64
	snapRoot string
}

// PlanStoreDB reads the run's fixture, fsync and fault properties and creates
// the snapshot directory beside the fixture's private copy. Remove releases
// the directory of a plan that is never opened.
func PlanStoreDB(rc *perf.RunContext, spec fixture.Spec) (StoreDBPlan, error) {
	lat, err := syncLatency(rc)
	if err != nil {
		return StoreDBPlan{}, err
	}
	drop, err := rc.PropInt(PropFaultDrop)
	if err != nil {
		return StoreDBPlan{}, err
	}
	op, err := fixture.NewOpener(rc)
	if err != nil {
		return StoreDBPlan{}, err
	}
	if op.DataDir() == "" {
		return StoreDBPlan{}, fixture.ErrNoDataDir
	}
	proc := fixture.ProcDir(op.DataDir())
	if err := os.MkdirAll(proc, 0o750); err != nil {
		return StoreDBPlan{}, err
	}
	snapRoot, err := os.MkdirTemp(proc, "snapshot-")
	if err != nil {
		return StoreDBPlan{}, err
	}
	return StoreDBPlan{spec: spec, open: op, lat: lat, drop: drop, snapRoot: snapRoot}, nil
}

// Remove deletes the snapshot directory of a plan that was never opened.
func (p *StoreDBPlan) Remove() error { return os.RemoveAll(p.snapRoot) }

// Open opens the store fixture of the plan (fixture.Opener.Open): the measured
// body of StoreDB. The caller verifies the fixture with fixture.VerifyRun
// after the clock stops and records the Notice annotation. A failed Open
// removes the snapshot directory.
func (p *StoreDBPlan) Open(ctx context.Context) (*StoreDB, error) {
	fx, err := p.open.Open(ctx, p.spec)
	if err != nil {
		return nil, errors.Join(err, p.Remove())
	}
	s := &StoreDB{fx: fx, lat: p.lat, drop: p.drop, base: fx.Graph().LiveOrder(), baseE: fx.Graph().AdjList().Size(), snapRoot: p.snapRoot}
	s.cur.Store(&generation{opened: fx.Opened()})
	return s, nil
}

// OpenStoreDB is PlanStoreDB followed by StoreDBPlan.Open, for unmeasured
// callers.
func OpenStoreDB(ctx context.Context, rc *perf.RunContext, spec fixture.Spec) (*StoreDB, error) {
	p, err := PlanStoreDB(rc, spec)
	if err != nil {
		return nil, err
	}
	return p.Open(ctx)
}

func (s *StoreDB) gen() (*generation, error) {
	g := s.cur.Load()
	if g == nil {
		return nil, fmt.Errorf("%w: the store is closed", ErrNoState)
	}
	return g, nil
}

// Graph returns the graph of the currently opened store, or nil.
func (s *StoreDB) Graph() *lpg.Graph[string, float64] {
	if g := s.cur.Load(); g != nil {
		return g.opened.Graph()
	}
	return nil
}

// Opened returns the currently opened store, or nil while the store is
// closed. StoreOpen replaces it with a new generation: a caller that keeps the
// returned value must not use it after StoreOpen has run.
func (s *StoreDB) Opened() *store.Opened[string, float64] {
	if g := s.cur.Load(); g != nil {
		return g.opened
	}
	return nil
}

// Spec returns the fixture specification the store was opened from; its Key
// identifies the fixture content.
func (s *StoreDB) Spec() fixture.Spec { return s.fx.Spec() }

// AddExternal registers the ledger of commits that other code makes through
// Opened, so that Verify accounts for them.
func (s *StoreDB) AddExternal(e External) {
	s.extMu.Lock()
	s.ext = append(s.ext, e)
	s.extMu.Unlock()
}

func (s *StoreDB) externals() []External {
	s.extMu.Lock()
	defer s.extMu.Unlock()
	return append([]External(nil), s.ext...)
}

// Dir returns the store directory.
func (s *StoreDB) Dir() string { return s.fx.Dir() }

// Acknowledged returns the number of acknowledged commits.
func (s *StoreDB) Acknowledged() uint64 { return s.acked.Load() }

// Commit runs one transaction creating node c/<seq> labelled Commit with
// ops-2 property writes (ops >= 2), and counts it acknowledged once
// CommitCtx returns nil: PlanCommit, RunCommit and Ack in one call.
func (s *StoreDB) Commit(ctx context.Context, ops int, props []string) error {
	p, err := s.PlanCommit()
	if err != nil {
		return err
	}
	if err := s.RunCommit(ctx, &p, ops, props); err != nil {
		return err
	}
	s.Ack()
	return nil
}

// CommitPlan is one commit's input: the generation it writes to, its
// sequence number and its node key and property value. A plan is prepared
// before the clock starts (PlanCommit) and consumed once by RunCommit.
//
// A CommitPlan is a plain value, owned by one goroutine.
type CommitPlan struct {
	g    *generation
	seq  uint64
	key  string
	val  lpg.PropertyValue
	drop bool
}

// PlanCommit allocates the next sequence number and prepares its commit. A
// plan that is not committed must be released with Abandon, or Verify reports
// the allocated sequence number as unacknowledged.
func (s *StoreDB) PlanCommit() (CommitPlan, error) {
	g, err := s.gen()
	if err != nil {
		return CommitPlan{}, err
	}
	seq := s.next.Add(1) - 1
	return CommitPlan{
		g: g, seq: seq, key: keyPrefix + strconv.FormatUint(seq, 10),
		val:  lpg.Int64Value(int64(seq)), //nolint:gosec // G115: a sequence number
		drop: int64(seq) == s.drop,       //nolint:gosec // G115: a sequence number
	}, nil
}

// RunCommit runs p's transaction: node p.key labelled Commit with ops-2
// property writes (ops >= 2). Under the fault hook it rolls the transaction
// back instead and returns nil, so the caller acknowledges a commit the store
// never received.
func (s *StoreDB) RunCommit(ctx context.Context, p *CommitPlan, ops int, props []string) error {
	tx, err := p.g.opened.Store().BeginCtx(ctx)
	if err != nil {
		return err
	}
	err = tx.AddNode(p.key)
	if err == nil {
		err = tx.SetNodeLabel(p.key, commitLabel)
	}
	for i := 0; err == nil && i < ops-2; i++ {
		err = tx.SetNodeProperty(p.key, props[i], p.val)
	}
	if err != nil {
		return errors.Join(err, tx.Rollback())
	}
	if p.drop {
		// Fault hook: an acknowledged commit the store never received.
		return tx.Rollback()
	}
	return tx.CommitCtx(ctx)
}

// Ack counts one commit acknowledged.
func (s *StoreDB) Ack() { s.acked.Add(1) }

// Abandon releases the sequence number of a plan that was never committed:
// Verify neither expects its node nor counts it unacknowledged.
func (s *StoreDB) Abandon(p *CommitPlan) {
	s.abandMu.Lock()
	if s.aband == nil {
		s.aband = make(map[uint64]bool)
	}
	s.aband[p.seq] = true
	s.abandMu.Unlock()
}

// Checkpoint runs one synchronous checkpoint fold of the opened store.
func (s *StoreDB) Checkpoint() error {
	g, err := s.gen()
	if err != nil {
		return err
	}
	g.cpMu.Lock()
	defer g.cpMu.Unlock()
	if g.cp == nil {
		var unused sync.Mutex // superseded by the commit serialiser
		g.cp = checkpoint.New(checkpoint.Config{Dir: s.fx.Dir()}, g.opened.Graph(), g.opened.WAL(), &unused,
			checkpoint.WithCommitSerialiser[string, float64](g.opened.Store().RunUnderCommitLock),
			checkpoint.WithMapperCodec[string, float64](txn.NewStringCodec()),
			checkpoint.WithWeightCodec[string, float64](g.opened.Store().WeightCodec()))
	}
	return g.cp.RunCheckpoint()
}

// newSnapDir returns a fresh snapshot directory path under the state's
// snapshot root; nothing is created.
func (s *StoreDB) newSnapDir() string {
	return filepath.Join(s.snapRoot, "snap-"+strconv.FormatUint(s.snapSeq.Add(1), 10))
}

// curSnapDir returns the directory of the last published snapshot ("":
// none).
func (s *StoreDB) curSnapDir() string {
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	return s.snapCur
}

// WriteSnapshot captures the graph at one MVCC instant and publishes it,
// replacing the previous snapshot. It returns the node and edge counts of the
// image.
func (s *StoreDB) WriteSnapshot() (nodes, edges uint64, err error) {
	dir := s.newSnapDir()
	if nodes, edges, err = s.captureTo(dir); err != nil {
		return 0, 0, errors.Join(err, os.RemoveAll(dir))
	}
	return nodes, edges, s.publishSnap(dir, nodes, edges)
}

// captureTo captures the graph at one MVCC instant and writes the image to
// dir, which must not exist: the measured snapshot write. It returns the node
// and edge counts of the image.
func (s *StoreDB) captureTo(dir string) (nodes, edges uint64, err error) {
	g, err := s.gen()
	if err != nil {
		return 0, 0, err
	}
	lg := g.opened.Graph()
	var cs *csr.CSR[float64]
	at := lg.BeginCaptureRead()
	if at != nil {
		cs = csr.BuildFromAdjListAsOf(lg.AdjList(), func(id graph.NodeID) bool { return lg.NodeExistsAsOf(id, at) }, at.StartTS(), at.TxID())
	} else {
		cs = csr.BuildFromAdjList(lg.AdjList())
	}
	capt, err := snapshot.CaptureGraph(lg, cs, txn.NewStringCodec(), at)
	if at != nil {
		lg.EndRead(at)
	}
	if err != nil {
		return 0, 0, err
	}
	if err := snapshot.WriteCapture(dir, capt, nil, nil); err != nil {
		return 0, 0, err
	}
	return cs.Order(), cs.Size(), nil
}

// publishSnap makes dir the current snapshot, records its counts and removes
// the previous one.
func (s *StoreDB) publishSnap(dir string, nodes, edges uint64) error {
	s.snapMu.Lock()
	old := s.snapCur
	s.snapCur = dir
	s.snapN.Store(nodes)
	s.snapE.Store(edges)
	s.snapMu.Unlock()
	if old == "" {
		return nil
	}
	return os.RemoveAll(old)
}

// ReadSnapshot loads the last written snapshot and returns its node count
// (the mapper's entries) and edge count.
func (s *StoreDB) ReadSnapshot() (nodes, edges uint64, err error) {
	return readSnap(s.curSnapDir())
}

// readSnap loads the snapshot in dir and returns its node count (the mapper's
// entries) and edge count: the measured snapshot read.
func readSnap(dir string) (nodes, edges uint64, err error) {
	ls, err := snapshot.LoadSnapshotFull(dir)
	if err != nil {
		return 0, 0, err
	}
	return uint64(len(ls.Mapper.Pairs) + len(ls.Mapper.RawPairs)), uint64(len(ls.CSR.Edges)), nil
}

// closeGen closes the opened store, if any.
func (s *StoreDB) closeGen() error {
	g := s.cur.Swap(nil)
	if g == nil {
		return nil
	}
	if g.own {
		return g.opened.Close()
	}
	return s.fx.Close()
}

// prepareReopen records the in-memory logical fingerprint and closes the
// store.
func (s *StoreDB) prepareReopen() error {
	g, err := s.gen()
	if err != nil {
		return err
	}
	if s.preLog, err = fixture.Logical(g.opened.Graph()); err != nil {
		return err
	}
	return s.closeGen()
}

// reopen opens the store directory again with the same options.
func (s *StoreDB) reopen(ctx context.Context) error {
	o, err := store.OpenCtx(ctx, s.fx.Dir(), openOptions(s.lat))
	if err != nil {
		return err
	}
	s.cur.Store(&generation{opened: o, own: true})
	return nil
}

// Verify checks the reopened store against the ledger: every allocated
// sequence number is acknowledged or abandoned, every acknowledged commit is
// present, the node count is the fixture's plus the acknowledged
// commits plus the nodes of every registered External ledger, the edge count
// is the fixture's plus the edges of every External ledger, the logical
// fingerprint equals the one taken before the close, and every External
// ledger verifies the reopened graph.
func (s *StoreDB) Verify() error {
	g, err := s.gen()
	if err != nil {
		return err
	}
	lg := g.opened.Graph()
	next, acked := s.next.Load(), s.acked.Load()
	s.abandMu.Lock()
	aband := maps.Clone(s.aband)
	s.abandMu.Unlock()
	if acked+uint64(len(aband)) != next {
		return fmt.Errorf("%w: %d commits allocated, %d acknowledged, %d abandoned before they ran", ErrDurability, next, acked, len(aband))
	}
	for seq := range next {
		if aband[seq] {
			continue
		}
		if key := keyPrefix + strconv.FormatUint(seq, 10); !lg.HasNodeLabel(key, commitLabel) {
			return fmt.Errorf("%w: acknowledged commit %s not recovered", ErrDurability, key)
		}
	}
	ext := s.externals()
	var extNodes, extEdges uint64
	for _, e := range ext {
		extNodes += e.Nodes()
		extEdges += e.Edges()
	}
	if got, want := lg.LiveOrder(), s.base+acked+extNodes; got != want {
		return fmt.Errorf("%w: recovered %d nodes, want %d (fixture %d + %d commits + %d external nodes)", ErrDurability, got, want, s.base, acked, extNodes)
	}
	// AdjList.Size reads the stored state, which is the committed state of a
	// freshly recovered store with no writer.
	if got, want := lg.AdjList().Size(), s.baseE+extEdges; got != want {
		return fmt.Errorf("%w: recovered %d edges, want %d (fixture %d + %d external edges)", ErrDurability, got, want, s.baseE, extEdges)
	}
	logical, err := fixture.Logical(lg)
	if err != nil {
		return err
	}
	if logical != s.preLog {
		return fmt.Errorf("%w: recovered logical %016x, in-memory %016x", ErrDurability, logical, s.preLog)
	}
	for _, e := range ext {
		if err := e.Verify(lg); err != nil {
			return fmt.Errorf("%w: external ledger: %w", ErrDurability, err)
		}
	}
	return nil
}

// Usage returns the store directory's disk bytes and its WAL bytes.
func (s *StoreDB) Usage() (disk, walN int64, err error) {
	if disk, err = dirBytes(s.fx.Dir()); err != nil {
		return 0, 0, err
	}
	walN, err = walBytes(filepath.Join(s.fx.Dir(), "wal"))
	return disk, walN, err
}

// Close closes the opened store.
func (s *StoreDB) Close() error { return errors.Join(s.closeGen(), s.fx.Close()) }

// Erase deletes the private copy and the snapshot directory; call it after
// Close.
func (s *StoreDB) Erase() error { return errors.Join(s.fx.Erase(), os.RemoveAll(s.snapRoot)) }

// WALLog is the state of a raw write-ahead log opened under data.dir.
//
// Concurrency: Append and Sync are safe from any number of goroutines
// (wal.Writer's contract); Close and Erase must run alone.
type WALLog struct {
	dir string
	w   *wal.Writer
}

func (l *WALLog) path() string { return filepath.Join(l.dir, "wal") }

// Close closes the writer.
func (l *WALLog) Close() error { return l.w.Close() }

// Erase deletes the log directory; call it after Close.
func (l *WALLog) Erase() error { return os.RemoveAll(l.dir) }

// RecoveryLog is the state of a closed store directory holding Txs committed
// transactions, which Recovery replays.
//
// Concurrency: read-only after creation; Recovery may run from any number of
// goroutines. Erase must run alone.
type RecoveryLog struct {
	dir     string
	txs     uint64
	ops     int
	logical uint64 // set by reference, in RecoveryLog's Verify
}

// Close does nothing: the store is already closed.
func (r *RecoveryLog) Close() error { return nil }

// Erase deletes the store directory.
func (r *RecoveryLog) Erase() error { return os.RemoveAll(r.dir) }

func buildRecoveryLog(ctx context.Context, dir string, txs, ops int) (*RecoveryLog, error) {
	o, err := store.OpenCtx(ctx, dir, openOptions(nil))
	if err != nil {
		return nil, err
	}
	props := propNames(ops)
	for i := range txs {
		key := keyPrefix + strconv.Itoa(i)
		tx, err := o.Store().BeginCtx(ctx)
		if err == nil {
			err = tx.AddNode(key)
			if err == nil {
				err = tx.SetNodeLabel(key, commitLabel)
			}
			for j := 0; err == nil && j < ops-2; j++ {
				err = tx.SetNodeProperty(key, props[j], lpg.Int64Value(int64(i)))
			}
			if err == nil {
				err = tx.CommitCtx(ctx)
			} else {
				err = errors.Join(err, tx.Rollback())
			}
		}
		if err != nil {
			return nil, errors.Join(err, o.Close())
		}
	}
	if err := o.Close(); err != nil {
		return nil, err
	}
	return &RecoveryLog{dir: dir, txs: uint64(txs), ops: ops}, nil //nolint:gosec // G115: txs > 0
}

// reference computes r.logical outside the timed region: the logical
// fingerprint of the content buildRecoveryLog committed, built independently
// of the store through the lpg write API: Txs nodes keyPrefix+i, each labelled
// commitLabel and carrying ops-2 properties p<j> = i.
func (r *RecoveryLog) reference(ctx context.Context) error {
	g := lpg.New[string, float64](adjlist.Config{})
	props := propNames(r.ops)
	err := g.ApplyVersionedCtx(ctx, func(tx lpg.WriteTx) error {
		wv := g.Writer(tx)
		for i := range r.txs {
			key := keyPrefix + strconv.FormatUint(i, 10)
			err := errors.Join(wv.AddNode(key), wv.SetNodeLabel(key, commitLabel))
			for j := 0; err == nil && j < len(props); j++ {
				err = wv.SetNodeProperty(key, props[j], lpg.Int64Value(int64(i)))
			}
			if err != nil {
				tx.Abandon()
				return err
			}
		}
		return tx.Err()
	})
	if err != nil {
		return errors.Join(err, g.Close())
	}
	r.logical, err = fixture.Logical(g)
	return errors.Join(err, g.Close())
}

func propNames(ops int) []string {
	out := make([]string, max(ops-2, 0))
	for i := range out {
		out[i] = "p" + strconv.Itoa(i)
	}
	return out
}

// Keys are the run-state keys of one registry, created by Register so that
// other families (the mixed load test) can share the states.
//
// Keys is immutable and safe for concurrent use.
type Keys struct {
	Store    perf.StateKey[*StoreDB]
	WAL      perf.StateKey[*WALLog]
	Recovery perf.StateKey[*RecoveryLog]
}

// NewKeys returns fresh state keys.
func NewKeys() Keys {
	return Keys{
		Store:    perf.NewStateKey[*StoreDB]("durability.store"),
		WAL:      perf.NewStateKey[*WALLog]("durability.wal"),
		Recovery: perf.NewStateKey[*RecoveryLog]("durability.recovery"),
	}
}

// Register declares the durability properties and task types with fresh
// state keys.
func Register(reg *perf.Registry) error { return RegisterWith(reg, NewKeys()) }

// RegisterWith declares the durability properties and task types over keys,
// so that a family registered in the same registry with the same keys can
// reuse the store state (for example a background Checkpoint in a mixed load
// test).
func RegisterWith(reg *perf.Registry, k Keys) error {
	tts := taskTypes(k)
	errs := make([]error, 0, 1+len(tts))
	errs = append(errs,
		reg.RegisterProperty(perf.ParamSpec{Name: PropFaultDrop, Kind: perf.KindInt, Default: "-1", Doc: "TEST ONLY: roll back the commit with this sequence number but count it acknowledged (-1: never)"}),
	)
	for _, tt := range tts {
		errs = append(errs, reg.Register(tt))
	}
	return errors.Join(errs...)
}

func storeOf(rc *perf.RunContext, k perf.StateKey[*StoreDB]) (*StoreDB, error) {
	s, ok := k.Get(rc)
	if !ok {
		return nil, fmt.Errorf("%w: run StoreDB first", ErrNoState)
	}
	return s, nil
}

func usageAnnotate(rc *perf.RunContext, s *StoreDB) error {
	disk, walN, err := s.Usage()
	if err != nil {
		return err
	}
	r := strconv.Itoa(rc.Round())
	return errors.Join(rc.Annotate("durability.r"+r+".disk-bytes", disk), rc.Annotate("durability.r"+r+".wal-bytes", walN))
}

func commitType(name, doc string, k perf.StateKey[*StoreDB], defOps string) *perf.TaskType {
	return &perf.TaskType{
		Name: name, Unit: "tx", Packages: []string{"store/txn", "store/wal"},
		Params: []perf.ParamSpec{{Name: "ops", Kind: perf.KindInt, Default: defOps, Doc: doc}},
		New: func(p perf.Params) (perf.Task, error) {
			ops, err := p.Int("ops")
			if err != nil {
				return nil, err
			}
			if ops < 2 || ops > 1<<20 {
				return nil, fmt.Errorf("durability: ops must be in [2, 2^20], got %d", ops)
			}
			props := propNames(int(ops))
			var s *StoreDB
			var plan CommitPlan
			// Setup allocates the commit's sequence number and builds its key
			// and value; Do is the transaction alone; Verify digests the
			// execution and Teardown acknowledges a commit that returned, or
			// abandons a plan that never ran, after the clock stops.
			return &task{
				setup: func(_ context.Context, rc *perf.RunContext) (err error) {
					if s, err = storeOf(rc, k); err != nil {
						return err
					}
					plan, err = s.PlanCommit()
					return err
				},
				do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
					if err := s.RunCommit(ctx, &plan, int(ops), props); err != nil {
						return perf.Result{}, err
					}
					return perf.Result{Count: 1}, nil
				},
				verify: func(_ context.Context, rc *perf.RunContext, w perf.Worker, _ perf.Result) (uint64, error) {
					return workDigest(rc, w), nil
				},
				teardown: func(_ context.Context, _ *perf.RunContext, res perf.Result) error {
					if res.Count == 1 {
						s.Ack()
					} else {
						s.Abandon(&plan)
					}
					return nil
				},
			}, nil
		},
	}
}

//nolint:funlen // one declaration per task type
func taskTypes(k Keys) []*perf.TaskType {
	return []*perf.TaskType{
		{
			Name: "StoreDB", Unit: "node", Fixture: true, Packages: []string{"store", "bench/perf/fixture"},
			Params: []perf.ParamSpec{
				{Name: "nodes", Kind: perf.KindInt, Default: "0", Doc: "fixture Person count (0: by scale)"},
				{Name: "degree", Kind: perf.KindInt, Default: "0", Doc: "KNOWS per Person (0: by scale)"},
			},
			New: func(p perf.Params) (perf.Task, error) {
				nodes, err1 := p.Int("nodes")
				degree, err2 := p.Int("degree")
				if err := errors.Join(err1, err2); err != nil {
					return nil, err
				}
				// Setup reads the properties and creates the snapshot
				// directory (PlanStoreDB); Do opens the store fixture and
				// registers it.
				var (
					db   *StoreDB
					plan StoreDBPlan
				)
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) error {
						n, err1 := scaled(rc, nodes, 0)
						d, err2 := scaled(rc, degree, 1)
						seed, err3 := rc.Seed()
						if err := errors.Join(err1, err2, err3); err != nil {
							return err
						}
						var err error
						plan, err = PlanStoreDB(rc, fixture.Spec{Generator: fixture.GenLDBC, Nodes: n, Degree: d, Seed: seed, Target: fixture.Store})
						return err
					},
					do: func(ctx context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
						s, err := plan.Open(ctx)
						if err != nil {
							return perf.Result{}, err
						}
						if err := k.Store.Put(rc, s); err != nil {
							return perf.Result{}, errors.Join(err, s.Close(), s.Erase())
						}
						db = s
						return perf.Result{Count: int64(s.base)}, nil //nolint:gosec // G115: node count
					},
					// After the clock stops: the fixture's logical content is
					// verified and its fingerprint (the digest) annotated, with
					// the notice.
					verify: func(_ context.Context, rc *perf.RunContext, _ perf.Worker, _ perf.Result) (uint64, error) {
						if err := fixture.VerifyRun(rc, db.fx); err != nil {
							return 0, err
						}
						return db.fx.Fingerprint().Logical, rc.Annotate("durability.notice", Notice)
					},
				}, nil
			},
		},
		commitType("TxCommit", "operations per transaction (node, label, ops-2 properties)", k.Store, "8"),
		commitType("GroupCommit", "operations per transaction; run under '[ … ] : ${workers}' to measure group commit", k.Store, "2"),
		{
			Name: "Checkpoint", Unit: "fold", Packages: []string{"store/checkpoint", "store/snapshot", "store/wal"},
			New: func(perf.Params) (perf.Task, error) {
				var s *StoreDB
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) (err error) {
						s, err = storeOf(rc, k.Store)
						return err
					},
					do: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
						if err := s.Checkpoint(); err != nil {
							return perf.Result{}, err
						}
						return perf.Result{Count: 1}, nil
					},
				}, nil
			},
		},
		{
			Name: "StoreSnapshotWrite", Unit: "node", Packages: []string{"store/snapshot", "graph/csr"},
			New: func(perf.Params) (perf.Task, error) {
				var s *StoreDB
				var dir string
				var n, e uint64
				written := false
				// Setup picks a fresh directory; Do captures and writes the
				// snapshot there; Verify digests it and Teardown publishes it
				// (removing the previous one), after the clock stops.
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) (err error) {
						if s, err = storeOf(rc, k.Store); err != nil {
							return err
						}
						dir = s.newSnapDir()
						return nil
					},
					do: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
						var err error
						if n, e, err = s.captureTo(dir); err != nil {
							return perf.Result{}, err
						}
						return perf.Result{Count: int64(n)}, nil //nolint:gosec // G115: node count
					},
					// The engine calls verify only after Do succeeded (no
					// expected error): it marks the snapshot written.
					verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
						written = true
						return mix(n<<32 ^ e), nil
					},
					teardown: func(context.Context, *perf.RunContext, perf.Result) error {
						if !written {
							return os.RemoveAll(dir) // not written, or written in part
						}
						written = false
						return s.publishSnap(dir, n, e)
					},
				}, nil
			},
		},
		{
			Name: "StoreSnapshotRead", Unit: "node", Packages: []string{"store/snapshot"},
			New: func(perf.Params) (perf.Task, error) {
				var s *StoreDB
				var dir string
				var n, e, wantN, wantE uint64
				// Setup resolves the published snapshot; Do loads it; Verify
				// checks its counts against the write's and digests them.
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) (err error) {
						if s, err = storeOf(rc, k.Store); err != nil {
							return err
						}
						s.snapMu.Lock()
						dir, wantN, wantE = s.snapCur, s.snapN.Load(), s.snapE.Load()
						s.snapMu.Unlock()
						if dir == "" {
							return fmt.Errorf("%w: run StoreSnapshotWrite before StoreSnapshotRead", ErrNoState)
						}
						return nil
					},
					do: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
						var err error
						if n, e, err = readSnap(dir); err != nil {
							return perf.Result{}, err
						}
						return perf.Result{Count: int64(n)}, nil //nolint:gosec // G115: node count
					},
					verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
						if n != wantN || e != wantE {
							return 0, fmt.Errorf("%w: snapshot read %d nodes %d edges, written %d and %d", ErrDurability, n, e, wantN, wantE)
						}
						return mix(n<<32 ^ e), nil
					},
				}, nil
			},
		},
		{
			Name: "StoreOpen", Unit: "open", Packages: []string{"store", "store/recovery", "store/snapshot", "store/wal"},
			New: func(perf.Params) (perf.Task, error) {
				var s *StoreDB
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) (err error) {
						if s, err = storeOf(rc, k.Store); err != nil {
							return err
						}
						return s.prepareReopen()
					},
					do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
						if err := s.reopen(ctx); err != nil {
							return perf.Result{}, err
						}
						return perf.Result{Count: 1}, nil
					},
					verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
						return mix(s.Graph().LiveOrder()), nil
					},
					teardown: func(_ context.Context, rc *perf.RunContext, _ perf.Result) error {
						if err := s.Verify(); err != nil {
							return err
						}
						return usageAnnotate(rc, s)
					},
				}, nil
			},
		},
		{
			Name: "DiskUsage", Unit: "probe",
			New: func(perf.Params) (perf.Task, error) {
				// Do measures the footprint; verify annotates it after the
				// clock stops.
				var (
					storeOK, walOK bool
					disk, walN, lg int64
				)
				return &task{
					do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
						var errs []error
						s, sOK := k.Store.Get(rc)
						storeOK = sOK
						if sOK {
							var err error
							disk, walN, err = s.Usage()
							errs = append(errs, err)
						}
						l, lOK := k.WAL.Get(rc)
						walOK = lOK
						if lOK {
							var err error
							lg, err = walBytes(l.path())
							errs = append(errs, err)
						}
						return perf.Result{Count: 1}, errors.Join(errs...)
					},
					verify: func(_ context.Context, rc *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
						r := "durability.r" + strconv.Itoa(rc.Round())
						var errs []error
						if storeOK {
							errs = append(errs, rc.Annotate(r+".disk-bytes", disk), rc.Annotate(r+".wal-bytes", walN))
						}
						if walOK {
							errs = append(errs, rc.Annotate(r+".wal-log-bytes", lg))
						}
						return res.Digest, errors.Join(errs...)
					},
				}, nil
			},
		},
		{
			Name: "WALOpen", Unit: "log", Fixture: true, Packages: []string{"store/wal"},
			New: func(perf.Params) (perf.Task, error) {
				// Setup reads the fsync latency and creates the private
				// directory; Do opens the log and registers it; verify
				// annotates the notice after the clock stops.
				var (
					lat *wal.SyncLatency
					dir string
				)
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) (err error) {
						if lat, err = syncLatency(rc); err != nil {
							return err
						}
						dir, err = privateDir(rc, "wal-")
						return err
					},
					do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
						w, err := wal.OpenWithOptions(filepath.Join(dir, "wal"), wal.Options{SyncLatency: lat})
						if err != nil {
							return perf.Result{}, errors.Join(err, os.RemoveAll(dir))
						}
						l := &WALLog{dir: dir, w: w}
						if err := k.WAL.Put(rc, l); err != nil {
							return perf.Result{}, errors.Join(err, l.Close(), l.Erase())
						}
						return perf.Result{Count: 1}, nil
					},
					verify: func(_ context.Context, rc *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
						return res.Digest, rc.Annotate("durability.notice", Notice)
					},
				}, nil
			},
		},
		{
			Name: "WALAppend", Unit: "frame", Packages: []string{"store/wal"},
			Params: []perf.ParamSpec{
				{Name: "bytes", Kind: perf.KindInt, Default: "256", Doc: "payload bytes per frame"},
				{Name: "sync", Kind: perf.KindBool, Default: "true", Doc: "fsync after the append"},
			},
			New: func(p perf.Params) (perf.Task, error) {
				size, err1 := p.Int("bytes")
				doSync, err2 := p.Bool("sync")
				if err := errors.Join(err1, err2); err != nil {
					return nil, err
				}
				if size < 1 || size > 1<<24 {
					return nil, fmt.Errorf("durability: bytes must be in [1, 2^24], got %d", size)
				}
				var (
					l       *WALLog
					payload []byte
				)
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) error {
						var ok bool
						if l, ok = k.WAL.Get(rc); !ok {
							return fmt.Errorf("%w: run WALOpen first", ErrNoState)
						}
						if payload == nil {
							seed, err := rc.Seed()
							if err != nil {
								return err
							}
							payload = make([]byte, size)
							x := seed
							for i := range payload {
								x = mix(x + uint64(i))
								payload[i] = byte(x) //nolint:gosec // G115: truncation is the intent
							}
						}
						return nil
					},
					do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
						if err := l.w.AppendCtx(ctx, payload); err != nil {
							return perf.Result{}, err
						}
						if doSync {
							if err := l.w.SyncCtx(ctx); err != nil {
								return perf.Result{}, err
							}
						}
						return perf.Result{Count: 1}, nil
					},
					verify: func(_ context.Context, rc *perf.RunContext, w perf.Worker, _ perf.Result) (uint64, error) {
						return workDigest(rc, w), nil
					},
				}, nil
			},
		},
		{
			Name: "RecoveryLog", Unit: "tx", Fixture: true, Packages: []string{"store", "store/txn", "store/wal"},
			Params: []perf.ParamSpec{
				{Name: "txs", Kind: perf.KindInt, Default: "0", Doc: "committed transactions in the log (0: by scale)"},
				{Name: "ops", Kind: perf.KindInt, Default: "4", Doc: "operations per transaction"},
			},
			New: func(p perf.Params) (perf.Task, error) {
				txs, err1 := p.Int("txs")
				ops, err2 := p.Int("ops")
				if err := errors.Join(err1, err2); err != nil {
					return nil, err
				}
				if ops < 2 || ops > 1<<20 {
					return nil, fmt.Errorf("durability: ops must be in [2, 2^20], got %d", ops)
				}
				// Setup reads the size and creates the private directory; Do
				// commits the log and registers it; verify computes the
				// reference fingerprint Recovery checks against, the digest,
				// after the clock stops.
				var (
					r   *RecoveryLog
					m   int
					dir string
				)
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) error {
						var err error
						if m, err = scaled(rc, txs, 2); err != nil {
							return err
						}
						dir, err = privateDir(rc, "recovery-")
						return err
					},
					do: func(ctx context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
						var err error
						if r, err = buildRecoveryLog(ctx, dir, m, int(ops)); err != nil {
							return perf.Result{}, errors.Join(err, os.RemoveAll(dir))
						}
						if err := k.Recovery.Put(rc, r); err != nil {
							return perf.Result{}, errors.Join(err, r.Erase())
						}
						return perf.Result{Count: int64(m)}, nil
					},
					verify: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker, _ perf.Result) (uint64, error) {
						if err := r.reference(ctx); err != nil {
							return 0, err
						}
						return r.logical, nil
					},
				}, nil
			},
		},
		{
			Name: "Recovery", Unit: "op", Packages: []string{"store/recovery", "store/wal"},
			New: func(perf.Params) (perf.Task, error) {
				var (
					r   *RecoveryLog
					res recovery.Result[string, float64]
				)
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) error {
						var ok bool
						if r, ok = k.Recovery.Get(rc); !ok {
							return fmt.Errorf("%w: run RecoveryLog first", ErrNoState)
						}
						return nil
					},
					do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
						var err error
						res, err = recovery.OpenCtx(ctx, r.dir, recovery.Options[string, float64]{Codec: txn.NewStringCodec()})
						if err != nil {
							return perf.Result{}, err
						}
						return perf.Result{Count: int64(res.WALOps)}, nil
					},
					verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
						return mix(res.Graph.LiveOrder()<<32 ^ uint64(res.WALOps)), nil //nolint:gosec // G115: op count
					},
					teardown: func(context.Context, *perf.RunContext, perf.Result) error {
						defer func() { res = recovery.Result[string, float64]{} }()
						if !res.IsClean() {
							return fmt.Errorf("%w: recovery not clean: %w", ErrDurability, res.TailErr)
						}
						if got := res.Graph.LiveOrder(); got != r.txs {
							return fmt.Errorf("%w: recovered %d nodes, want %d", ErrDurability, got, r.txs)
						}
						logical, err := fixture.Logical(res.Graph)
						if err != nil {
							return err
						}
						if logical != r.logical {
							return fmt.Errorf("%w: recovered logical %016x, committed %016x", ErrDurability, logical, r.logical)
						}
						return nil
					},
				}, nil
			},
		},
	}
}
