// Package durability is the benchmark task family of the durable paged store
// (sprint 382, D16a): WAL appends, transaction commits (serial and group
// commit), fuzzy checkpoints, recovery replay of a crash image and store
// open. Every run that opens a store proves durability before it ends:
// StoreOpen closes the store, reopens it from disk, and fails the run unless
// every acknowledged commit is recovered, no unacknowledged one is, and the
// recovered graph's logical fingerprint equals the one read before the close.
//
// Responsibility: task types over store (store.OpenPagedCtx), store/wal,
// store/txn, store/checkpoint (the paged checkpointer) and store/recovery
// (the paged recovery the open runs). It does not build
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
// and RecoveryLog states are shared through the RunContext. Commit and
// WALAppend executions are safe from any number of workers; Checkpoint runs
// the paged checkpointer, which serialises itself; each Recovery execution
// opens its own copy of the crash image; StoreOpen swaps the opened store and
// must not overlap any other task of its state (a script error, which fails
// loudly with a closed-store error).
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
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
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

// generation is one opened instance of the store.
type generation struct {
	opened *store.Opened[string, float64]
	own    bool // opened by StoreOpen, not by the fixture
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
// are safe from any number of goroutines. Checkpoint runs the paged
// checkpointer, which serialises itself. Reopen, Verify, Close and Erase must
// not run concurrently with any other method.
type StoreDB struct {
	fx      *fixture.Fixture
	lat     *wal.SyncLatency
	drop    int64
	base    uint64 // node count at open
	baseE   uint64 // relationship count at open
	cur     atomic.Pointer[generation]
	next    atomic.Uint64 // sequence numbers allocated
	acked   atomic.Uint64 // commits acknowledged
	abandMu sync.Mutex
	aband   map[uint64]bool // sequence numbers allocated but never committed; guarded by abandMu
	preLog  uint64          // logical fingerprint before the last close
	extMu   sync.Mutex
	ext     []External // ledgers of commits made by other code
}

// StoreDBPlan is what opening a StoreDB needs from the run, read and
// prepared by PlanStoreDB in an unmeasured Setup: the fixture spec and opener,
// the fsync latency and the fault hook.
//
// A StoreDBPlan is a plain value; Open must be called once.
type StoreDBPlan struct {
	spec fixture.Spec
	open fixture.Opener
	lat  *wal.SyncLatency
	drop int64
}

// PlanStoreDB reads the run's fixture, fsync and fault properties.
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
	return StoreDBPlan{spec: spec, open: op, lat: lat, drop: drop}, nil
}

