package faultfs

import (
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Kind names one operation a wrapper observes.
type Kind uint8

// The operations a wrapper observes, counts and can fault.
const (
	// KindOpen is OpenFile.
	KindOpen Kind = iota
	// KindRead is ReadAt on a data file or Read on a WAL file.
	KindRead
	// KindWrite is WriteAt on a data file or Write on a WAL file.
	KindWrite
	// KindSync is Sync on a file.
	KindSync
	// KindSyncLied is a Sync that [Controller.LieOnSync] answered with nil
	// without forwarding it.
	KindSyncLied
	// KindSyncDir is [PageFS.SyncDir], whose path is the directory, or
	// [WALFS.ParentDirSync], whose path is the child whose parent is fsynced.
	KindSyncDir
	// KindTruncate is Truncate on a file; [Op.Off] is the new size.
	KindTruncate
	// KindStat is Stat on a data file.
	KindStat
	// KindSeek is Seek on a WAL file.
	KindSeek
	// KindClose is Close on a file.
	KindClose
	// KindRename is Rename; its path is the source path.
	KindRename
	// KindRemove is Remove.
	KindRemove
	// KindMkdirAll is MkdirAll.
	KindMkdirAll
	// KindReadDir is [WALFS.ReadDir].
	KindReadDir

	numKinds
)

var kindNames = [numKinds]string{
	"open", "read", "write", "sync", "sync-lied", "syncdir", "truncate",
	"stat", "seek", "close", "rename", "remove", "mkdirall", "readdir",
}

// String returns the operation's lower-case name.
func (k Kind) String() string {
	if k < numKinds {
		return kindNames[k]
	}
	return "Kind(" + strconv.Itoa(int(k)) + ")"
}

// Kinds is a set of [Kind] values.
type Kinds uint32

// KindsOf returns the set of kinds.
func KindsOf(kinds ...Kind) Kinds {
	var s Kinds
	for _, k := range kinds {
		s |= 1 << k
	}
	return s
}

// Contains reports whether k is in s.
func (s Kinds) Contains(k Kind) bool { return k < numKinds && s&(1<<k) != 0 }

// Op is one operation as a wrapper observed it.
type Op struct {
	// Kind is the operation.
	Kind Kind
	// Path is the file or directory path (the source of a rename, the child
	// of a parent-directory fsync).
	Path string
	// Off is the file offset of a read or write, the new size of a truncate,
	// and -1 for every other operation.
	Off int64
	// Len is the length of a read or write buffer, else 0.
	Len int
	// Seq numbers the operations in the order they reached the Controller,
	// from 1.
	Seq uint64
	// Step is the value [Config.Step] returned when the operation began: the
	// last test point hit, under the gograph_testpoint build tag.
	Step string
}

// String renders the operation for test output.
func (o Op) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "#%d %s %s", o.Seq, o.Kind, o.Path)
	if o.Off >= 0 {
		fmt.Fprintf(&b, " off=%d len=%d", o.Off, o.Len)
	}
	if o.Step != "" {
		fmt.Fprintf(&b, " step=%s", o.Step)
	}
	return b.String()
}

// ErrInjected is wrapped by every error a wrapper injects; errors.Is
// separates injected faults from the backend's own errors.
var ErrInjected = errors.New("faultfs: injected fault")

// FaultError is an injected failure: a rate draw, a [Rule], a
// [Controller.FailOn] function, the disk quota, or an emulated platform
// trait. It wraps both [ErrInjected] and Err (syscall.EIO, syscall.ENOENT,
// syscall.ENOSPC, syscall.EMFILE, syscall.EACCES, or the error a rule or
// FailOn function supplied).
type FaultError struct {
	// Op is the operation that failed.
	Op Op
	// Err is the error the operation reports.
	Err error
}

// Error describes the fault and the operation.
func (e *FaultError) Error() string {
	return fmt.Sprintf("faultfs: injected fault on %s: %v", e.Op, e.Err)
}

