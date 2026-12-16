// errorfs.go — a rule-driven, path-based fault-injecting filesystem.
//
// Adapted from Pebble's vfs/errorfs (errorfs.go, dsl.go: operation kinds,
// operation-kind sets, injection at the N-th matching operation) and
// vfs/disk_health.go (a ticker goroutine that watches in-flight operations and
// reports the ones exceeding a slowness threshold), read at
// github.com/cockroachdb/pebble commit dc2b384cab52e5d25542e21918be8da7f8827b02.
// The structure was re-implemented for GoGraph; no Pebble source line is
// reproduced verbatim. Pebble's licence notice is kept here as its BSD-3-Clause
// licence requires for derived work:
//
//	Copyright (c) 2011 The LevelDB-Go Authors. All rights reserved.
//
//	Redistribution and use in source and binary forms, with or without
//	modification, are permitted provided that the following conditions are
//	met:
//
//	   * Redistributions of source code must retain the above copyright
//	notice, this list of conditions and the following disclaimer.
//	   * Redistributions in binary form must reproduce the above
//	copyright notice, this list of conditions and the following disclaimer
//	in the documentation and/or other materials provided with the
//	distribution.
//	   * Neither the name of Google Inc. nor the names of its
//	contributors may be used to endorse or promote products derived from
//	this software without specific prior written permission.
//
//	THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS
//	"AS IS" AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT
//	LIMITED TO, THE IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR
//	A PARTICULAR PURPOSE ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT
//	OWNER OR CONTRIBUTORS BE LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL,
//	SPECIAL, EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT
//	LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE,
//	DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY
//	THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT
//	(INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
//	OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.

package testfs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"sync"
	"syscall"
	"time"
)

// OpKind names one filesystem operation an [FS] can inject a fault into.
type OpKind uint8

// The operations an [FS] observes. A [Rule] selects a set of them with [Ops].
const (
	// OpCreate is [FS.OpenFile] with os.O_CREATE in its flags.
	OpCreate OpKind = iota
	// OpOpen is [FS.OpenFile] without os.O_CREATE.
	OpOpen
	// OpWrite is a Write on a file the FS opened.
	OpWrite
	// OpSync is a Sync (fsync) on a file the FS opened.
	OpSync
	// OpTruncate is a Truncate on a file the FS opened.
	OpTruncate
	// OpRename is [FS.Rename]; its path is the source path.
	OpRename
	// OpRemove is [FS.Remove].
	OpRemove
	// OpDirSync is [FS.ParentDirSync], whose path is the child path whose
	// parent directory is fsynced, or [FS.DirSync], whose path is the
	// directory itself.
	OpDirSync
	// OpReadDir is [FS.ReadDir].
	OpReadDir
	// OpMkdirAll is [FS.MkdirAll].
	OpMkdirAll

	numOpKinds
)

var opKindNames = [numOpKinds]string{
	"create", "open", "write", "sync", "truncate", "rename", "remove", "dirsync", "readdir", "mkdirall",
}

// String returns the operation's lower-case name.
func (k OpKind) String() string {
	if k < numOpKinds {
		return opKindNames[k]
	}
	return fmt.Sprintf("OpKind(%d)", uint8(k))
}

// OpKinds is a set of [OpKind] values.
type OpKinds uint16

// Ops returns the set holding kinds.
func Ops(kinds ...OpKind) OpKinds {
	var s OpKinds
	for _, k := range kinds {
		s |= 1 << k
	}
	return s
}

// Contains reports whether k is in the set.
func (s OpKinds) Contains(k OpKind) bool { return s&(1<<k) != 0 }

// Op is one operation as an [FS] observed it.
type Op struct {
	Kind OpKind
	Path string
}

// String renders the operation as "kind path".
func (o Op) String() string { return o.Kind.String() + " " + o.Path }

// ErrInjected is the conventional error a [Rule] returns. It wraps
// [syscall.EIO], so callers that classify I/O failures by errno treat it as a
// real device error.
var ErrInjected = fmt.Errorf("testfs: injected I/O error: %w", syscall.EIO)

