package simdisk

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/store/csrfile"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// This file wires a [Disk] into the filesystem seams of store/pagefile,
// store/wal and store/csrfile. Each adapter satisfies one package's
// filesystem interface by structural typing, and all adapters of one Disk
// share it, so a crash and a reopen observe one coherent durable image.
//
// Every adapter belongs to one process incarnation: the one current when the
// Disk method that built it ran. After a crash of either kind every operation
// through it fails with [ErrCrashedDisk], so a store abandoned by a crash can
// be closed — its goroutines stopped — without any of its I/O reaching the
// image the crash left. A reopen takes new adapters.

// The handle a WALFS opens is the WAL writer's file.
var _ wal.WALFile = (*FileHandle)(nil)

// inIncarnation runs op holding the incarnation lock shared, after checking
// that no crash happened since crash generation gen; otherwise it returns
// [ErrCrashedDisk] and runs nothing.
func (d *Disk) inIncarnation(gen uint64, op func() error) error {
	d.incarnation.RLock()
	defer d.incarnation.RUnlock()
	d.mu.Lock()
	cur := d.crashGen
	d.mu.Unlock()
	if cur != gen {
		return ErrCrashedDisk
	}
	return op()
}

// generation returns the current crash generation, the incarnation an adapter
// built now belongs to.
func (d *Disk) generation() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.crashGen
}

// readDirNames lists the entry names of dir on d.
func readDirNames(d *Disk, dir string) ([]string, error) {
	ents, err := d.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names, nil
}

// WALFS adapts a [Disk] to the path-based WAL filesystem seam: the method set
// of wal.OpenFS's filesystem parameter and of the paged store's
// paged.WALFS (Options.WALFS), so the segmented WAL writer's control-file
// writes, segment creation, checkpoint segment unlinks and the recovery scan
// run against the in-memory disk. OpenFile returns a [*FileHandle].
//
// A WALFS belongs to the process incarnation current when [Disk.WALFS] built
// it (see the package documentation); the zero value is not usable.
//
// Concurrency: safe for concurrent use; every operation serialises on the
// disk's lock.
type WALFS struct {
	disk *Disk
	gen  uint64
}

// WALFS returns the WAL filesystem seam over d, bound to the current process
// incarnation.
func (d *Disk) WALFS() WALFS { return WALFS{disk: d, gen: d.generation()} }

// OpenFile opens (or creates, per flag) the file at path.
func (s WALFS) OpenFile(path string, flag int) (wal.WALFile, error) {
	var h *FileHandle
	err := s.disk.inIncarnation(s.gen, func() (err error) {
		h, err = s.disk.OpenFile(path, flag)
		return err
	})
	if err != nil {
		return nil, err
	}
	return h, nil
}

// Rename moves oldPath onto newPath; the new name is durable only after a
// ParentDirSync of it.
func (s WALFS) Rename(oldPath, newPath string) error {
	return s.disk.inIncarnation(s.gen, func() error { return s.disk.Rename(oldPath, newPath) })
}

// Remove deletes path.
func (s WALFS) Remove(path string) error {
	return s.disk.inIncarnation(s.gen, func() error { return s.disk.Remove(path) })
}

// ParentDirSync fsyncs the parent directory of childPath.
func (s WALFS) ParentDirSync(childPath string) error {
	return s.disk.inIncarnation(s.gen, func() error { return s.disk.ParentDirSync(childPath) })
}

// ReadDir lists the entry names of dir.
func (s WALFS) ReadDir(dir string) ([]string, error) {
	var names []string
	err := s.disk.inIncarnation(s.gen, func() (err error) {
		names, err = readDirNames(s.disk, dir)
		return err
	})
	return names, err
}

// MkdirAll creates dir and any missing parent.
func (s WALFS) MkdirAll(dir string) error {
	return s.disk.inIncarnation(s.gen, func() error { return s.disk.MkdirAll(dir, 0) })
}

// LogFS adapts a [Disk] to the read-only WAL log seam ([wal.LogFS]), so
// recovery reads the control file and the segments off the in-memory disk.
// It belongs to the process incarnation current when [Disk.LogFS] built it;
// the zero value is not usable.
//
// Concurrency: safe for concurrent use.
type LogFS struct {
	disk *Disk
	gen  uint64
}

var _ wal.LogFS = LogFS{}

// LogFS returns the read-only WAL log seam over d, bound to the current
// process incarnation.
func (d *Disk) LogFS() LogFS { return LogFS{disk: d, gen: d.generation()} }

// Open opens path read-only.
func (s LogFS) Open(path string) (io.ReadCloser, error) {
	var h *FileHandle
	err := s.disk.inIncarnation(s.gen, func() (err error) {
		h, err = s.disk.OpenFile(path, os.O_RDONLY)
		return err
	})
	if err != nil {
		return nil, err
	}
	return h, nil
}

// ReadDir lists the entry names of dir.
func (s LogFS) ReadDir(dir string) ([]string, error) {
	var names []string
	err := s.disk.inIncarnation(s.gen, func() (err error) {
		names, err = readDirNames(s.disk, dir)
		return err
	})
	return names, err
}

// CSRFS adapts a [Disk] to the store/csrfile filesystem seam
// (csrfile.WriteToFileWith, csrfile.OpenWith), so a CSR file's write, publish
// rename and parent-directory fsync run against the in-memory disk. It
// belongs to the process incarnation current when [Disk.CSRFS] built it; the
// zero value is not usable.
//
// Concurrency: safe for concurrent use.
type CSRFS struct {
	disk *Disk
	gen  uint64
}

