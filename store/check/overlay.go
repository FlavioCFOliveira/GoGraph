package check

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// overlay is a file system in memory over the files of another one, which it only reads. A
// recovery that runs on it changes nothing on disk. It keeps the blocks that are written, so it
// needs memory in proportion to what the recovery changes, up to its bound: a write beyond that
// fails with ErrMemory.
//
// It is safe for concurrent use.
type overlay struct {
	base pagefile.FS
	dirs pagefile.DirFS // base

	mu    sync.Mutex
	files map[string]*overlayFile // every file that was opened or made, by clean path
	made  map[string]bool         // directories
	gone  map[string]bool         // removed paths of base, with everything under them

	limit int64
	left  atomic.Int64 // bytes that may still be kept
	full  atomic.Bool  // a write was refused with ErrMemory
}

// overlayBlock is the unit of what the overlay keeps.
const overlayBlock = pagefile.PageSize

// overlayFile is one file.
type overlayFile struct {
	o      *overlay
	mu     sync.RWMutex
	name   string
	base   pagefile.File // nil for a new file
	from   int64         // bytes of base that count: a truncation lowers it
	size   int64
	blocks map[int64]*[overlayBlock]byte
}

// newOverlay returns an overlay of base that keeps at most limit bytes.
func newOverlay(base pagefile.FS, limit int64) (*overlay, error) {
	dirs, ok := base.(pagefile.DirFS)
	if !ok {
		return nil, errors.New("the file system of the store cannot list a directory (pagefile.DirFS)")
	}
	o := &overlay{base: base, dirs: dirs, files: map[string]*overlayFile{}, made: map[string]bool{}, gone: map[string]bool{}}
	o.limit = limit
	o.left.Store(limit)
	return o, nil
}

// close closes the files of the base.
func (o *overlay) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, f := range o.files {
		if f.base != nil {
			_ = f.base.Close() // read only
		}
	}
}

// removed reports whether the base's path p has been removed. The caller holds o.mu.
func (o *overlay) removed(p string) bool {
	for {
		if o.gone[p] {
			return true
		}
		up := filepath.Dir(p)
		if up == p {
			return false
		}
		p = up
	}
}

// open returns the file at path, which flag may create or empty.
func (o *overlay) open(path string, flag int) (*overlayFile, error) {
	path = filepath.Clean(path)
	o.mu.Lock()
	defer o.mu.Unlock()
	f := o.files[path]
	if f == nil && !o.removed(path) {
		b, err := o.base.OpenFile(path, os.O_RDONLY, pagefile.Buffered)
		switch {
		case err == nil:
			fi, err := b.Stat()
			if err != nil {
				return nil, errors.Join(err, b.Close())
			}
			f = &overlayFile{o: o, name: filepath.Base(path), base: b, from: fi.Size(), size: fi.Size()}
			o.files[path] = f
		case !errors.Is(err, fs.ErrNotExist):
			return nil, err
		}
	}
	switch {
	case f != nil && flag&os.O_CREATE != 0 && flag&os.O_EXCL != 0:
		return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrExist}
	case f == nil && flag&os.O_CREATE == 0:
		return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
	case f == nil:
		f = &overlayFile{o: o, name: filepath.Base(path)}
		o.files[path] = f
	}
	if flag&os.O_TRUNC != 0 {
		_ = f.truncate(0) // to a valid size: it cannot fail
	}
	return f, nil
}

// OpenFile implements pagefile.FS.
func (o *overlay) OpenFile(path string, flag int, _ pagefile.IOMode) (pagefile.File, error) {
	f, err := o.open(path, flag)
	if err != nil {
		return nil, err
	}
	return &overlayHandle{f: f}, nil
}

// Remove implements pagefile.FS and paged.WALFS.
func (o *overlay) Remove(path string) error {
	names, err := o.ReadDir(path)
	switch {
	case err == nil && len(names) > 0:
		return &fs.PathError{Op: "remove", Path: path, Err: errors.New("directory not empty")}
	case err != nil:
		if _, err := o.open(path, os.O_RDONLY); err != nil {
			return err
		}
	}
	return o.RemoveAll(path)
}

// RemoveAll implements pagefile.DirFS. Whoever has a removed file open keeps it.
func (o *overlay) RemoveAll(path string) error {
	path = filepath.Clean(path)
	under := path + string(filepath.Separator)
	o.mu.Lock()
	defer o.mu.Unlock()
	for p, f := range o.files {
		if p == path || strings.HasPrefix(p, under) {
			if f.base != nil {
				o.files["\x00"+p] = f // close closes it
			}
			delete(o.files, p)
		}
	}
	for p := range o.made {
		if p == path || strings.HasPrefix(p, under) {
			delete(o.made, p)
		}
	}
	o.gone[path] = true
	return nil
}