// Unwrap returns [ErrInjected] and Err.
func (e *FaultError) Unwrap() []error { return []error{ErrInjected, e.Err} }

// Rates are the per-operation probabilities, each in [0, 1], that an
// operation fails before reaching the backend. A zero rate draws nothing.
type Rates struct {
	// Open fails OpenFile with syscall.EIO.
	Open float64
	// OpenNotExist fails OpenFile without os.O_CREATE with syscall.ENOENT
	// (errors.Is(err, fs.ErrNotExist) holds); drawn before Open.
	OpenNotExist float64
	// FirstWrite fails the first write through each handle with
	// syscall.EIO; when it does not fire, Write is drawn.
	FirstWrite float64
	// Write fails a write with syscall.EIO.
	Write float64
	// Read fails a read with syscall.EIO.
	Read float64
	// Sync fails a file Sync with syscall.EIO.
	Sync float64
	// SyncDir fails a directory fsync with syscall.EIO.
	SyncDir float64
	// Rename fails Rename with syscall.EIO.
	Rename float64
	// Remove fails Remove with syscall.EIO.
	Remove float64
	// Truncate fails Truncate with syscall.EIO.
	Truncate float64
}

// Rule is one deterministic fault, with the field semantics of
// internal/testfs.Rule. An operation matches when its kind is in Ops and
// Path is nil or returns true for its path. The rule lets the first Skip
// matching operations through and fires on the next Times matching
// operations (every one after Skip when Times is 0). The first rule that
// fires, in the order the rules were added, decides the operation.
//
// A firing rule first sleeps Delay, then, when Block is non-nil, waits until
// Block is closed. Then, when Err is non-nil, the operation fails with a
// [*FaultError] wrapping Err without running — except a write with
// ShortWrite > 0, which writes the first ShortWrite bytes and then fails.
// When Err is nil the operation runs normally after the wait.
type Rule struct {
	Path       func(path string) bool
	Err        error
	Block      <-chan struct{}
	Delay      time.Duration
	Skip       int
	Times      int
	ShortWrite int
	Ops        Kinds
}

type ruleState struct {
	Rule
	seen, fired int
}

// Config configures a [Controller]. The zero value with Rand set injects
// nothing.
type Config struct {
	// Rand is the Controller's private generator; the Controller takes
	// ownership. Pass env.Fork() from the test goroutine. NewController
	// panics when it is nil, since a missing generator is a test-setup bug.
	Rand *rand.Rand
	// Rates are the random failure probabilities per operation class.
	Rates Rates
	// DiskQuota, when positive, bounds the bytes held by every file opened
	// through the Controller's wrappers (files never opened through them are
	// not counted). A write that would grow usage past it transfers the bytes
	// that fit, then fails with syscall.ENOSPC.
	DiskQuota int64
	// Step, when non-nil, is called as each operation begins and its result
	// stored in [Op.Step]. Under the gograph_testpoint tag pass the Name
	// method of a tpoint.Last action.
	Step func() string
	// LogSize, when positive, retains the last LogSize operations for
	// [Controller.Log].
	LogSize int
	// CheckPageZero records a violation when a data file's bytes
	// [0, pagefile.PageSize) are written after the file's first successful
	// Sync (docs/storage-format-v1.md §5.1: page 0 is immutable).
	CheckPageZero bool
	// ShuffleReadDir returns directory listings in a seeded random order
	// (Lucene ShuffleFS).
	ShuffleReadDir bool
	// Extras, when non-nil, is asked after each successful MkdirAll whether
	// dir receives an empty file named extra0 (Lucene ExtrasFS). The file is
	// created unless a file of that name exists.
	Extras func(dir string) bool
	// HandleLimit, when positive, fails an open beyond that many open handles
	// with syscall.EMFILE (Lucene HandleLimitFS).
	HandleLimit int
	// WindowsSemantics fails Remove of an open file, and Rename from or onto
	// one, with syscall.EACCES (Lucene WindowsFS).
	WindowsSemantics bool
	// VirusChecking refuses Remove with syscall.EACCES when
	// (counter·fnv32a(path)) mod 5 = 1, counter numbering the Remove calls
	// from 1; never for a file named wal.lock (Lucene VirusCheckingFS).
	VirusChecking bool
	// DisableFsync answers file and directory fsyncs with nil without
	// forwarding them; they are still counted under their kind (Lucene
	// DisableFsyncFS). Use it only over the operating-system backend: on
	// simdisk it would make every write volatile.
	DisableFsync bool
}

