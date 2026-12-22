package storetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// Backend names: the values of the fs pin (GOGRAPH_TEST_PIN=fs=sim|os) and of
// WithBackend.
const (
	// BackendSim is the crash-simulating in-memory disk.
	BackendSim = "sim"
	// BackendOS is the operating-system filesystem under testfw.Env.TempDir.
	BackendOS = "os"
)

// Draw parameters and bounds of the factory.
const (
	// osOdds: one store in osOdds draws the operating-system backend
	// (sprint 384 DECISION 733).
	osOdds = 4
	// disableFsyncOdds: one operating-system store in disableFsyncOdds runs
	// with fsync disabled (Lucene DisableFsyncFS).
	disableFsyncOdds = 4
	// largeStore is the entity count above which the epilogue rarely checks at
	// level 2 instead of 3.
	largeStore = 100_000
	// openTimeout bounds every open, close and check the factory runs itself.
	openTimeout = 2 * time.Minute
)

// CrashKind is a crash Store.Crash simulates.
type CrashKind uint8

// The crash kinds.
const (
	// CrashNone does nothing.
	CrashNone CrashKind = iota
	// CrashProcess is a kill -9: every byte handed to the filesystem
	// survives, nothing more reaches it. simdisk.Disk.CrashProcess on simdisk;
	// on the operating system every later filesystem operation of the store
	// but Close fails.
	CrashProcess
	// CrashHost is a power loss: unsynced data and directory entries are lost
	// (simdisk.Disk.CrashHost). simdisk only.
	CrashHost
	// CrashHostTorn is a power loss during which chosen 512-byte sectors of
	// unsynced in-place page overwrites reached the disk
	// (simdisk.Disk.CrashHostTorn). simdisk only.
	CrashHostTorn
)

// String names the crash kind.
func (k CrashKind) String() string {
	switch k {
	case CrashNone:
		return "none"
	case CrashProcess:
		return "process"
	case CrashHost:
		return "host"
	case CrashHostTorn:
		return "host-torn"
	}
	return fmt.Sprintf("CrashKind(%d)", uint8(k))
}

// errProcessDead is the error every filesystem operation of a store on the
// operating system returns after a simulated process kill.
var errProcessDead = errors.New("storetest: process killed")

// config is the result of the Options of one Open.
type config struct {
	backend       string
	faults        *faultfs.Config
	model         bool
	tunes         []func(*paged.Options)
	suppress      []string
	codec         any
	weightCodec   any
	codecsSet     bool
	epilogueCrash *CrashKind
}

// Option configures Open.
type Option func(*config)

// WithBackend requires backend name (BackendSim or BackendOS) instead of
// drawing it. A GOGRAPH_TEST_PIN fs pin naming the other backend skips the
// test, as engcfg treats a pin that forces a suppressed choice.
func WithBackend(name string) Option { return func(c *config) { c.backend = name } }

// WithFaults configures the faultfs Controller wrapped around both filesystem
// seams: its rates, quota and platform traits (cfg is copied). Rand is replaced by a
// generator forked from the test's Env and CheckPageZero is always set. The
// epilogue reopens through a fresh, transparent Controller, as Lucene's
// MockDirectoryWrapper disables its random exceptions before CheckIndex.
func WithFaults(cfg *faultfs.Config) Option {
	fc := *cfg
	return func(c *config) { c.faults = &fc }
}

// WithModel attaches an empty reference model (Store.Model, Driver): every
// Reopen and the epilogue compare the recovered store with it.
func WithModel() Option { return func(c *config) { c.model = true } }

// WithTune adjusts the drawn engine options before every open. A store with a
// tune draws its options in the paged.Options form only, so the tune sees
// every drawn field.
func WithTune(fn func(*paged.Options)) Option {
	return func(c *config) { c.tunes = append(c.tunes, fn) }
}

// WithSuppress declares engine choices the test cannot support
// (engcfg.Drawer.Suppress: engcfg.ChoiceTinyCache and the others).
func WithSuppress(choices ...string) Option {
	return func(c *config) { c.suppress = append(c.suppress, choices...) }
}

