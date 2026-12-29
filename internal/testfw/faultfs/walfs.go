package faultfs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// WALBackend is the WAL filesystem seam: the method set of paged.WALFS and
// of wal.OpenFS's filesystem parameter, declared here so faultfs does not
// import graph/lpg/paged. simdisk.WALFS and [OSWALFS] implement it, and so
// does [WALFS].
type WALBackend interface {
	// OpenFile opens (or creates, per flag) the file at path.
	OpenFile(path string, flag int) (wal.WALFile, error)
	// Rename atomically moves oldPath onto newPath.
	Rename(oldPath, newPath string) error
	// Remove deletes path.
	Remove(path string) error
	// ParentDirSync fsyncs the parent directory of childPath.
	ParentDirSync(childPath string) error
	// ReadDir lists the entry names of dir.
	ReadDir(dir string) ([]string, error)
	// MkdirAll creates dir and any missing parent.
	MkdirAll(dir string) error
}

// WALFS is the fault-injecting wrapper of a [WALBackend]: the WAL seam of the
// paged engine (paged.Options.WALFS). Files it opens are wal.WALFile wrappers
// of the backend's files. The zero value is not usable.
//
// WALFS is safe for concurrent use; see the package documentation.
type WALFS struct {
	*Controller
	inner WALBackend
}

var _ WALBackend = (*WALFS)(nil)

// NewWALFS returns a WALFS over inner with its own [Controller] configured by
// cfg.
func NewWALFS(inner WALBackend, cfg Config) *WALFS { //nolint:gocritic // hugeParam: Config is copied once at construction; the signature is the task's contract
	return NewController(cfg).WALFS(inner)
}

// WALFS returns a [WALFS] over inner that shares c.
func (c *Controller) WALFS(inner WALBackend) *WALFS {
	return &WALFS{Controller: c, inner: inner}
}

// OpenFile opens path through the backend ([KindOpen]).
func (w *WALFS) OpenFile(path string, flag int) (wal.WALFile, error) {
	d := w.begin(&req{kind: KindOpen, path: path, off: -1, flag: flag})
	defer w.leave(&d)
	if d.err != nil {
		return nil, d.err
	}
	f, err := w.inner.OpenFile(path, flag)
	if err != nil {
		w.openFailed()
		return nil, err
	}
	pos, size, err := probe(f)
	if err != nil {
		w.openFailed()
		return nil, errors.Join(fmt.Errorf("faultfs: size of %s after open: %w", path, err), f.Close())
	}
	h := w.register(path, flag, false, size, pos)
	return &walFile{c: w.Controller, h: h, f: f}, nil
}

// probe returns the position and size of f, leaving the position unchanged.
func probe(f io.Seeker) (pos, size int64, err error) {
	if pos, err = f.Seek(0, io.SeekCurrent); err != nil {
		return 0, 0, err
	}
	if size, err = f.Seek(0, io.SeekEnd); err != nil {
		return 0, 0, err
	}
	if _, err = f.Seek(pos, io.SeekStart); err != nil {
		return 0, 0, err
	}
	return pos, size, nil
}

// Rename renames oldPath onto newPath through the backend ([KindRename]).
func (w *WALFS) Rename(oldPath, newPath string) error {
	d := w.begin(&req{kind: KindRename, path: oldPath, off: -1, to: newPath})
	defer w.leave(&d)
	if d.err != nil {
		return d.err
	}
	if err := w.inner.Rename(oldPath, newPath); err != nil {
		return err
	}
	w.renamed(oldPath, newPath)
	return nil
}

// Remove removes path through the backend ([KindRemove]).
func (w *WALFS) Remove(path string) error {
	d := w.begin(&req{kind: KindRemove, path: path, off: -1})
	defer w.leave(&d)
	if d.err != nil {
		return d.err
	}
	if err := w.inner.Remove(path); err != nil {
		return err
	}
	w.removed(path)
	return nil
}

// ParentDirSync fsyncs the parent directory of childPath through the
// backend ([KindSyncDir], path childPath).
func (w *WALFS) ParentDirSync(childPath string) error {
	d := w.begin(&req{kind: KindSyncDir, path: childPath, off: -1})
	defer w.leave(&d)
	if d.err != nil || d.skip {
		return d.err
	}
	return w.inner.ParentDirSync(childPath)
}