// Handle is an open file as [Controller.OpenHandles] reports it.
type Handle struct {
	// Path is the file's current path.
	Path string
	// Stack is the goroutine stack of the OpenFile call.
	Stack string
}

// Violation is a misuse the wrappers recorded instead of failing the call:
// use after close, or a write into a sealed page 0.
type Violation struct {
	// Op is the offending operation.
	Op Op
	// Msg describes the violation.
	Msg string
	// Stack is the goroutine stack of the offending call.
	Stack string
}

// Flip is one bit a wrapper flipped.
type Flip struct {
	// Path is the file.
	Path string
	// Off is the file offset of the flipped byte.
	Off int64
	// Bit is the flipped bit, 0 (least significant) to 7.
	Bit uint8
}

// Controller holds the fault configuration and every piece of bookkeeping
// that its wrappers share. It is safe for concurrent use.
type Controller struct {
	cfg Config

	mu         sync.Mutex
	rng        *rand.Rand
	seq        uint64
	counts     [numKinds]int64
	pathCounts map[string]*[numKinds]int64
	written    int64
	ring       []Op
	ringNext   int
	injected   []Op
	rules      []*ruleState
	failOn     []func(Op) error
	lieOn      []func(string) bool
	flipRead   map[string]int
	flips      []Flip
	handles    map[*handle]struct{}
	opening    int
	violations []Violation
	sizes      map[string]int64
	used, peak int64
	sealed     map[string]bool
	removes    uint64

	// gate is held shared by every operation while it runs on the backend and
	// exclusively by Kill, which so waits for them. It guards killed and
	// killedWritten, is taken before mu, and is never held while a rule waits
	// or a FailOn function runs.
	gate          sync.RWMutex
	killed        error
	killedWritten int64
}

// NewController returns a Controller configured by cfg. It panics when
// cfg.Rand is nil.
func NewController(cfg Config) *Controller { //nolint:gocritic // hugeParam: Config is copied once at construction; by value mirrors NewPageFS and NewWALFS
	if cfg.Rand == nil {
		panic("faultfs: Config.Rand is nil; pass env.Fork()")
	}
	c := &Controller{
		cfg:        cfg,
		rng:        cfg.Rand,
		pathCounts: make(map[string]*[numKinds]int64),
		flipRead:   make(map[string]int),
		handles:    make(map[*handle]struct{}),
		sizes:      make(map[string]int64),
		sealed:     make(map[string]bool),
	}
	if cfg.LogSize > 0 {
		c.ring = make([]Op, 0, cfg.LogSize)
	}
	return c
}

// AddRule appends r after the rules already added. Its Skip counts only
// operations from now on.
func (c *Controller) AddRule(r Rule) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rules = append(c.rules, &ruleState{Rule: r})
}

// FailOn appends fn, which is called with every operation that no platform
// trait, rule, rate or quota already failed; a non-nil result fails the
// operation with a [*FaultError] wrapping it. fn runs outside the
// Controller's mutex, on the goroutine performing the operation: the store's
// goroutines call it at the same time, so what it changes needs its own
// synchronisation, or [Controller.FailOnSerial].
func (c *Controller) FailOn(fn func(Op) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failOn = append(c.failOn, fn)
}

// FailOnSerial is [Controller.FailOn] for an fn that changes variables without
// synchronisation: no two calls of fn overlap. fn must not block on another
// operation of c, nor start one: that operation would wait for fn.
func (c *Controller) FailOnSerial(fn func(Op) error) {
	var mu sync.Mutex
	c.FailOn(func(op Op) error {
		mu.Lock()
		defer mu.Unlock()
		return fn(op)
	})
}