// ErrStalled is the class of every [*StallError].
var ErrStalled = errors.New("testfs: filesystem operation stalled")

// StallError reports an operation that ran longer than the [FS]'s stall
// threshold. The FS returns it in place of the operation's own result, so a
// caller observes a stalled operation as a failed one. It satisfies
// errors.Is(err, [ErrStalled]) and unwraps to the operation's own error, which
// is nil when the stalled operation eventually succeeded.
type StallError struct {
	Op       Op
	Duration time.Duration
	// Err is the operation's own result.
	Err error
}

// Error implements error.
func (e *StallError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("testfs: %s stalled for %s: %v", e.Op, e.Duration, e.Err)
	}
	return fmt.Sprintf("testfs: %s stalled for %s", e.Op, e.Duration)
}

// Is makes errors.Is(err, ErrStalled) true.
func (e *StallError) Is(target error) bool { return target == ErrStalled }

// Unwrap returns the operation's own result.
func (e *StallError) Unwrap() error { return e.Err }

// Rule describes one deterministic fault. An operation matches the rule when
// its kind is in Ops and Path is nil or returns true for its path. The rule
// lets the first Skip matching operations through and fires on the next Times
// matching operations (every one after Skip when Times is 0).
//
// A firing rule first sleeps Delay, then, when Block is non-nil, waits until
// Block is closed. Then, when Err is non-nil, the operation fails with Err
// without running — except a write with ShortWrite > 0, which writes the first
// ShortWrite bytes and then fails. When Err is nil the operation runs normally
// after the wait: a pure latency fault.
//
// Block makes a stall deterministic: a test that closes it from
// [FSOptions.OnStall] releases the operation only after the monitor has
// reported it, so the ordering is enforced rather than timed.
type Rule struct {
	Path       func(path string) bool
	Err        error
	Block      <-chan struct{}
	Delay      time.Duration
	Skip       int
	Times      int
	ShortWrite int
	Ops        OpKinds
}

// PathIs returns a [Rule.Path] matcher for exactly p, compared after
// [filepath.Clean].
func PathIs(p string) func(string) bool {
	p = filepath.Clean(p)
	return func(s string) bool { return filepath.Clean(s) == p }
}

// PathBase returns a [Rule.Path] matcher of the final path element against the
// [filepath.Match] pattern glob.
func PathBase(glob string) func(string) bool {
	return func(s string) bool {
		ok, err := filepath.Match(glob, filepath.Base(s))
		return err == nil && ok
	}
}

// FSOptions configures [NewFS].
type FSOptions struct {
	// OnStall, when non-nil, is called by the monitor goroutine, at most once
	// per operation, while an operation is still in flight past the stall
	// threshold it started under. It must not call back into the FS.
	OnStall func(Op, time.Duration)
	// StallThreshold, when positive, is the initial stall threshold: an
	// operation that starts while the threshold is positive and runs longer
	// than it fails with a [*StallError]. [FS.SetStallThreshold] changes it.
	StallThreshold time.Duration
}

// FS is an os-backed, path-based filesystem whose operations can be failed,
// shortened or delayed by [Rule]s, deterministically: rules are evaluated
// under one mutex in the order the operations arrive, so a single-goroutine
// caller sees the same fault at the same operation on every run.
//
// Its method set mirrors the path-based surface store/wal writes through
// (OpenFile, Rename, Remove, ParentDirSync, ReadDir, MkdirAll); files it opens
// are [*FSFile].
//
// Concurrency: safe for concurrent use. Rule matching serialises on an
// internal mutex; the operations themselves run outside it.
type FS struct {
	opts     FSOptions
	rules    []*ruleState
	injected []Op
	inflight map[uint64]*inflightOp
	stop     chan struct{}
	done     chan struct{}
	nextID   uint64
	// threshold is the current stall threshold and stallKinds the kinds it
	// applies to (0: every kind); both guarded by mu.
	threshold  time.Duration
	stallKinds OpKinds
	mu         sync.Mutex
	closed     bool
}