// ReadDir lists dir through the backend ([KindReadDir]), in a seeded random
// order under [Config.ShuffleReadDir].
func (w *WALFS) ReadDir(dir string) ([]string, error) {
	d := w.begin(&req{kind: KindReadDir, path: dir, off: -1})
	defer w.leave(&d)
	if d.err != nil {
		return nil, d.err
	}
	names, err := w.inner.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	w.shuffle(names)
	return names, nil
}

// MkdirAll creates dir through the backend ([KindMkdirAll]), then applies
// [Config.Extras].
func (w *WALFS) MkdirAll(dir string) error {
	d := w.begin(&req{kind: KindMkdirAll, path: dir, off: -1})
	defer w.leave(&d)
	if d.err != nil {
		return d.err
	}
	if err := w.inner.MkdirAll(dir); err != nil {
		return err
	}
	if w.cfg.Extras == nil || !w.cfg.Extras(dir) {
		return nil
	}
	f, err := w.inner.OpenFile(filepath.Join(dir, extraName), os.O_CREATE|os.O_EXCL|os.O_WRONLY)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("faultfs: extras in %s: %w", dir, err)
	}
	return f.Close()
}

// FlipAfterClose flips one bit, at a position drawn from the generator, of
// the file at path, which must not be open through the wrappers, and syncs
// it (Lucene CorruptingIndexOutput). The backend operations it performs are
// neither counted nor faulted.
func (w *WALFS) FlipAfterClose(path string) (Flip, error) {
	f, err := w.inner.OpenFile(path, os.O_RDWR)
	if err != nil {
		return Flip{}, fmt.Errorf("faultfs: flip after close: %w", err)
	}
	fl, err := w.flip(f, path)
	if cerr := f.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("faultfs: flip after close: %w", cerr)
	}
	return fl, err
}

func (w *WALFS) flip(f wal.WALFile, path string) (Flip, error) {
	_, size, err := probe(f)
	if err != nil {
		return Flip{}, fmt.Errorf("faultfs: flip after close: %w", err)
	}
	fl, err := w.flipTarget(path, size)
	if err != nil {
		return Flip{}, err
	}
	var b [1]byte
	if _, err := f.Seek(fl.Off, io.SeekStart); err != nil {
		return Flip{}, fmt.Errorf("faultfs: flip after close: %w", err)
	}
	if _, err := io.ReadFull(f, b[:]); err != nil {
		return Flip{}, fmt.Errorf("faultfs: flip after close: %w", err)
	}
	b[0] ^= 1 << fl.Bit
	if _, err := f.Seek(fl.Off, io.SeekStart); err != nil {
		return Flip{}, fmt.Errorf("faultfs: flip after close: %w", err)
	}
	if _, err := f.Write(b[:]); err != nil {
		return Flip{}, fmt.Errorf("faultfs: flip after close: %w", err)
	}
	if err := f.Sync(); err != nil {
		return Flip{}, fmt.Errorf("faultfs: flip after close: %w", err)
	}
	return fl, nil
}

// walFile wraps a backend WAL file. Its position is tracked so that each
// read and write is logged with its offset.
type walFile struct {
	c *Controller
	h *handle
	f wal.WALFile
}

func (wf *walFile) Read(b []byte) (int, error) {
	d := wf.c.begin(&req{kind: KindRead, h: wf.h, n: len(b), seqIO: true})
	defer wf.c.leave(&d)
	if d.err != nil {
		return 0, d.err
	}
	n, err := wf.f.Read(b)
	wf.c.endRead(wf.h, b[:n], d.op.Off)
	return n, err
}

func (wf *walFile) Write(b []byte) (int, error) {
	d := wf.c.begin(&req{kind: KindWrite, h: wf.h, n: len(b), seqIO: true})
	defer wf.c.leave(&d)
	if errors.Is(d.err, os.ErrClosed) && !errors.Is(d.err, ErrInjected) {
		return 0, d.err
	}
	if d.err != nil {
		n := 0
		if d.short > 0 {
			n, _ = wf.f.Write(b[:d.short]) // the injected error is the result; the transfer count is kept
		}
		wf.c.endWrite(wf.h, &d, n)
		return n, d.err
	}
	n, err := wf.f.Write(b)
	wf.c.endWrite(wf.h, &d, n)
	return n, err
}