// Kill ends the I/O of the process, as a kill -9 does: it waits for the
// operations already running on the backend, and from its return every other
// operation but Close fails with a [*FaultError] wrapping err, without reaching
// the backend, until [Controller.Revive]. A lied Sync, which never reaches it,
// still returns nil. Kill must not be called from [Config.Extras] or from the
// backend, which run inside an operation.
func (c *Controller) Kill(err error) {
	c.gate.Lock()
	defer c.gate.Unlock()
	c.killed, c.killedWritten = err, c.BytesWritten()
}

// Revive ends the effect of [Controller.Kill], for the next process.
func (c *Controller) Revive() {
	c.gate.Lock()
	defer c.gate.Unlock()
	c.killed = nil
}

// WrittenAtKill returns the value of [Controller.BytesWritten] at the instant
// of the last [Controller.Kill], 0 before the first.
func (c *Controller) WrittenAtKill() int64 {
	c.gate.RLock()
	defer c.gate.RUnlock()
	return c.killedWritten
}

// LieOnSync makes every later file Sync whose path match accepts return nil
// without reaching the backend, logged and counted as [KindSyncLied].
func (c *Controller) LieOnSync(match func(path string) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lieOn = append(c.lieOn, match)
}

// FlipOnRead arms one flip: the next read of path that returns at least one
// byte has one bit, at a position drawn from the generator, flipped in the
// returned buffer. Each call arms one more flip.
func (c *Controller) FlipOnRead(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flipRead[path]++
}

// Flips returns every flip performed so far, oldest first.
func (c *Controller) Flips() []Flip {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.flips)
}

// Injected returns every operation that failed with an injected fault,
// in order.
func (c *Controller) Injected() []Op {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.injected)
}

// Log returns the last [Config.LogSize] operations, oldest first.
func (c *Controller) Log() []Op {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.ring) < cap(c.ring) {
		return slices.Clone(c.ring)
	}
	out := make([]Op, 0, len(c.ring))
	out = append(out, c.ring[c.ringNext:]...)
	return append(out, c.ring[:c.ringNext]...)
}

// Count returns how many operations of kind k began.
func (c *Controller) Count(k Kind) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if k >= numKinds {
		return 0
	}
	return c.counts[k]
}

// PathCount returns how many operations of kind k began on path.
func (c *Controller) PathCount(path string, k Kind) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	pc := c.pathCounts[path]
	if pc == nil || k >= numKinds {
		return 0
	}
	return pc[k]
}

// BytesWritten returns the bytes the backends accepted through writes.
func (c *Controller) BytesWritten() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.written
}

// UsedBytes returns the bytes currently held by the files the wrappers know.
func (c *Controller) UsedBytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used
}

// PeakBytes returns the highest value [Controller.UsedBytes] reached.
func (c *Controller) PeakBytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.peak
}

// OpenHandles returns the handles opened and not yet closed.
func (c *Controller) OpenHandles() []Handle {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Handle, 0, len(c.handles))
	for h := range c.handles {
		out = append(out, Handle{Path: h.path, Stack: string(h.stack)})
	}
	slices.SortFunc(out, func(a, b Handle) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// Violations returns the violations recorded so far, in order.
func (c *Controller) Violations() []Violation {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.violations)
}

// CheckClosed fails t once for every handle still open, with the stack of
// its OpenFile call, and once for every recorded violation. Call it after
// the code under test has closed everything, typically from t.Cleanup.
func (c *Controller) CheckClosed(t testing.TB) {
	t.Helper()
	for _, h := range c.OpenHandles() {
		t.Errorf("faultfs: file handle leak: %s is still open; opened at:\n%s", h.Path, h.Stack)
	}
	for _, v := range c.Violations() {
		t.Errorf("faultfs: violation: %s: %s; at:\n%s", v.Op, v.Msg, v.Stack)
	}
}