type ruleState struct {
	Rule
	seen  int
	fired int
}

type inflightOp struct {
	start time.Time
	op    Op
	// threshold is the stall threshold in force when the operation started.
	threshold time.Duration
	reported  bool
}

// NewFS returns an FS armed with rules. With a positive
// [FSOptions.StallThreshold] or a non-nil [FSOptions.OnStall] it starts one
// monitor goroutine, which [FS.Close] stops.
func NewFS(opts FSOptions, rules ...Rule) *FS {
	fs := &FS{opts: opts, inflight: make(map[uint64]*inflightOp), threshold: max(opts.StallThreshold, 0)}
	for _, r := range rules {
		fs.Arm(r)
	}
	if opts.StallThreshold > 0 || opts.OnStall != nil {
		fs.stop, fs.done = make(chan struct{}), make(chan struct{})
		go pprof.Do(context.Background(), pprof.Labels("gograph", "testfs-stall-monitor"), func(context.Context) {
			fs.monitor()
		})
	}
	return fs
}

// SetStallThreshold sets the stall threshold for operations that start after
// the call and whose kind is in kinds (every kind when kinds is 0); 0 disables
// stall detection. It takes effect only on an FS whose monitor runs (see
// [NewFS]); operations already in flight keep the threshold they started
// under. Arming detection only after a test's setup, and only for the kinds
// under test, keeps an ordinary slow operation from being reported as a stall.
func (fs *FS) SetStallThreshold(d time.Duration, kinds OpKinds) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.threshold, fs.stallKinds = max(d, 0), kinds
}

// Arm adds r after the rules already armed. Its Skip counts only operations
// that arrive after the call.
func (fs *FS) Arm(r Rule) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.rules = append(fs.rules, &ruleState{Rule: r})
}

// Disarm removes every rule; operations then pass through.
func (fs *FS) Disarm() {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.rules = nil
}

// Injected returns the operations a rule fired on, in order.
func (fs *FS) Injected() []Op {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return slices.Clone(fs.injected)
}

// Close stops the stall monitor, if one runs, and waits for it to exit. It
// does not close files the FS opened. Close is idempotent.
func (fs *FS) Close() error {
	fs.mu.Lock()
	if fs.closed {
		fs.mu.Unlock()
		return nil
	}
	fs.closed = true
	fs.mu.Unlock()
	if fs.stop != nil {
		close(fs.stop)
		<-fs.done
	}
	return nil
}

// monitor reports in-flight operations older than the stall threshold, once
// each, until Close.
func (fs *FS) monitor() {
	defer close(fs.done)
	t := time.NewTimer(fs.tick())
	defer t.Stop()
	for {
		select {
		case <-fs.stop:
			return
		case now := <-t.C:
			fs.reportStalls(now)
			t.Reset(fs.tick())
		}
	}
}

// tick is the monitor's polling interval: a quarter of the threshold, within
// [1ms, 50ms].
func (fs *FS) tick() time.Duration {
	fs.mu.Lock()
	th := fs.threshold
	fs.mu.Unlock()
	if th <= 0 {
		return 50 * time.Millisecond
	}
	return min(max(th/4, time.Millisecond), 50*time.Millisecond)
}

func (fs *FS) reportStalls(now time.Time) {
	type stalled struct {
		op Op
		d  time.Duration
	}
	var due []stalled
	fs.mu.Lock()
	for _, in := range fs.inflight {
		if d := now.Sub(in.start); !in.reported && d > in.threshold {
			in.reported = true
			due = append(due, stalled{in.op, d})
		}
	}
	fs.mu.Unlock()
	if fs.opts.OnStall != nil {
		for _, s := range due {
			fs.opts.OnStall(s.op, s.d)
		}
	}
}