func (wf *walFile) Seek(offset int64, whence int) (int64, error) {
	d := wf.c.begin(&req{kind: KindSeek, h: wf.h, off: -1})
	defer wf.c.leave(&d)
	if d.err != nil {
		return 0, d.err
	}
	pos, err := wf.f.Seek(offset, whence)
	if err == nil {
		wf.c.seeked(wf.h, pos)
	}
	return pos, err
}

func (wf *walFile) Sync() error {
	d := wf.c.begin(&req{kind: KindSync, h: wf.h, off: -1})
	defer wf.c.leave(&d)
	if d.err != nil || d.lie || d.skip {
		return d.err
	}
	return wf.f.Sync()
}

func (wf *walFile) Truncate(size int64) error {
	d := wf.c.begin(&req{kind: KindTruncate, h: wf.h, off: size})
	defer wf.c.leave(&d)
	if d.err != nil {
		return d.err
	}
	if err := wf.f.Truncate(size); err != nil {
		return err
	}
	wf.c.truncated(wf.h, size, 0)
	return nil
}

// Preallocate implements wal.Preallocator: the quota decides first, then the backend, when it
// can allocate. It is no operation of its own, so no rule or rate fails it.
func (wf *walFile) Preallocate(off, n int64) error {
	if err := wf.c.roomFor(wf.h.path, off+n); err != nil {
		return err
	}
	switch f := wf.f.(type) {
	case wal.Preallocator:
		return f.Preallocate(off, n)
	case *os.File:
		return wal.PreallocateFile(f, off, n)
	}
	return errors.ErrUnsupported
}

func (wf *walFile) Close() error {
	wf.c.closeHandle(wf.h)
	return wf.f.Close()
}

// Identity implements wal.IdentityFS over a backend that does.
func (w *WALFS) Identity(path string) (wal.FileIdentity, uint64, error) {
	if ids, ok := w.inner.(wal.IdentityFS); ok {
		return ids.Identity(path)
	}
	return wal.FileIdentity{}, 0, errors.ErrUnsupported
}

// SetModTime implements wal.IdentityFS over a backend that does.
func (w *WALFS) SetModTime(path string, t time.Time) error {
	if ids, ok := w.inner.(wal.IdentityFS); ok {
		return ids.SetModTime(path, t)
	}
	return errors.ErrUnsupported
}

// OSWALFS is the [WALBackend] over the operating system, with the
// permissions of store/wal's own backend: files 0600, directories 0700.
// It exists because store/wal's OS backend is unexported. It is stateless
// and safe for concurrent use.
type OSWALFS struct{ wal.OSIdentity }

var _ WALBackend = OSWALFS{}

// OpenFile opens path with flag at mode 0600.
func (OSWALFS) OpenFile(path string, flag int) (wal.WALFile, error) {
	f, err := os.OpenFile(path, flag, 0o600) //nolint:gosec // G304: a test backend; the WAL path is chosen by the store under test, as in store/wal's own OS backend
	if err != nil {
		return nil, err
	}
	return f, nil
}

// Rename atomically moves oldPath onto newPath.
func (OSWALFS) Rename(oldPath, newPath string) error { return os.Rename(oldPath, newPath) }

// Remove deletes path.
func (OSWALFS) Remove(path string) error { return os.Remove(path) }

// ParentDirSync fsyncs the parent directory of childPath.
func (OSWALFS) ParentDirSync(childPath string) error {
	d, err := os.Open(filepath.Dir(childPath))
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		return errors.Join(err, d.Close())
	}
	return d.Close()
}

// ReadDir lists the entry names of dir, sorted.
func (OSWALFS) ReadDir(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(ents))
	for i, e := range ents {
		names[i] = e.Name()
	}
	return names, nil
}

// MkdirAll creates dir and any missing parent with mode 0700.
func (OSWALFS) MkdirAll(dir string) error { return os.MkdirAll(dir, 0o700) }