// handle is the bookkeeping of one open file. Every field but stack and the
// immutable flags is guarded by the Controller's mutex.
type handle struct {
	path   string
	data   bool // a data file (PageFS), subject to CheckPageZero
	append bool // opened with os.O_APPEND
	stack  []byte
	closed bool
	wrote  bool
	pos    int64 // position of a sequential (WAL) file
}

// req describes an operation for begin.
type req struct {
	kind Kind
	h    *handle
	path string
	off  int64
	n    int
	flag int    // OpenFile flags
	to   string // Rename destination
	// seqIO takes the offset from the handle: its position, or the file's
	// size for a write through an os.O_APPEND handle.
	seqIO bool
}

// decision is what begin chose for one operation.
type decision struct {
	op    Op
	err   error // fail; nil runs the operation
	short int   // with err, a write first transfers this many bytes
	lie   bool  // a lied Sync: return nil without forwarding
	skip  bool  // DisableFsync: return nil without forwarding
	gated bool  // holds Controller.gate shared, until leave
	// write accounting: the size before the write and the end reserved
	prevSize, reservedEnd int64
}

func (c *Controller) newOpLocked(kind Kind, path string, off int64, n int) Op {
	c.seq++
	op := Op{Kind: kind, Path: path, Off: off, Len: n, Seq: c.seq}
	if c.cfg.Step != nil {
		op.Step = c.cfg.Step()
	}
	c.counts[kind]++
	pc := c.pathCounts[path]
	if pc == nil {
		pc = new([numKinds]int64)
		c.pathCounts[path] = pc
	}
	pc[kind]++
	if cap(c.ring) > 0 {
		if len(c.ring) < cap(c.ring) {
			c.ring = append(c.ring, op)
		} else {
			c.ring[c.ringNext] = op
			c.ringNext = (c.ringNext + 1) % len(c.ring)
		}
	}
	return op
}

func (c *Controller) violateLocked(op Op, msg string) {
	c.violations = append(c.violations, Violation{Op: op, Msg: msg, Stack: string(debug.Stack())})
}

func (c *Controller) draw(rate float64) bool {
	return rate > 0 && c.rng.Float64() < rate
}

func (c *Controller) openLocked(path string) bool {
	for h := range c.handles {
		if h.path == path {
			return true
		}
	}
	return false
}

// begin records the operation and decides its fate: the platform traits,
// then the rules, the rates, the quota, the sync lies and DisableFsync, and,
// outside the mutex, the FailOn functions and Kill. The caller defers leave.
func (c *Controller) begin(r *req) decision {
	c.mu.Lock()
	if r.h != nil {
		r.path = r.h.path
		if r.seqIO {
			r.off = r.h.pos
			if r.kind == KindWrite && r.h.append {
				r.off = c.sizes[r.path]
			}
		}
		if r.h.closed {
			d := decision{op: c.newOpLocked(r.kind, r.path, r.off, r.n)}
			c.violateLocked(d.op, "use after close")
			c.mu.Unlock()
			d.err = fmt.Errorf("faultfs: %s %s: %w", r.kind, r.path, os.ErrClosed)
			return d
		}
	}
	kind := r.kind
	if kind == KindSync && c.liesLocked(r.path) {
		kind = KindSyncLied
	}
	d := decision{op: c.newOpLocked(kind, r.path, r.off, r.n)}
	if kind == KindSyncLied {
		d.lie = true
		c.mu.Unlock()
		return d
	}
	var errno error
	var wait *Rule
	errno = c.platformLocked(r)
	if errno == nil {
		wait, d.short, errno = c.ruleLocked(d.op)
	}
	if errno == nil {
		errno = c.rateLocked(r)
	}
	if r.kind == KindWrite {
		r.h.wrote = true
		if errno == nil {
			if fit, full := c.quotaLocked(r); full {
				errno, d.short = syscall.ENOSPC, fit
			}
		}
		d.prevSize = c.sizes[r.path]
		written := r.n
		if errno != nil {
			written = min(max(d.short, 0), r.n)
		}
		d.reservedEnd = r.off + int64(written)
		if written > 0 {
			c.growLocked(r.path, d.reservedEnd)
		}
	}
	if r.kind == KindOpen && errno == nil {
		c.opening++
	}
	if errno == nil && c.cfg.DisableFsync && (kind == KindSync || kind == KindSyncDir) {
		d.skip = true
	}
	if errno != nil {
		d.err = &FaultError{Op: d.op, Err: errno}
		c.injected = append(c.injected, d.op)
	}
	fns := c.failOn
	c.mu.Unlock()

	if wait != nil {
		if wait.Delay > 0 {
			time.Sleep(wait.Delay)
		}
		if wait.Block != nil {
			<-wait.Block
		}
	}
	if d.err == nil {
		for _, fn := range fns {
			if e := fn(d.op); e != nil {
				c.refuse(r, &d, e)
				break
			}
		}
	}
	if d.err != nil && d.short == 0 {
		return d // the backend is not reached
	}
	c.gate.RLock()
	killed := c.killed
	if killed == nil {
		d.gated = true
		return d
	}
	c.gate.RUnlock()
	if d.err == nil {
		c.refuse(r, &d, killed)
	}
	d.short = 0
	return d
}