// WithCodecs sets the node-key and weight codecs of a store whose types have
// no default. The defaults are the txn codec of N for string, int, int32,
// int64 and uint64 keys, and the txn weight codec of W for int64 and float64
// weights (otherwise the store is weightless). N and W must be the type
// arguments of Open.
func WithCodecs[N comparable, W any](c txn.Codec[N], wc txn.WeightCodec[W]) Option {
	return func(cfg *config) {
		cfg.codec, cfg.weightCodec, cfg.codecsSet = c, wc, true
	}
}

// WithEpilogueCrash pins the crash kind of the epilogue instead of drawing it.
// CrashHost and CrashHostTorn need the simdisk backend.
func WithEpilogueCrash(kind CrashKind) Option {
	return func(c *config) { c.epilogueCrash = &kind }
}

// Store is one test store: a paged store directory on the drawn backend, the
// options it is opened with, and the incarnation currently open. Build it with
// Open; the package documentation describes its epilogue.
//
// A Store is NOT safe for concurrent use: it belongs to the test goroutine.
type Store[N comparable, W any] struct {
	t       testing.TB
	env     *testfw.Env
	cfg     config
	backend string
	form    string
	dir     string
	disk    *simdisk.Disk
	ctl     *faultfs.Controller
	sopts   store.Options[N, W]
	// popts are the drawn paged options; tunes adjust a copy of them at
	// every open (WithTune).
	popts paged.Options
	tunes []func(*paged.Options)

	o      *store.Opened[N, W]
	stack  []byte
	opened bool
	dead   atomic.Bool

	// abandoned counts the handles of crashed incarnations, which a crash
	// leaves open; they are not reported as leaks.
	abandoned map[string]int
	// violReported is the number of Controller violations already reported
	// or excused.
	violReported int
	walCorrupt   bool

	m     *model.Graph[N, W]
	drv   any // *model.Driver[N, W] of the open incarnation
	ackFn func() uint64
}

// Open returns a store for t on a backend, engine options and filesystem
// wrappers drawn from env, opened, and registers its epilogue as a cleanup of
// t. env must be the Env testfw.Begin returned for the running test. Open
// fails t when the store cannot be opened.
func Open[N comparable, W any](t testing.TB, env *testfw.Env, opts ...Option) *Store[N, W] {
	t.Helper()
	var cfg config
	for _, o := range opts {
		o(&cfg)
	}
	s := &Store[N, W]{t: t, env: env, cfg: cfg, abandoned: map[string]int{}}
	s.draw()
	if cfg.model {
		s.m = model.New[N, W]()
	}
	t.Cleanup(s.epilogue)
	ctx, cancel := context.WithTimeout(context.Background(), openTimeout)
	defer cancel()
	if err := s.openStore(ctx); err != nil {
		t.Fatalf("storetest: open %s store %s: %v", s.backend, s.dir, err)
	}
	return s
}

