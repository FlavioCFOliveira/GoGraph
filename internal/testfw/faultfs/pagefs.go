package faultfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// PageFS is the fault-injecting wrapper of a pagefile.FS: the data-file seam
// of the paged engine (paged.Options.FS). Files it opens are wrappers of the
// backend's files with the same contract. The zero value is not usable.
//
// PageFS is safe for concurrent use; see the package documentation.
type PageFS struct {
	*Controller
	inner pagefile.FS
}

var _ pagefile.FS = (*PageFS)(nil)

// NewPageFS returns a PageFS over inner with its own [Controller] configured
// by cfg.
func NewPageFS(inner pagefile.FS, cfg Config) *PageFS { //nolint:gocritic // hugeParam: Config is copied once at construction; the signature is the task's contract
	return NewController(cfg).PageFS(inner)
}

// PageFS returns a [PageFS] over inner that shares c.
func (c *Controller) PageFS(inner pagefile.FS) *PageFS {
	return &PageFS{Controller: c, inner: inner}
}

// OpenFile opens path through the backend ([KindOpen]).
func (p *PageFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	d := p.begin(&req{kind: KindOpen, path: path, off: -1, flag: flag})
	defer p.leave(&d)
	if d.err != nil {
		return nil, d.err
	}
	f, err := p.inner.OpenFile(path, flag, mode)
	if err != nil {
		p.openFailed()
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		p.openFailed()
		return nil, errors.Join(fmt.Errorf("faultfs: stat %s after open: %w", path, err), f.Close())
	}
	h := p.register(path, flag, true, fi.Size(), 0)
	return &pageFile{c: p.Controller, h: h, f: f}, nil
}

// Remove removes path through the backend ([KindRemove]).
func (p *PageFS) Remove(path string) error {
	d := p.begin(&req{kind: KindRemove, path: path, off: -1})
	defer p.leave(&d)
	if d.err != nil {
		return d.err
	}
	if err := p.inner.Remove(path); err != nil {
		return err
	}
	p.removed(path)
	return nil
}

// Rename renames oldPath onto newPath through the backend ([KindRename]).
func (p *PageFS) Rename(oldPath, newPath string) error {
	d := p.begin(&req{kind: KindRename, path: oldPath, off: -1, to: newPath})
	defer p.leave(&d)
	if d.err != nil {
		return d.err
	}
	if err := p.inner.Rename(oldPath, newPath); err != nil {
		return err
	}
	p.renamed(oldPath, newPath)
	return nil
}

// SyncDir fsyncs dir through the backend ([KindSyncDir]).
func (p *PageFS) SyncDir(dir string) error {
	d := p.begin(&req{kind: KindSyncDir, path: dir, off: -1})
	defer p.leave(&d)
	if d.err != nil || d.skip {
		return d.err
	}
	return p.inner.SyncDir(dir)
}

// MkdirAll creates dir through the backend ([KindMkdirAll]), then applies
// [Config.Extras].
func (p *PageFS) MkdirAll(dir string) error {
	d := p.begin(&req{kind: KindMkdirAll, path: dir, off: -1})
	defer p.leave(&d)
	if d.err != nil {
		return d.err
	}
	if err := p.inner.MkdirAll(dir); err != nil {
		return err
	}
	if p.cfg.Extras == nil || !p.cfg.Extras(dir) {
		return nil
	}
	f, err := p.inner.OpenFile(filepath.Join(dir, extraName), os.O_CREATE|os.O_EXCL|os.O_WRONLY, pagefile.Buffered)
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
func (p *PageFS) FlipAfterClose(path string) (Flip, error) {
	f, err := p.inner.OpenFile(path, os.O_RDWR, pagefile.Buffered)
	if err != nil {
		return Flip{}, fmt.Errorf("faultfs: flip after close: %w", err)
	}
	fl, err := p.flip(f, path)
	if cerr := f.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("faultfs: flip after close: %w", cerr)
	}
	return fl, err
}

func (p *PageFS) flip(f pagefile.File, path string) (Flip, error) {
	fi, err := f.Stat()
	if err != nil {
		return Flip{}, fmt.Errorf("faultfs: flip after close: %w", err)
	}
	fl, err := p.flipTarget(path, fi.Size())
	if err != nil {
		return Flip{}, err
	}
	var b [1]byte
	if _, err := f.ReadAt(b[:], fl.Off); err != nil {
		return Flip{}, fmt.Errorf("faultfs: flip after close: %w", err)
	}
	b[0] ^= 1 << fl.Bit
	if _, err := f.WriteAt(b[:], fl.Off); err != nil {
		return Flip{}, fmt.Errorf("faultfs: flip after close: %w", err)
	}
	if err := f.Sync(); err != nil {
		return Flip{}, fmt.Errorf("faultfs: flip after close: %w", err)
	}
	return fl, nil
}

// pageFile wraps a backend data file.
type pageFile struct {
	c *Controller
	h *handle
	f pagefile.File
}

func (pf *pageFile) ReadAt(b []byte, off int64) (int, error) {
	d := pf.c.begin(&req{kind: KindRead, h: pf.h, off: off, n: len(b)})
	defer pf.c.leave(&d)
	if d.err != nil {
		return 0, d.err
	}
	n, err := pf.f.ReadAt(b, off)
	pf.c.endRead(pf.h, b[:n], off)
	return n, err
}

func (pf *pageFile) WriteAt(b []byte, off int64) (int, error) {
	d := pf.c.begin(&req{kind: KindWrite, h: pf.h, off: off, n: len(b)})
	defer pf.c.leave(&d)
	if errors.Is(d.err, os.ErrClosed) && !errors.Is(d.err, ErrInjected) {
		return 0, d.err
	}
	pf.c.checkPageZero(pf.h, d.op, off, len(b), pagefile.PageSize)
	if d.err != nil {
		n := 0
		if d.short > 0 {
			n, _ = pf.f.WriteAt(b[:d.short], off) // the injected error is the result; the transfer count is kept
		}
		pf.c.endWrite(pf.h, &d, n)
		return n, d.err
	}
	n, err := pf.f.WriteAt(b, off)
	pf.c.endWrite(pf.h, &d, n)
	return n, err
}

func (pf *pageFile) Sync() error {
	d := pf.c.begin(&req{kind: KindSync, h: pf.h, off: -1})
	defer pf.c.leave(&d)
	if d.err != nil {
		return d.err
	}
	if !d.lie && !d.skip {
		if err := pf.f.Sync(); err != nil {
			return err
		}
	}
	pf.c.synced(pf.h)
	return nil
}

func (pf *pageFile) Truncate(size int64) error {
	d := pf.c.begin(&req{kind: KindTruncate, h: pf.h, off: size})
	defer pf.c.leave(&d)
	if d.err != nil {
		return d.err
	}
	if err := pf.f.Truncate(size); err != nil {
		return err
	}
	pf.c.truncated(pf.h, size, pagefile.PageSize)
	return nil
}

func (pf *pageFile) Stat() (fs.FileInfo, error) {
	d := pf.c.begin(&req{kind: KindStat, h: pf.h, off: -1})
	defer pf.c.leave(&d)
	if d.err != nil {
		return nil, d.err
	}
	return pf.f.Stat()
}

func (pf *pageFile) Close() error {
	pf.c.closeHandle(pf.h)
	return pf.f.Close()
}