// Rename implements pagefile.FS and paged.WALFS, for a file: an open renames no directory.
func (o *overlay) Rename(oldPath, newPath string) error {
	f, err := o.open(oldPath, os.O_RDONLY)
	if err != nil {
		return err
	}
	if err := errors.Join(o.RemoveAll(newPath), o.RemoveAll(oldPath)); err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	f.name = filepath.Base(newPath)
	o.files[filepath.Clean(newPath)] = f
	return nil
}

// SyncDir implements pagefile.FS: nothing here outlives the process.
func (o *overlay) SyncDir(string) error { return nil }

// ParentDirSync implements paged.WALFS.
func (o *overlay) ParentDirSync(string) error { return nil }

// MkdirAll implements pagefile.FS and paged.WALFS.
func (o *overlay) MkdirAll(dir string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	for p := filepath.Clean(dir); !o.made[p]; p = filepath.Dir(p) { // the parents too, up to the root
		o.made[p] = true
	}
	return nil
}

// ReadDir implements pagefile.DirFS and paged.WALFS.
func (o *overlay) ReadDir(dir string) ([]string, error) {
	dir = filepath.Clean(dir)
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.files[dir] != nil {
		return nil, &fs.PathError{Op: "readdir", Path: dir, Err: syscall.ENOTDIR}
	}
	var names []string
	found := o.made[dir]
	if !o.removed(dir) {
		base, err := o.dirs.ReadDir(dir)
		if err != nil && (!errors.Is(err, fs.ErrNotExist) || !found) {
			return nil, err
		}
		found = true
		for _, n := range base {
			if !o.gone[filepath.Join(dir, n)] {
				names = append(names, n)
			}
		}
	}
	for p := range o.files {
		if filepath.Dir(p) == dir {
			names, found = append(names, filepath.Base(p)), true
		}
	}
	for p := range o.made {
		if filepath.Dir(p) == dir && p != dir {
			names, found = append(names, filepath.Base(p)), true
		}
	}
	if !found {
		return nil, &fs.PathError{Op: "readdir", Path: dir, Err: fs.ErrNotExist}
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// readAt reads as io.ReaderAt does.
func (f *overlayFile) readAt(b []byte, off int64) (int, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if off < 0 {
		return 0, &fs.PathError{Op: "read", Path: f.name, Err: fs.ErrInvalid}
	}
	n := int(min(max(f.size-off, 0), int64(len(b))))
	for done := 0; done < n; {
		at := off + int64(done)
		in := at % overlayBlock
		part := b[done:min(n, done+int(overlayBlock-in))]
		if blk := f.blocks[at/overlayBlock]; blk != nil {
			copy(part, blk[in:])
		} else if err := f.readBase(part, at); err != nil {
			return done, err
		}
		done += len(part)
	}
	if n < len(b) {
		return n, io.EOF
	}
	return n, nil
}

// readBase reads the bytes of the base at off, and zeros beyond them. The caller holds f.mu.
func (f *overlayFile) readBase(b []byte, off int64) error {
	n := 0
	if f.base != nil && off < f.from {
		want := b[:min(int64(len(b)), f.from-off)]
		got, err := f.base.ReadAt(want, off)
		if err != nil && (!errors.Is(err, io.EOF) || got < len(want)) {
			return err
		}
		n = got
	}
	clear(b[n:])
	return nil
}

// writeAt writes as io.WriterAt does.
func (f *overlayFile) writeAt(b []byte, off int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.write(b, off)
}

// write is writeAt for a caller that holds f.mu.
func (f *overlayFile) write(b []byte, off int64) (int, error) {
	if off < 0 {
		return 0, &fs.PathError{Op: "write", Path: f.name, Err: fs.ErrInvalid}
	}
	for done := 0; done < len(b); {
		at := off + int64(done)
		no, in := at/overlayBlock, at%overlayBlock
		blk := f.blocks[no]
		if blk == nil {
			if f.o.left.Add(-overlayBlock) < 0 {
				f.o.left.Add(overlayBlock)
				f.o.full.Store(true)
				return done, ErrMemory
			}
			blk = new([overlayBlock]byte)
			if err := f.readBase(blk[:], no*overlayBlock); err != nil {
				return done, err
			}
			if f.blocks == nil {
				f.blocks = map[int64]*[overlayBlock]byte{}
			}
			f.blocks[no] = blk
		}
		done += copy(blk[in:], b[done:])
	}
	f.size = max(f.size, off+int64(len(b)))
	return len(b), nil
}

func (f *overlayFile) truncate(size int64) error {
	if size < 0 {
		return &fs.PathError{Op: "truncate", Path: f.name, Err: fs.ErrInvalid}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for no, blk := range f.blocks {
		switch start := no * overlayBlock; {
		case start >= size:
			delete(f.blocks, no)
			f.o.left.Add(overlayBlock)
		case start+overlayBlock > size:
			clear(blk[size-start:])
		}
	}
	f.from, f.size = min(f.from, size), size
	return nil
}

// overlayHandle is an open file of the pages. It is safe for concurrent use.
type overlayHandle struct {
	f      *overlayFile
	closed atomic.Bool
}

// open returns fs.ErrClosed once the file is closed.
func (h *overlayHandle) open() error {
	if h.closed.Load() {
		return fs.ErrClosed
	}
	return nil
}

func (h *overlayHandle) ReadAt(b []byte, off int64) (int, error) {
	if err := h.open(); err != nil {
		return 0, err
	}
	return h.f.readAt(b, off)
}

func (h *overlayHandle) WriteAt(b []byte, off int64) (int, error) {
	if err := h.open(); err != nil {
		return 0, err
	}
	return h.f.writeAt(b, off)
}

func (h *overlayHandle) Truncate(size int64) error {
	if err := h.open(); err != nil {
		return err
	}
	return h.f.truncate(size)
}

func (h *overlayHandle) Stat() (fs.FileInfo, error) {
	if err := h.open(); err != nil {
		return nil, err
	}
	h.f.mu.RLock()
	defer h.f.mu.RUnlock()
	return overlayInfo{name: h.f.name, size: h.f.size}, nil
}

func (h *overlayHandle) Sync() error { return h.open() }

func (h *overlayHandle) Close() error {
	if h.closed.Swap(true) {
		return fs.ErrClosed
	}
	return nil
}

// overlayInfo is the fs.FileInfo of a file.
type overlayInfo struct {
	name string
	size int64
}

func (i overlayInfo) Name() string     { return i.name }
func (i overlayInfo) Size() int64      { return i.size }
func (overlayInfo) Mode() fs.FileMode  { return 0o600 }
func (overlayInfo) ModTime() time.Time { return time.Time{} }
func (overlayInfo) IsDir() bool        { return false }
func (overlayInfo) Sys() any           { return nil }

// overlayWAL is the overlay as the file system of the log.
type overlayWAL struct{ *overlay }

// OpenFile implements paged.WALFS.
func (o overlayWAL) OpenFile(path string, flag int) (wal.WALFile, error) {
	f, err := o.open(path, flag)
	if err != nil {
		return nil, err
	}
	return &overlayLog{h: overlayHandle{f: f}, appends: flag&os.O_APPEND != 0}, nil
}

// overlayLog is an open file of the log. It belongs to one goroutine at a time, as an
// os.File with its offset does.
type overlayLog struct {
	h       overlayHandle
	off     int64
	appends bool
}

func (l *overlayLog) Read(b []byte) (int, error) {
	n, err := l.h.ReadAt(b, l.off)
	l.off += int64(n)
	if n > 0 {
		return n, nil
	}
	return n, err
}

func (l *overlayLog) Write(b []byte) (int, error) {
	if err := l.h.open(); err != nil {
		return 0, err
	}
	f := l.h.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if l.appends {
		l.off = f.size
	}
	n, err := f.write(b, l.off)
	l.off += int64(n)
	return n, err
}

func (l *overlayLog) Seek(offset int64, whence int) (int64, error) {
	fi, err := l.h.Stat()
	if err != nil {
		return 0, err
	}
	switch whence {
	case io.SeekCurrent:
		offset += l.off
	case io.SeekEnd:
		offset += fi.Size()
	}
	if offset < 0 {
		return 0, &fs.PathError{Op: "seek", Path: fi.Name(), Err: fs.ErrInvalid}
	}
	l.off = offset
	return offset, nil
}

func (l *overlayLog) Truncate(size int64) error { return l.h.Truncate(size) }
func (l *overlayLog) Sync() error               { return l.h.Sync() }
func (l *overlayLog) Close() error              { return l.h.Close() }