// draw resolves every choice of the store from the test seed, in a fixed
// order, and records them on the NOTE line.
func (s *Store[N, W]) draw() {
	t, env, cfg := s.t, s.env, s.cfg
	t.Helper()
	r := env.Rand()
	d := engcfg.New(t, env)
	if len(cfg.suppress) > 0 {
		d.Suppress(cfg.suppress...)
	}
	s.backend = BackendSim
	if r.IntN(osOdds) == 0 {
		s.backend = BackendOS
	}
	pin, pinned := d.FS()
	if pinned {
		if pin != BackendSim && pin != BackendOS {
			t.Fatalf("storetest: GOGRAPH_TEST_PIN fs=%q: want %s or %s", pin, BackendSim, BackendOS)
		}
		s.backend = pin
	}
	switch cfg.backend {
	case "":
	case BackendSim, BackendOS:
		if pinned && pin != cfg.backend {
			t.Skipf("storetest: GOGRAPH_TEST_PIN fs=%s conflicts with the test's required backend %s", pin, cfg.backend)
		}
		s.backend = cfg.backend
	default:
		t.Fatalf("storetest: WithBackend(%q): want %s or %s", cfg.backend, BackendSim, BackendOS)
	}
	if k := cfg.epilogueCrash; k != nil && (*k == CrashHost || *k == CrashHostTorn) && s.backend != BackendSim {
		t.Fatalf("storetest: WithEpilogueCrash(%s) needs the %s backend; the store is on %s", *k, BackendSim, s.backend)
	}
	if s.backend == BackendOS {
		d.OSBackend()
	}
	s.form = "paged"
	if len(cfg.tunes) == 0 && r.IntN(2) == 0 {
		s.form = "store"
		s.sopts, _ = engcfg.Store[N, W](d)
	} else {
		s.popts, _ = d.Paged()
	}
	s.sopts.Codec, s.sopts.WeightCodec = codecs[N, W](t, &cfg)
	s.tunes = cfg.tunes

	fc := faultfs.Config{}
	if cfg.faults != nil {
		fc = *cfg.faults
	}
	if s.backend == BackendOS && r.IntN(disableFsyncOdds) == 0 {
		fc.DisableFsync = true
	}
	parent := env.TempDir()
	s.dir = filepath.Join(parent, "store")
	if s.backend == BackendSim {
		s.disk = simdisk.NewDisk(r.Uint64(), 0)
		simParents(t, s.disk, parent)
	}
	s.ctl = s.newController(&fc)
	env.AddNote(fmt.Sprintf("storetest{backend=%s form=%s disablefsync=%t faults=%s}", s.backend, s.form, fc.DisableFsync, describeFaults(cfg.faults)))
}

// newController returns a Controller configured by fc, with page-0
// immutability checked, a generator forked from the test's Env, and the
// process-kill switch of Crash.
func (s *Store[N, W]) newController(cfg *faultfs.Config) *faultfs.Controller {
	fc := *cfg
	fc.Rand = s.env.Fork()
	fc.CheckPageZero = true
	c := faultfs.NewController(fc)
	c.FailOn(func(op faultfs.Op) error {
		if s.dead.Load() && op.Kind != faultfs.KindClose {
			return errProcessDead
		}
		return nil
	})
	return c
}

// describeFaults renders a WithFaults configuration for the NOTE line: no
// semicolon, no newline.
func describeFaults(fc *faultfs.Config) string {
	if fc == nil {
		return "none"
	}
	s := fmt.Sprintf("rates%+v quota=%d shuffle=%t extras=%t handlelimit=%d windows=%t virus=%t",
		fc.Rates, fc.DiskQuota, fc.ShuffleReadDir, fc.Extras != nil, fc.HandleLimit, fc.WindowsSemantics, fc.VirusChecking)
	return strings.NewReplacer(";", ",", "\n", " ").Replace(s)
}

// codecs returns the node-key and weight codecs of the store: the ones
// WithCodecs set, else the defaults the WithCodecs documentation lists.
func codecs[N comparable, W any](t testing.TB, cfg *config) (txn.Codec[N], txn.WeightCodec[W]) {
	t.Helper()
	if cfg.codecsSet {
		c, ok := cfg.codec.(txn.Codec[N])
		if !ok || c == nil {
			t.Fatalf("storetest: WithCodecs key codec %T is not a txn.Codec of the store's key type", cfg.codec)
		}
		if cfg.weightCodec == nil {
			return c, nil
		}
		wc, ok := cfg.weightCodec.(txn.WeightCodec[W])
		if !ok {
			t.Fatalf("storetest: WithCodecs weight codec %T is not a txn.WeightCodec of the store's weight type", cfg.weightCodec)
		}
		return c, wc
	}
	var c txn.Codec[N]
	for _, cand := range []any{txn.NewStringCodec(), txn.NewInt64Codec(), txn.NewIntCodec(), txn.NewInt32Codec(), txn.NewUint64Codec()} {
		if v, ok := cand.(txn.Codec[N]); ok {
			c = v
			break
		}
	}
	if c == nil {
		t.Fatalf("storetest: no default codec for the store's key type; use WithCodecs")
	}
	for _, cand := range []any{txn.NewInt64WeightCodec(), txn.NewFloat64WeightCodec()} {
		if v, ok := cand.(txn.WeightCodec[W]); ok {
			return c, v
		}
	}
	return c, nil
}