// leave ends an operation that begin let reach the backend.
func (c *Controller) leave(d *decision) {
	if d.gated {
		c.gate.RUnlock()
	}
}

// refuse fails with err an operation that begin had let through.
func (c *Controller) refuse(r *req, d *decision, err error) {
	d.err = &FaultError{Op: d.op, Err: err}
	d.skip = false
	c.mu.Lock()
	defer c.mu.Unlock()
	c.injected = append(c.injected, d.op)
	if r.kind == KindOpen {
		c.opening--
	}
	if r.kind == KindWrite {
		c.shrinkLocked(r.path, d.reservedEnd, d.prevSize, d.op.Off, 0)
	}
}

func (c *Controller) liesLocked(path string) bool {
	for _, m := range c.lieOn {
		if m(path) {
			return true
		}
	}
	return false
}

// platformLocked applies the emulated platform traits.
func (c *Controller) platformLocked(r *req) error {
	switch r.kind {
	case KindOpen:
		if c.cfg.HandleLimit > 0 && len(c.handles)+c.opening >= c.cfg.HandleLimit {
			return syscall.EMFILE
		}
	case KindRemove:
		if c.cfg.WindowsSemantics && c.openLocked(r.path) {
			return syscall.EACCES
		}
		if c.cfg.VirusChecking {
			c.removes++
			if filepath.Base(r.path) != "wal.lock" && (c.removes*uint64(fnv32a(r.path)))%5 == 1 {
				return syscall.EACCES
			}
		}
	case KindRename:
		if c.cfg.WindowsSemantics && (c.openLocked(r.path) || c.openLocked(r.to)) {
			return syscall.EACCES
		}
	}
	return nil
}

func fnv32a(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s)) // hash.Hash.Write never returns an error
	return h.Sum32()
}

// ruleLocked returns the first firing rule (for its wait), its error and its
// short-write length.
func (c *Controller) ruleLocked(op Op) (wait *Rule, short int, err error) {
	var hit *Rule
	for _, r := range c.rules {
		if !r.Ops.Contains(op.Kind) || (r.Path != nil && !r.Path(op.Path)) {
			continue
		}
		r.seen++
		if hit == nil && r.seen > r.Skip && (r.Times == 0 || r.fired < r.Times) {
			r.fired++
			hit = &r.Rule
		}
	}
	if hit == nil {
		return nil, 0, nil
	}
	if op.Kind == KindWrite {
		short = hit.ShortWrite
	}
	return hit, short, hit.Err
}