// Open opens the store fixture of the plan (fixture.Opener.Open) and reads its
// node and relationship counts: the measured body of StoreDB. The caller
// verifies the fixture with fixture.VerifyRun after the clock stops and
// records the Notice annotation.
func (p *StoreDBPlan) Open(ctx context.Context) (*StoreDB, error) {
	fx, err := p.open.Open(ctx, p.spec)
	if err != nil {
		return nil, err
	}
	g := fx.Graph()
	n, err1 := g.Order(ctx)
	e, err2 := g.Size(ctx)
	if err := errors.Join(err1, err2); err != nil {
		return nil, errors.Join(err, fx.Close(), fx.Erase())
	}
	s := &StoreDB{fx: fx, lat: p.lat, drop: p.drop, base: n, baseE: e}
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

// Checkpoint runs one fuzzy checkpoint of the opened store synchronously
// (checkpoint.Paged.RunOnce): dirty pages written back up to the redo
// position, the CHECKPOINT record forced, the WAL truncated behind it.
func (s *StoreDB) Checkpoint(ctx context.Context) error {
	g, err := s.gen()
	if err != nil {
		return err
	}
	return g.opened.Paged().Components().Checkpoint.RunOnce(ctx)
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

// prepareReopen records the logical fingerprint of the opened store and
// closes it.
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
	o, err := store.OpenPagedCtx(ctx, s.fx.Dir(), openOptions(s.lat), nil)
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
func (s *StoreDB) Verify(ctx context.Context) error {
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
	order, err1 := lg.Order(ctx)
	size, err2 := lg.Size(ctx)
	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	if want := s.base + acked + extNodes; order != want {
		return fmt.Errorf("%w: recovered %d nodes, want %d (fixture %d + %d commits + %d external nodes)", ErrDurability, order, want, s.base, acked, extNodes)
	}
	if want := s.baseE + extEdges; size != want {
		return fmt.Errorf("%w: recovered %d edges, want %d (fixture %d + %d external edges)", ErrDurability, size, want, s.baseE, extEdges)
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
	walN, err = walBytes(filepath.Join(s.fx.Dir(), paged.WALFileName))
	return disk, walN, err
}

// Close closes the opened store.
func (s *StoreDB) Close() error { return errors.Join(s.closeGen(), s.fx.Close()) }

// Erase deletes the private copy; call it after Close.
func (s *StoreDB) Erase() error { return s.fx.Erase() }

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

// RecoveryLog is the state of a crash image of a paged store holding Txs
// committed transactions that no checkpoint covers: the files of a store
// copied while it was open, after its last commit and with its checkpointer
// held off, as a kill -9 at that instant leaves them. Recovery opens a fresh
// copy of the image, whose open replays the WAL tail.
//
// Concurrency: read-only after creation; Recovery may run from any number of
// goroutines (each on its own copy). Erase must run alone.
type RecoveryLog struct {
	dir     string // private directory; the image is dir/image
	txs     uint64
	ops     int
	copies  atomic.Uint64 // copies made for Recovery executions
	logical uint64        // set by reference, in RecoveryLog's Verify
}

func (r *RecoveryLog) image() string { return filepath.Join(r.dir, "image") }

// newCopy copies the crash image to a fresh directory under r.dir and returns
// it: the unmeasured preparation of one Recovery execution.
func (r *RecoveryLog) newCopy() (string, error) {
	dst := filepath.Join(r.dir, "copy-"+strconv.FormatUint(r.copies.Add(1), 10))
	if err := os.CopyFS(dst, os.DirFS(r.image())); err != nil {
		return "", errors.Join(err, os.RemoveAll(dst))
	}
	return dst, nil
}

// Close does nothing: the source store is already closed.
func (r *RecoveryLog) Close() error { return nil }

// Erase deletes the image and its copies.
func (r *RecoveryLog) Erase() error { return os.RemoveAll(r.dir) }

// noCheckpoint holds the paged checkpointer off for the life of a store: no
// WAL-size or age trigger fires, so every commit stays in the WAL tail.
var noCheckpoint = paged.Options{CheckpointWALBytes: 1 << 62, CheckpointInterval: 1 << 62}

// buildRecoveryLog commits txs transactions into a new paged store under
// dir/src with its checkpointer held off, copies the store's files to
// dir/image while it is still open (the crash image), then closes and deletes
// the source.
func buildRecoveryLog(ctx context.Context, dir string, txs, ops int) (*RecoveryLog, error) {
	src := filepath.Join(dir, "src")
	o, err := store.OpenPagedCtx(ctx, src, openOptions(nil), &noCheckpoint)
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
	r := &RecoveryLog{dir: dir, txs: uint64(txs), ops: ops} //nolint:gosec // G115: txs > 0
	cerr := os.CopyFS(r.image(), os.DirFS(src))
	if err := errors.Join(cerr, o.Close(), os.RemoveAll(src)); err != nil {
		return nil, err
	}
	return r, nil
}

// reference computes r.logical outside the timed region: the logical
// fingerprint of the content buildRecoveryLog committed, built independently
// of the crash image, in one transaction of a fresh in-memory paged graph
// (paged.Tx): Txs nodes keyPrefix+i, each labelled commitLabel and carrying
// ops-2 properties p<j> = i.
func (r *RecoveryLog) reference(ctx context.Context) error {
	g, err := fixture.NewStringGraph(ctx)
	if err != nil {
		return err
	}
	props := propNames(r.ops)
	err = fixture.PagedOf(g).Update(ctx, func(tx *paged.Tx[string, float64]) error {
		ps := make([]paged.Property, 0, len(props))
		for i := range r.txs {
			ps = ps[:0]
			for _, p := range props {
				ps = append(ps, paged.Property{Key: p, Value: lpg.Int64Value(int64(i))})
			}
			if _, _, err := tx.CreateKeyedNode(ctx, keyPrefix+strconv.FormatUint(i, 10), []string{commitLabel}, ps); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		r.logical, err = fixture.Logical(g)
	}
	return errors.Join(err, g.Close())
}

// check verifies a recovered copy: a clean recovery that found the WAL tail
// uncovered by any checkpoint, Txs nodes, and the reference content.
func (r *RecoveryLog) check(ctx context.Context, o *store.Opened[string, float64]) error {
	out := o.PagedRecovery()
	if !out.IsClean() {
		return fmt.Errorf("%w: recovery not clean: %w", ErrDurability, out.TailErr)
	}
	if out.Stats.Commits < r.txs {
		return fmt.Errorf("%w: recovery scanned %d commits, the image holds %d", ErrDurability, out.Stats.Commits, r.txs)
	}
	got, err := o.Graph().Order(ctx)
	if err != nil {
		return err
	}
	if got != r.txs {
		return fmt.Errorf("%w: recovered %d nodes, want %d", ErrDurability, got, r.txs)
	}
	logical, err := fixture.Logical(o.Graph())
	if err != nil {
		return err
	}
	if logical != r.logical {
		return fmt.Errorf("%w: recovered logical %016x, committed %016x", ErrDurability, logical, r.logical)
	}
	return nil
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
		Name: name, Unit: "tx", Packages: []string{"store/txn", "store/wal", "store/txn/pagedcommit", "store/record", "store/undo", "store/pagefile"},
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
				// Setup reads the properties (PlanStoreDB); Do opens the
				// store fixture, reads its counts and registers it.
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
			Name: "Checkpoint", Unit: "checkpoint", Packages: []string{"store/checkpoint", "store/pagecache", "store/wal"},
			New: func(perf.Params) (perf.Task, error) {
				var s *StoreDB
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) (err error) {
						s, err = storeOf(rc, k.Store)
						return err
					},
					do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
						if err := s.Checkpoint(ctx); err != nil {
							return perf.Result{}, err
						}
						return perf.Result{Count: 1}, nil
					},
				}, nil
			},
		},
		{
			Name: "StoreOpen", Unit: "open", Packages: []string{"store", "store/recovery", "graph/lpg/paged", "store/wal", "store/pagefile", "store/record", "store/undo", "graph/codec"},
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
					verify: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker, _ perf.Result) (uint64, error) {
						n, err := s.Graph().Order(ctx)
						return mix(n), err
					},
					teardown: func(ctx context.Context, rc *perf.RunContext, _ perf.Result) error {
						if err := s.Verify(ctx); err != nil {
							return err
						}
						return usageAnnotate(rc, s)
					},
				}, nil
			},
		},
		{
			Name: "StoreVerify", Unit: "page", Packages: []string{"store/check"},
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
						rep, err := check.Verify(ctx, s.fx.Dir(), check.VerifyOptions{})
						if err != nil {
							return perf.Result{}, err
						}
						if !rep.OK() {
							return perf.Result{}, fmt.Errorf("%w: the closed store does not verify: %v", ErrDurability, rep.Findings)
						}
						return perf.Result{Count: int64(rep.Pages)}, nil //nolint:gosec // G115: a page count
					},
					teardown: func(ctx context.Context, _ *perf.RunContext, _ perf.Result) error { return s.reopen(ctx) },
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
			Name: "RecoveryLog", Unit: "tx", Fixture: true, Packages: []string{"store", "store/txn", "store/wal", "graph/lpg/paged"},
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
			Name: "Recovery", Unit: "tx", Packages: []string{"store", "store/recovery", "store/wal", "graph/lpg/paged"},
			New: func(perf.Params) (perf.Task, error) {
				var (
					r   *RecoveryLog
					dir string
					o   *store.Opened[string, float64]
				)
				// Setup copies the crash image (unmeasured); Do opens the
				// copy, whose open recovers the WAL tail; Verify digests the
				// recovered node count and the image's logical fingerprint
				// (the WAL records scanned vary with the engine's background
				// work at the instant of the copy, so they are no digest
				// input); Teardown
				// checks the recovery and the content, then closes and
				// deletes the copy.
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) error {
						var ok bool
						if r, ok = k.Recovery.Get(rc); !ok {
							return fmt.Errorf("%w: run RecoveryLog first", ErrNoState)
						}
						var err error
						dir, err = r.newCopy()
						return err
					},
					do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
						var err error
						// The image is a copy of a store that stood still; without this the
						// open would read every page, and the task measures the replay.
						if o, err = store.OpenPagedCtx(ctx, dir, openOptions(nil), &paged.Options{AssertNotCopied: true}); err != nil {
							return perf.Result{}, err
						}
						if o.PagedRecovery() == nil {
							return perf.Result{}, fmt.Errorf("%w: the crash image held no WAL to recover", ErrDurability)
						}
						return perf.Result{Count: int64(r.txs)}, nil //nolint:gosec // G115: transaction count
					},
					verify: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker, _ perf.Result) (uint64, error) {
						n, err := o.Graph().Order(ctx)
						return mix(n) ^ mix(r.logical), err
					},
					teardown: func(ctx context.Context, _ *perf.RunContext, _ perf.Result) error {
						if o == nil {
							return os.RemoveAll(dir)
						}
						err := errors.Join(r.check(ctx, o), o.Close(), os.RemoveAll(dir))
						o = nil
						return err
					},
				}, nil
			},
		},
	}
}