// begin evaluates the rules for op, registers it as in flight, and returns the
// firing rule (nil for none) with the operation's id.
func (fs *FS) begin(op Op) (*Rule, uint64) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	var hit *Rule
	for _, r := range fs.rules {
		if !r.Ops.Contains(op.Kind) || (r.Path != nil && !r.Path(op.Path)) {
			continue
		}
		r.seen++
		if hit == nil && r.seen > r.Skip && (r.Times == 0 || r.fired < r.Times) {
			r.fired++
			hit = &r.Rule
			fs.injected = append(fs.injected, op)
		}
	}
	fs.nextID++
	if fs.threshold > 0 && (fs.stallKinds == 0 || fs.stallKinds.Contains(op.Kind)) {
		fs.inflight[fs.nextID] = &inflightOp{start: time.Now(), op: op, threshold: fs.threshold}
	}
	return hit, fs.nextID
}

// end unregisters the operation and converts an over-threshold duration into
// a [*StallError].
func (fs *FS) end(id uint64, op Op, err error) error {
	fs.mu.Lock()
	in, ok := fs.inflight[id]
	delete(fs.inflight, id)
	fs.mu.Unlock()
	if !ok {
		return err
	}
	if d := time.Since(in.start); d > in.threshold {
		return &StallError{Op: op, Duration: d, Err: err}
	}
	return err
}

// wait applies a firing rule's Delay, then its Block; a nil rule waits for
// nothing.
func (r *Rule) wait() {
	if r == nil {
		return
	}
	if r.Delay > 0 {
		time.Sleep(r.Delay)
	}
	if r.Block != nil {
		<-r.Block
	}
}

// do runs one path-level operation through the rules.
func (fs *FS) do(op Op, fn func() error) error {
	r, id := fs.begin(op)
	r.wait()
	var err error
	if r != nil && r.Err != nil {
		err = r.Err
	} else {
		err = fn()
	}
	return fs.end(id, op, err)
}

// OpenFile opens path with flag at mode 0o600. It is [OpCreate] when flag
// holds os.O_CREATE and [OpOpen] otherwise.
func (fs *FS) OpenFile(path string, flag int) (*FSFile, error) {
	kind := OpOpen
	if flag&os.O_CREATE != 0 {
		kind = OpCreate
	}
	var f *os.File
	err := fs.do(Op{Kind: kind, Path: path}, func() error {
		var oerr error
		f, oerr = os.OpenFile(path, flag, 0o600) //nolint:gosec // G304: caller-supplied test path
		return oerr
	})
	if err != nil {
		if f != nil {
			_ = f.Close() // the operation succeeded but stalled; the caller sees the failure only
		}
		return nil, err
	}
	return &FSFile{f: f, fs: fs, path: path}, nil
}

// Rename moves oldPath onto newPath ([OpRename], matched on oldPath).
func (fs *FS) Rename(oldPath, newPath string) error {
	return fs.do(Op{Kind: OpRename, Path: oldPath}, func() error { return os.Rename(oldPath, newPath) })
}

// Remove deletes path ([OpRemove]).
func (fs *FS) Remove(path string) error {
	return fs.do(Op{Kind: OpRemove, Path: path}, func() error { return os.Remove(path) })
}

// ParentDirSync fsyncs the directory holding childPath ([OpDirSync], matched
// on childPath).
func (fs *FS) ParentDirSync(childPath string) error {
	return fs.do(Op{Kind: OpDirSync, Path: childPath}, func() error {
		d, err := os.Open(filepath.Dir(childPath))
		if err != nil {
			return err
		}
		syncErr := d.Sync()
		closeErr := d.Close()
		if syncErr != nil {
			return syncErr
		}
		return closeErr
	})
}

// DirSync fsyncs the directory dir itself ([OpDirSync], matched on dir). It
// is the directory-level form the store/pagefile seam uses.
func (fs *FS) DirSync(dir string) error {
	return fs.do(Op{Kind: OpDirSync, Path: dir}, func() error {
		d, err := os.Open(dir) //nolint:gosec // G304: caller-supplied test path
		if err != nil {
			return err
		}
		syncErr := d.Sync()
		closeErr := d.Close()
		if syncErr != nil {
			return syncErr
		}
		return closeErr
	})
}