// simParents creates dir on d and makes every name on its path durable, so a
// host crash keeps the store's parent.
func simParents(t testing.TB, d *simdisk.Disk, dir string) {
	t.Helper()
	if err := d.MkdirAll(dir, 0); err != nil {
		t.Fatalf("storetest: simdisk MkdirAll %s: %v", dir, err)
	}
	for p := dir; filepath.Dir(p) != p; p = filepath.Dir(p) {
		if err := d.DirSync(filepath.Dir(p)); err != nil {
			t.Fatalf("storetest: simdisk DirSync %s: %v", filepath.Dir(p), err)
		}
	}
}

// fsys returns the filesystem seams of the next incarnation: the Controller's
// wrappers over the backend (simdisk adapters bound to the disk's current
// incarnation).
func (s *Store[N, W]) fsys() (pagefile.FS, paged.WALFS) {
	if s.disk != nil {
		return s.ctl.PageFS(s.disk.PageFS()), s.ctl.WALFS(s.disk.WALFS())
	}
	return s.ctl.PageFS(pagefile.NewOSFS(nil)), s.ctl.WALFS(faultfs.OSWALFS{})
}

// openStore opens the next incarnation with the store's options.
func (s *Store[N, W]) openStore(ctx context.Context) error {
	popts := s.popts
	for _, fn := range s.tunes {
		fn(&popts)
	}
	popts.NoSync = false
	popts.FS, popts.WALFS = s.fsys()
	o, err := store.OpenPagedCtx(ctx, s.dir, s.sopts, &popts)
	if err != nil {
		return err
	}
	s.o, s.stack, s.opened = o, debug.Stack(), true
	return nil
}

// Dir returns the store directory (a path on the simulated disk for
// BackendSim).
func (s *Store[N, W]) Dir() string { return s.dir }

// Backend returns BackendSim or BackendOS.
func (s *Store[N, W]) Backend() string { return s.backend }

// Disk returns the simulated disk, nil on the operating system.
func (s *Store[N, W]) Disk() *simdisk.Disk { return s.disk }

// Faults returns the Controller of the store's filesystem wrappers, through
// which a test arms faults (LieOnSync, FailOn, rules) and reads counts.
func (s *Store[N, W]) Faults() *faultfs.Controller { return s.ctl }

// Model returns the reference model, nil without WithModel.
func (s *Store[N, W]) Model() *model.Graph[N, W] { return s.m }

// Opened returns the open incarnation, nil while the store is closed or
// crashed.
func (s *Store[N, W]) Opened() *store.Opened[N, W] { return s.o }

// Graph returns the store-backed graph of the open incarnation. It fails the
// test when the store is not open.
func (s *Store[N, W]) Graph() *paged.Graph[N, W] {
	s.t.Helper()
	if s.o == nil {
		s.t.Fatalf("storetest: Graph of a store that is not open")
	}
	return s.o.Paged()
}

// Ack records that the engine acknowledged model version v. A test that
// drives the model itself, committing a model transaction before the engine
// commit it mirrors, calls Ack after each acknowledged commit; a reopen then
// accepts version v, or v plus the one model version above it (the in-flight
// transaction applied completely). Without Ack and without Driver the newest
// model version is the acknowledged one.
func (s *Store[N, W]) Ack(v uint64) { s.ackFn = func() uint64 { return v } }

// ExpectUncleanWAL declares that the test corrupted the WAL: an epilogue
// reopen refused with *store.UncleanPagedError then ends the epilogue without
// failing the test.
func (s *Store[N, W]) ExpectUncleanWAL() { s.walCorrupt = true }