// rateLocked draws the random failure of the operation's class.
func (c *Controller) rateLocked(r *req) error {
	rt := &c.cfg.Rates
	switch r.kind {
	case KindOpen:
		if r.flag&os.O_CREATE == 0 && c.draw(rt.OpenNotExist) {
			return syscall.ENOENT
		}
		return eio(c.draw(rt.Open))
	case KindWrite:
		if !r.h.wrote && c.draw(rt.FirstWrite) {
			return syscall.EIO
		}
		return eio(c.draw(rt.Write))
	case KindRead:
		return eio(c.draw(rt.Read))
	case KindSync:
		return eio(c.draw(rt.Sync))
	case KindSyncDir:
		return eio(c.draw(rt.SyncDir))
	case KindRename:
		return eio(c.draw(rt.Rename))
	case KindRemove:
		return eio(c.draw(rt.Remove))
	case KindTruncate:
		return eio(c.draw(rt.Truncate))
	}
	return nil
}

func eio(fire bool) error {
	if fire {
		return syscall.EIO
	}
	return nil
}

// quotaLocked reports whether the write r crosses the disk quota, and the
// bytes of it that fit.
func (c *Controller) quotaLocked(r *req) (fit int, full bool) {
	q := c.cfg.DiskQuota
	if q <= 0 {
		return 0, false
	}
	size := c.sizes[r.path]
	end := r.off + int64(r.n)
	if end <= size || end-size <= q-c.used {
		return 0, false
	}
	limit := size + max(q-c.used, 0) // the file may grow up to here
	return int(min(max(limit-r.off, 0), int64(r.n))), true
}

// roomFor returns ENOSPC when the quota does not let the file at path grow to end.
func (c *Controller) roomFor(path string, end int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if q := c.cfg.DiskQuota; q > 0 && end-c.sizes[path] > q-c.used {
		return &os.PathError{Op: "fallocate", Path: path, Err: syscall.ENOSPC}
	}
	return nil
}

// growLocked raises the size of path to end when it is larger.
func (c *Controller) growLocked(path string, end int64) {
	if size := c.sizes[path]; end > size {
		c.setSizeLocked(path, end)
	}
}

// shrinkLocked undoes the part of a reservation up to reservedEnd that the
// write did not transfer, when no other write grew the file since.
func (c *Controller) shrinkLocked(path string, reservedEnd, prevSize, off int64, n int) {
	target := prevSize
	if n > 0 {
		target = max(prevSize, off+int64(n))
	}
	if c.sizes[path] == reservedEnd && target < reservedEnd {
		c.setSizeLocked(path, target)
	}
}

func (c *Controller) setSizeLocked(path string, size int64) {
	c.used += size - c.sizes[path]
	c.sizes[path] = size
	c.peak = max(c.peak, c.used)
}

// endWrite completes a write's accounting after the backend transferred n
// bytes.
func (c *Controller) endWrite(h *handle, d *decision, n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.written += int64(n)
	c.shrinkLocked(h.path, d.reservedEnd, d.prevSize, d.op.Off, n)
	h.pos = d.op.Off + int64(n)
}

// endRead flips an armed bit in the n bytes p a read returned from off.
func (c *Controller) endRead(h *handle, p []byte, off int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !h.data {
		h.pos = off + int64(len(p))
	}
	if len(p) == 0 || c.flipRead[h.path] == 0 {
		return
	}
	c.flipRead[h.path]--
	i := c.rng.IntN(len(p))
	bit := uint8(c.rng.IntN(8)) //nolint:gosec // G115: IntN(8) is in [0, 8)
	p[i] ^= 1 << bit
	c.flips = append(c.flips, Flip{Path: h.path, Off: off + int64(i), Bit: bit})
}

// register records a file the backend opened with the given size.
func (c *Controller) register(path string, flag int, data bool, size, pos int64) *handle {
	h := &handle{path: path, data: data, append: flag&os.O_APPEND != 0, stack: debug.Stack(), pos: pos}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.opening--
	c.handles[h] = struct{}{}
	c.setSizeLocked(path, size)
	if flag&os.O_TRUNC != 0 || flag&(os.O_CREATE|os.O_EXCL) == os.O_CREATE|os.O_EXCL {
		delete(c.sealed, path)
	}
	return h
}

// openFailed releases the slot a failed open reserved.
func (c *Controller) openFailed() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.opening--
}