// CSRFS returns the csrfile seam over d, bound to the current process
// incarnation.
func (d *Disk) CSRFS() CSRFS { return CSRFS{disk: d, gen: d.generation()} }

// Create opens path for writing, creating it and truncating any content.
func (s CSRFS) Create(path string) (csrfile.File, error) {
	var h *FileHandle
	err := s.disk.inIncarnation(s.gen, func() (err error) {
		h, err = s.disk.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
		return err
	})
	if err != nil {
		return nil, err
	}
	return h, nil
}

// Rename moves oldPath onto newPath.
func (s CSRFS) Rename(oldPath, newPath string) error {
	return s.disk.inIncarnation(s.gen, func() error { return s.disk.Rename(oldPath, newPath) })
}

// Remove deletes path.
func (s CSRFS) Remove(path string) error {
	return s.disk.inIncarnation(s.gen, func() error { return s.disk.Remove(path) })
}

// ReadFile returns a copy of the live bytes of path.
func (s CSRFS) ReadFile(path string) ([]byte, error) {
	var b []byte
	err := s.disk.inIncarnation(s.gen, func() (err error) {
		b, err = s.disk.ReadFile(path)
		return err
	})
	return b, err
}

// ParentDirSync fsyncs the parent directory of childPath.
func (s CSRFS) ParentDirSync(childPath string) error {
	return s.disk.inIncarnation(s.gen, func() error { return s.disk.ParentDirSync(childPath) })
}

// PageFS adapts a [Disk] to the store/pagefile data-file seam
// ([pagefile.FS]), so the paged engine's data files — creation, positional
// page I/O, fsync, renames and directory fsyncs — live on the in-memory disk
// and observe its crashes and faults. Files it opens are [*PageFile]. Every
// [pagefile.IOMode] is validated and then treated as buffered: the in-memory
// disk has no OS page cache to bypass.
//
// A PageFS belongs to the process incarnation current when [Disk.PageFS]
// built it. After a crash of either kind every operation through it — and
// through every file it opened — fails with [ErrCrashedDisk]. A reopen takes
// a new PageFS. The zero value is not usable.
//
// Concurrency: safe for concurrent use; every operation serialises on the
// disk's own lock.
type PageFS struct {
	disk *Disk
	gen  uint64
}

var _ pagefile.FS = PageFS{}

// PageFS returns the store/pagefile seam over d, bound to the current process
// incarnation (see [PageFS]).
func (d *Disk) PageFS() PageFS { return PageFS{disk: d, gen: d.generation()} }

// live runs op while no crash can intervene, or returns [ErrCrashedDisk]
// when the incarnation s belongs to has crashed.
func (s PageFS) live(op func() error) error {
	return s.disk.inIncarnation(s.gen, op)
}

// OpenFile opens path on the in-memory disk with flag; mode must be valid.
func (s PageFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	if !mode.Valid() {
		return nil, fmt.Errorf("simdisk: open %q: invalid I/O mode %d", path, uint8(mode))
	}
	var h *FileHandle
	err := s.live(func() (err error) {
		h, err = s.disk.OpenFile(path, flag)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &PageFile{h: h}, nil
}

// Remove deletes path.
func (s PageFS) Remove(path string) error {
	return s.live(func() error { return s.disk.Remove(path) })
}

// Rename moves oldPath onto newPath; the new name is durable only after a
// SyncDir of its parent.
func (s PageFS) Rename(oldPath, newPath string) error {
	return s.live(func() error { return s.disk.Rename(oldPath, newPath) })
}

// SyncDir makes the entries of dir durable ([Disk.DirSync]). A directory
// fsync gate armed on dir must be released before a crash: the crash waits
// for the gated call to return.
func (s PageFS) SyncDir(dir string) error {
	return s.live(func() error { return s.disk.DirSync(dir) })
}

// MkdirAll creates dir and any missing parent.
func (s PageFS) MkdirAll(dir string) error {
	return s.live(func() error { return s.disk.MkdirAll(dir, 0) })
}

// PageFile is a data file opened by [PageFS]. It implements [pagefile.File]
// over a [FileHandle], whose I/O is sequential: ReadAt and WriteAt seek and
// then read or write under a per-file mutex, so the pair is atomic with
// respect to other positional calls on the same file.
//
// Concurrency: ReadAt and WriteAt are safe for concurrent use (serialised by
// the mutex); Sync, Truncate and Stat take the disk lock and do not use the
// handle's position, so they run without the mutex — a gated Sync therefore
// never blocks page reads. Close must not race any other call.
type PageFile struct {
	h  *FileHandle
	mu sync.Mutex
}

// ReadAt reads len(p) bytes at off. A read that reaches end of file returns
// the bytes read and io.EOF, as io.ReaderAt requires.
func (f *PageFile) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("simdisk: negative read offset")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.h.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	n := 0
	for n < len(p) {
		m, err := f.h.Read(p[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// WriteAt writes p at off, growing the file as needed. Short writes (disk
// full) return the bytes written and the error, as io.WriterAt requires.
func (f *PageFile) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("simdisk: negative write offset")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.h.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	return f.h.Write(p)
}

// Sync fsyncs the file; its error is returned unchanged.
func (f *PageFile) Sync() error { return f.h.Sync() }

// Truncate resizes the file to size bytes.
func (f *PageFile) Truncate(size int64) error { return f.h.Truncate(size) }

// Stat reports the file's current size.
func (f *PageFile) Stat() (fs.FileInfo, error) { return f.h.Stat() }

// Close releases the handle.
func (f *PageFile) Close() error { return f.h.Close() }