// Driver returns the model driver of s's open incarnation (model.NewDriver
// over the model and the store-backed graph), creating it on the first call
// after each open; its acknowledged version is the one reopens check. A new
// incarnation gets a new driver, which keeps no randgen handle of the old one:
// a randgen workload is not continued across a Crash or Reopen. Driver fails
// the test without WithModel or while the store is not open.
func Driver[N ~string, W ~int64](s *Store[N, W]) *model.Driver[N, W] {
	s.t.Helper()
	if s.m == nil {
		s.t.Fatalf("storetest: Driver needs WithModel")
	}
	if s.o == nil {
		s.t.Fatalf("storetest: Driver of a store that is not open")
	}
	if d, ok := s.drv.(*model.Driver[N, W]); ok {
		return d
	}
	d := model.NewDriver(s.m, s.o.Paged())
	s.drv, s.ackFn = d, d.Acked
	return d
}

// Close closes the open incarnation; a second call, or a call on a crashed
// store, returns nil. After a successful close every file the store opened
// must be closed and no page-0 rewrite may have happened: each violation fails
// the test with the stack of the operation.
func (s *Store[N, W]) Close(ctx context.Context) error {
	s.t.Helper()
	if s.o == nil {
		return nil
	}
	o := s.o
	s.o, s.drv = nil, nil
	if err := o.CloseCtx(ctx); err != nil {
		return err
	}
	s.checkHandles()
	return nil
}

// Reopen opens the store again after Close or Crash; recovery runs inside the
// open. With a model it then compares the store with the acknowledged model
// state (see Ack), failing the test on a difference. The error is the open's.
func (s *Store[N, W]) Reopen(ctx context.Context) error {
	s.t.Helper()
	if s.o != nil {
		return errors.New("storetest: Reopen of an open store: Close or Crash it first")
	}
	s.dead.Store(false)
	if err := s.openStore(ctx); err != nil {
		return err
	}
	if s.m != nil {
		s.verifyModel(ctx, "reopen")
	}
	return nil
}

// Crash simulates kind on the store, open or closed. An open incarnation is
// then closed — its I/O is dead, so only a hang fails the test — and the store
// must be reopened with Reopen. CrashHost and CrashHostTorn fail the test on
// the operating-system backend.
func (s *Store[N, W]) Crash(kind CrashKind) {
	s.t.Helper()
	switch kind {
	case CrashNone:
		return
	case CrashProcess:
	case CrashHost, CrashHostTorn:
		if s.disk == nil {
			s.t.Fatalf("storetest: a %s crash needs the %s backend (WithBackend); the store is on %s", kind, BackendSim, s.backend)
		}
	default:
		s.t.Fatalf("storetest: unknown crash kind %s", kind)
	}
	s.reportViolations()
	o := s.o
	s.o, s.drv = nil, nil
	switch kind {
	case CrashProcess:
		if s.disk != nil {
			s.disk.CrashProcess()
		} else if o != nil {
			s.dead.Store(true)
		}
	case CrashHost:
		s.disk.CrashHost()
	case CrashHostTorn:
		s.crashTorn()
	}
	if o != nil {
		s.closeCrashed(o)
		s.abandoned = map[string]int{}
		for _, h := range s.ctl.OpenHandles() {
			s.abandoned[handleKey(h)]++
		}
	}
	s.violReported = len(s.ctl.Violations())
}