// closeHandle records a Close. A second Close is counted and forwarded by
// the caller, so the backend reports the double close.
func (c *Controller) closeHandle(h *handle) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.newOpLocked(KindClose, h.path, -1, 0)
	if !h.closed {
		h.closed = true
		delete(c.handles, h)
	}
}

// synced records a successful file Sync: page 0 of a data file is sealed.
func (c *Controller) synced(h *handle) {
	if !h.data {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sealed[h.path] = true
}

// checkPageZero records a violation when a write at off of length n touches the sealed
// page 0 of a data file outside the two blocks of its checkpoint stamps.
func (c *Controller) checkPageZero(h *handle, op Op, off int64, n int, pageSize int64) {
	if !c.cfg.CheckPageZero || !h.data || n == 0 || off >= pageSize {
		return
	}
	if off >= pagefile.HeaderBlockBytes && off+int64(n) <= pagefile.HeaderBlockBytes+2*pagefile.StampBlockBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sealed[h.path] {
		c.violateLocked(op, "write into page 0 of a data file after its first successful Sync (storage format §5.1)")
	}
}

// truncated records a successful truncate.
func (c *Controller) truncated(h *handle, size, pageSize int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setSizeLocked(h.path, size)
	if size < pageSize {
		delete(c.sealed, h.path)
	}
}

// renamed moves the bookkeeping of oldPath, and of everything below it when
// it is a directory, to newPath.
func (c *Controller) renamed(oldPath, newPath string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.sizes[newPath]; ok {
		c.setSizeLocked(newPath, 0)
		delete(c.sizes, newPath)
	}
	delete(c.sealed, newPath)
	prefix := oldPath + string(filepath.Separator)
	move := func(p string) (string, bool) {
		switch {
		case p == oldPath:
			return newPath, true
		case strings.HasPrefix(p, prefix):
			return newPath + p[len(oldPath):], true
		}
		return "", false
	}
	for _, p := range sortedKeys(c.sizes) {
		if np, ok := move(p); ok {
			size := c.sizes[p]
			delete(c.sizes, p)
			c.sizes[np] = size
		}
	}
	for _, p := range sortedKeys(c.sealed) {
		if np, ok := move(p); ok {
			delete(c.sealed, p)
			c.sealed[np] = true
		}
	}
	for h := range c.handles {
		if np, ok := move(h.path); ok {
			h.path = np
		}
	}
}

// removed drops the bookkeeping of path.
func (c *Controller) removed(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.sizes[path]; ok {
		c.setSizeLocked(path, 0)
		delete(c.sizes, path)
	}
	delete(c.sealed, path)
}

// shuffle permutes names in place with the generator, after sorting them so
// the result depends only on the set of names and the generator.
func (c *Controller) shuffle(names []string) {
	if !c.cfg.ShuffleReadDir {
		return
	}
	slices.Sort(names)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rng.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
}

// flipTarget draws the position of an after-close flip in a file of size
// bytes, refusing a file that is open through the wrappers.
func (c *Controller) flipTarget(path string, size int64) (Flip, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.openLocked(path) {
		return Flip{}, fmt.Errorf("faultfs: flip after close: %s is open", path)
	}
	if size <= 0 {
		return Flip{}, fmt.Errorf("faultfs: flip after close: %s is empty", path)
	}
	f := Flip{Path: path, Off: c.rng.Int64N(size), Bit: uint8(c.rng.IntN(8))} //nolint:gosec // G115: IntN(8) is in [0, 8)
	c.flips = append(c.flips, f)
	return f, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// extraName is the file [Config.Extras] adds, as Lucene's ExtrasFS names it.
const extraName = "extra0"

// seeked records the new position of a sequential file.
func (c *Controller) seeked(h *handle, pos int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	h.pos = pos
}

// SetDiskQuota replaces [Config.DiskQuota] for the operations that begin
// from now on (Lucene setMaxSizeInBytes); 0 removes the quota.
func (c *Controller) SetDiskQuota(bytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cfg.DiskQuota = bytes
}