// ReadDir lists the entry names of dir, sorted ([OpReadDir]).
func (fs *FS) ReadDir(dir string) ([]string, error) {
	var names []string
	err := fs.do(Op{Kind: OpReadDir, Path: dir}, func() error {
		ents, rerr := os.ReadDir(dir)
		if rerr != nil {
			return rerr
		}
		names = make([]string, len(ents))
		for i, e := range ents {
			names[i] = e.Name()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return names, nil
}

// MkdirAll creates dir and its missing parents at mode 0o700 ([OpMkdirAll]).
func (fs *FS) MkdirAll(dir string) error {
	return fs.do(Op{Kind: OpMkdirAll, Path: dir}, func() error { return os.MkdirAll(dir, 0o700) })
}

// FSFile is a file opened by an [FS]: its Write, WriteAt, Sync and Truncate
// run through the FS's rules; Read, ReadAt, Seek, Stat and Close pass through.
//
// It implements [File] and store/pagefile.File. Concurrency: each call
// delegates to the underlying *os.File, which serialises its own operations
// (ReadAt and WriteAt are positional and may run concurrently); rule
// evaluation serialises on the owning FS.
type FSFile struct {
	f    *os.File
	fs   *FS
	path string
}

var _ File = (*FSFile)(nil)

// Write writes p ([OpWrite]). A firing rule with ShortWrite > 0 writes only
// the first ShortWrite bytes of p before returning its error.
func (ff *FSFile) Write(p []byte) (int, error) {
	op := Op{Kind: OpWrite, Path: ff.path}
	r, id := ff.fs.begin(op)
	r.wait()
	var (
		n   int
		err error
	)
	switch {
	case r == nil || r.Err == nil:
		n, err = ff.f.Write(p)
	case r.ShortWrite > 0:
		n, err = ff.f.Write(p[:min(r.ShortWrite, len(p))])
		if err == nil {
			err = r.Err
		}
	default:
		err = r.Err
	}
	return n, ff.fs.end(id, op, err)
}

// WriteAt writes p at offset off ([OpWrite]). A firing rule with
// ShortWrite > 0 writes only the first ShortWrite bytes of p before returning
// its error, modelling a torn page write.
func (ff *FSFile) WriteAt(p []byte, off int64) (int, error) {
	op := Op{Kind: OpWrite, Path: ff.path}
	r, id := ff.fs.begin(op)
	r.wait()
	var (
		n   int
		err error
	)
	switch {
	case r == nil || r.Err == nil:
		n, err = ff.f.WriteAt(p, off)
	case r.ShortWrite > 0:
		n, err = ff.f.WriteAt(p[:min(r.ShortWrite, len(p))], off)
		if err == nil {
			err = r.Err
		}
	default:
		err = r.Err
	}
	return n, ff.fs.end(id, op, err)
}

// ReadAt reads len(p) bytes at offset off; it is not subject to rules.
func (ff *FSFile) ReadAt(p []byte, off int64) (int, error) { return ff.f.ReadAt(p, off) }

// Stat returns the file's metadata; it is not subject to rules.
func (ff *FSFile) Stat() (os.FileInfo, error) { return ff.f.Stat() }

// Sync fsyncs the file ([OpSync]). An injected failure does not discard any
// written byte; see [FaultFile] for the fsyncgate discard model.
func (ff *FSFile) Sync() error {
	return ff.fs.do(Op{Kind: OpSync, Path: ff.path}, ff.f.Sync)
}

// Truncate resizes the file ([OpTruncate]).
func (ff *FSFile) Truncate(size int64) error {
	return ff.fs.do(Op{Kind: OpTruncate, Path: ff.path}, func() error { return ff.f.Truncate(size) })
}

// Read reads from the file; it is not subject to rules.
func (ff *FSFile) Read(p []byte) (int, error) { return ff.f.Read(p) }

// Seek sets the file offset; it is not subject to rules.
func (ff *FSFile) Seek(offset int64, whence int) (int64, error) { return ff.f.Seek(offset, whence) }

// Close closes the file; it is not subject to rules.
func (ff *FSFile) Close() error { return ff.f.Close() }