// crashTorn crashes the host keeping, for a random half of the data pages
// whose live image differs from their durable image, a random proper prefix of
// their sectors.
func (s *Store[N, W]) crashTorn() {
	const sector = 512
	r := s.env.Rand()
	snap := s.disk.Snapshot()
	pages := filepath.Join(s.dir, pagefile.PagesDir) + string(filepath.Separator)
	var runs []simdisk.SectorRun
	for _, p := range sortedKeys(snap) {
		if !strings.HasPrefix(p, pages) {
			continue
		}
		durable, err := s.disk.DurableImage(p)
		if err != nil {
			continue // a file with no durable image has no in-place overwrite
		}
		live := snap[p]
		n := min(len(live), len(durable)) / pagefile.PageSize
		for pg := range n {
			off := pg * pagefile.PageSize
			if bytes.Equal(live[off:off+pagefile.PageSize], durable[off:off+pagefile.PageSize]) || r.IntN(2) == 0 {
				continue
			}
			runs = append(runs, simdisk.SectorRun{Path: p, Off: int64(off), Sectors: 1 + r.IntN(pagefile.PageSize/sector-1)})
		}
	}
	s.env.AddNote(fmt.Sprintf("storetest.tornruns=%d", len(runs)))
	if err := s.disk.CrashHostTorn(runs...); err != nil {
		s.t.Logf("storetest: torn crash refused (%v): crashing the host whole", err)
		s.disk.CrashHost()
	}
}

// closeCrashed closes an incarnation whose I/O a crash killed: an error is
// the expected outcome; only a hang fails the test.
func (s *Store[N, W]) closeCrashed(o *store.Opened[N, W]) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), openTimeout)
	defer cancel()
	_ = o.CloseCtx(ctx) // the crashed incarnation's I/O fails: an error is expected
	if ctx.Err() != nil {
		s.t.Errorf("storetest: Close of the crashed store %s did not return within %v", s.dir, openTimeout)
	}
}

// handleKey identifies an open handle for the abandoned-handle multiset.
func handleKey(h faultfs.Handle) string { return h.Path + "\x00" + h.Stack }

// checkHandles fails the test for every handle still open after a clean close
// (handles a crash abandoned excepted) and reports pending violations.
func (s *Store[N, W]) checkHandles() {
	s.t.Helper()
	left := make(map[string]int, len(s.abandoned))
	for k, n := range s.abandoned {
		left[k] = n
	}
	for _, h := range s.ctl.OpenHandles() {
		if k := handleKey(h); left[k] > 0 {
			left[k]--
			continue
		}
		s.t.Errorf("storetest: file handle leak: %s is still open after Close; opened at:\n%s", h.Path, h.Stack)
	}
	s.reportViolations()
}

// reportViolations fails the test once for every Controller violation not yet
// reported or excused.
func (s *Store[N, W]) reportViolations() {
	s.t.Helper()
	v := s.ctl.Violations()
	for _, x := range v[min(s.violReported, len(v)):] {
		s.t.Errorf("storetest: filesystem violation: %s: %s; at:\n%s", x.Op, x.Msg, x.Stack)
	}
	s.violReported = len(v)
}

// ackedVersion returns the model version the engine acknowledged last.
func (s *Store[N, W]) ackedVersion() uint64 {
	if s.ackFn != nil {
		return s.ackFn()
	}
	return s.m.Version()
}

// verifyModel compares the open incarnation with the acknowledged model
// version, or that version plus the one in-flight transaction, and fails the
// test when it equals neither.
func (s *Store[N, W]) verifyModel(ctx context.Context, when string) bool {
	t := s.t
	t.Helper()
	g := s.o.Paged()
	snap := g.BeginRead()
	defer g.EndRead(snap)
	acked, newest := s.ackedVersion(), s.m.Version()
	if newest > acked+1 {
		t.Errorf("storetest: %s: the model holds %d versions above the acknowledged version %d; at most one transaction may be in flight", when, newest-acked, acked)
		return false
	}
	c := &captureTB{TB: t}
	if model.AssertEqual(ctx, c, s.m, acked, g, snap) {
		return true
	}
	if newest == acked+1 {
		c2 := &captureTB{TB: t}
		if model.AssertEqual(ctx, c2, s.m, newest, g, snap) {
			return true
		}
		c.msgs = append(c.msgs, c2.msgs...)
	}
	t.Errorf("storetest: %s: the store equals neither the acknowledged model version %d (Durability) nor that version plus the in-flight transaction (Atomicity):\n%s",
		when, acked, strings.Join(c.msgs, "\n"))
	return false
}

// captureTB records the errors model.AssertEqual reports instead of failing
// the test, so a second candidate version can be tried.
type captureTB struct {
	testing.TB
	msgs []string
}

func (c *captureTB) Helper()           {}
func (c *captureTB) Error(args ...any) { c.msgs = append(c.msgs, fmt.Sprint(args...)) }
func (c *captureTB) Errorf(format string, args ...any) {
	c.msgs = append(c.msgs, fmt.Sprintf(format, args...))
}

// entities returns the node and relationship count of the open incarnation,
// 0 when the count store declines.
func (s *Store[N, W]) entities(ctx context.Context) uint64 {
	g := s.o.Paged()
	n, err := g.Order(ctx)
	if err != nil {
		return 0
	}
	m, err := g.Size(ctx)
	if err != nil {
		return 0
	}
	return n + m
}

// checkInput is the storecheck input of the store: its backend read without
// wrappers.
func (s *Store[N, W]) checkInput() storecheck.Input {
	if s.disk != nil {
		return storecheck.Input{FS: s.disk.PageFS(), WALFS: s.disk.WALFS(), Dir: s.dir}
	}
	return storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: s.dir}
}

// epilogue is the cleanup Open registers; the package documentation lists its
// steps.
func (s *Store[N, W]) epilogue() {
	t := s.t
	t.Helper()
	if s.o != nil {
		if !t.Failed() {
			t.Errorf("storetest: store %s was not closed by the test; opened at:\n%s", s.dir, s.stack)
		}
		ctx, cancel := context.WithTimeout(context.Background(), openTimeout)
		_ = s.o.CloseCtx(ctx) // releases the engine's goroutines; the test already failed
		cancel()
		s.o = nil
		s.dumpImage()
		return
	}
	if t.Failed() || !s.opened {
		s.dumpImage()
		return
	}
	kind := s.drawEpilogueCrash()
	s.env.AddNote("storetest.epilogue=" + kind.String())
	s.Crash(kind)
	s.ctl, s.abandoned, s.violReported = s.newController(&faultfs.Config{}), map[string]int{}, 0
	ctx, cancel := context.WithTimeout(context.Background(), openTimeout)
	defer cancel()
	if err := s.openStore(ctx); err != nil {
		var unclean *store.UncleanPagedError
		if errors.As(err, &unclean) && s.walCorrupt {
			return
		}
		t.Errorf("storetest: epilogue: reopen of %s after a %s crash: %v", s.dir, kind, err)
		s.dumpImage()
		return
	}
	if s.m != nil {
		s.verifyModel(ctx, "epilogue after a "+kind.String()+" crash")
	}
	level := storecheck.LevelCrossRef
	if testfw.Rarely(s.env.Rand()) && s.entities(ctx) > largeStore {
		level = storecheck.LevelStructure
	}
	if err := s.Close(ctx); err != nil {
		t.Errorf("storetest: epilogue: close of %s after recovery: %v", s.dir, err)
		s.dumpImage()
		return
	}
	rep, err := storecheck.Check(ctx, s.checkInput(), level)
	switch {
	case err != nil:
		t.Errorf("storetest: epilogue: storecheck %s of %s: %v", level, s.dir, err)
	case !rep.OK():
		t.Errorf("storetest: epilogue: %s after a %s crash fails storecheck %s:\n%s", s.dir, kind, level, rep)
	}
	if t.Failed() {
		s.dumpImage()
	}
}

// drawEpilogueCrash returns the pinned epilogue crash kind or draws one:
// none, process and host with probability 1/3 each, host with torn pages
// under testfw.Rarely; on the operating system none or process.
func (s *Store[N, W]) drawEpilogueCrash() CrashKind {
	if k := s.cfg.epilogueCrash; k != nil {
		return *k
	}
	r := s.env.Rand()
	if s.disk == nil {
		return testfw.Pick(r, []CrashKind{CrashNone, CrashProcess})
	}
	if testfw.Rarely(r) {
		return CrashHostTorn
	}
	return testfw.Pick(r, []CrashKind{CrashNone, CrashProcess, CrashHost})
}
