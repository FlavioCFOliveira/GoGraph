package sim

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/store/csrfile"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// This file wires a [SimDisk] into the filesystem seams of store/csrfile,
// store/wal and store/pagefile, so the deterministic simulation backs the
// paged engine's data files and write-ahead log, and the CSR file store, with
// the in-memory disk. Each adapter satisfies one package's filesystem
// interface by structural typing.
//
// All adapters share one *SimDisk, so a crash and a reopen through the
// engine's recovery observe one coherent durable image.

// simCSRFS adapts a [SimDisk] to the store/csrfile filesystem seam. It is a
// distinct type from [simSnapshotFS] because csrfile's Create returns
// csrfile.File whereas snapshot's returns snapshot.File — one Go type cannot
// carry both Create signatures.
type simCSRFS struct{ disk *SimDisk }

func (s simCSRFS) Create(path string) (csrfile.File, error) {
	return s.disk.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
}

func (s simCSRFS) Rename(oldPath, newPath string) error { return s.disk.Rename(oldPath, newPath) }

func (s simCSRFS) Remove(path string) error { return s.disk.Remove(path) }

func (s simCSRFS) ReadFile(path string) ([]byte, error) { return s.disk.ReadFile(path) }

func (s simCSRFS) ParentDirSync(childPath string) error { return s.disk.ParentDirSync(childPath) }

// simLogFS adapts a [SimDisk] to the read-only WAL log seam ([wal.LogFS]), so
// recovery reads the control file, the segments and the legacy log off the
// in-memory disk.
type simLogFS struct{ disk *SimDisk }

func (s simLogFS) Open(path string) (io.ReadCloser, error) { return s.disk.OpenFile(path, os.O_RDONLY) }

func (s simLogFS) ReadDir(dir string) ([]string, error) { return simReadDirNames(s.disk, dir) }

// simReadDirNames lists the entry names of dir on disk.
func simReadDirNames(disk *SimDisk, dir string) ([]string, error) {
	ents, err := disk.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names, nil
}

// simWALFS adapts a [SimDisk] to the store/wal path-based filesystem seam
// (wal.OpenFS), so the segmented WAL writer's control-file writes, segment
// creation and checkpoint segment unlinks run entirely against the in-memory
// disk. OpenFile returns a *SimFileHandle, which satisfies the
// wal package's open-handle interface (Write/Read/Seek/Sync/Truncate/Close);
// the structural satisfaction check for wal's unexported walFS happens at the
// wal.OpenFS call site (OpenSimStore), exactly as wal.OpenWith resolves
// *SimFileHandle there.
type simWALFS struct{ disk *SimDisk }

func (s simWALFS) OpenFile(path string, flag int) (wal.WALFile, error) {
	return s.disk.OpenFile(path, flag)
}

func (s simWALFS) Rename(oldPath, newPath string) error { return s.disk.Rename(oldPath, newPath) }

func (s simWALFS) Remove(path string) error { return s.disk.Remove(path) }

func (s simWALFS) ParentDirSync(childPath string) error { return s.disk.ParentDirSync(childPath) }

func (s simWALFS) ReadDir(dir string) ([]string, error) { return simReadDirNames(s.disk, dir) }

func (s simWALFS) MkdirAll(dir string) error { return s.disk.MkdirAll(dir, 0) }

// SimPageFS adapts a [SimDisk] to the store/pagefile data-file seam
// ([pagefile.FS]), so the paged engine's data files — creation, positional
// page I/O, fsync, renames and directory fsyncs — live on the simulated disk
// and observe its crashes and faults. Files it opens are [*SimPageFile]. Every
// [pagefile.IOMode] is validated and then treated as buffered: the simulated
// disk has no OS page cache to bypass.
//
// A SimPageFS belongs to one process incarnation: the one current when
// [SimDisk.PageFS] built it. After a crash of either kind every operation
// through it — and through every file it opened — fails with
// [ErrCrashedDisk], so a store abandoned by a crash can be closed (its
// goroutines stopped) without any of its I/O reaching the image the crash
// left. A reopen takes a new SimPageFS.
//
// Concurrency: safe for concurrent use; every operation serialises on the
// disk's own lock.
//
//nolint:revive // "Sim" prefix is intentional (see SimDisk).
type SimPageFS struct {
	disk *SimDisk
	gen  uint64
}

var _ pagefile.FS = SimPageFS{}

// PageFS returns the store/pagefile seam over d, bound to the current process
// incarnation (see [SimPageFS]).
func (d *SimDisk) PageFS() SimPageFS {
	d.mu.Lock()
	defer d.mu.Unlock()
	return SimPageFS{disk: d, gen: d.crashGen}
}

// live runs op while no crash can intervene, or returns [ErrCrashedDisk]
// when the incarnation s belongs to has crashed.
func (s SimPageFS) live(op func() error) error {
	return s.disk.inIncarnation(s.gen, op)
}

// inIncarnation runs op holding the incarnation lock shared, after checking
// that no crash happened since crash generation gen; otherwise it returns
// [ErrCrashedDisk] and runs nothing.
func (d *SimDisk) inIncarnation(gen uint64, op func() error) error {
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

// OpenFile opens path on the simulated disk with flag; mode must be valid.
func (s SimPageFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	if !mode.Valid() {
		return nil, fmt.Errorf("sim: open %q: invalid I/O mode %d", path, uint8(mode))
	}
	var h *SimFileHandle
	err := s.live(func() (err error) {
		h, err = s.disk.OpenFile(path, flag)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &SimPageFile{h: h}, nil
}

// Remove deletes path.
func (s SimPageFS) Remove(path string) error {
	return s.live(func() error { return s.disk.Remove(path) })
}

// Rename moves oldPath onto newPath; the new name is durable only after a
// SyncDir of its parent.
func (s SimPageFS) Rename(oldPath, newPath string) error {
	return s.live(func() error { return s.disk.Rename(oldPath, newPath) })
}

// SyncDir makes the entries of dir durable ([SimDisk.DirSync]). A directory
// fsync gate armed on dir must be released before a crash: the crash waits
// for the gated call to return.
func (s SimPageFS) SyncDir(dir string) error {
	return s.live(func() error { return s.disk.DirSync(dir) })
}

// MkdirAll creates dir and any missing parent.
func (s SimPageFS) MkdirAll(dir string) error {
	return s.live(func() error { return s.disk.MkdirAll(dir, 0) })
}

// SimPageFile is a data file opened by [SimPageFS]. It implements
// [pagefile.File] over a [SimFileHandle], whose I/O is sequential: ReadAt and
// WriteAt seek and then read or write under a per-file mutex, so the pair is
// atomic with respect to other positional calls on the same file.
//
// Concurrency: ReadAt and WriteAt are safe for concurrent use (serialised by
// the mutex); Sync, Truncate and Stat take the disk lock and do not use the
// handle's position, so they run without the mutex — a gated Sync therefore
// never blocks page reads. Close must not race any other call.
//
//nolint:revive // "Sim" prefix is intentional (see SimDisk).
type SimPageFile struct {
	h  *SimFileHandle
	mu sync.Mutex
}

// ReadAt reads len(p) bytes at off. A read that reaches end of file returns
// the bytes read and io.EOF, as io.ReaderAt requires.
func (f *SimPageFile) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("sim: negative read offset")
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
func (f *SimPageFile) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("sim: negative write offset")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.h.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	return f.h.Write(p)
}

// Sync fsyncs the file; its error is returned unchanged.
func (f *SimPageFile) Sync() error { return f.h.Sync() }

// Truncate resizes the file to size bytes.
func (f *SimPageFile) Truncate(size int64) error { return f.h.Truncate(size) }

// Stat reports the file's current size.
func (f *SimPageFile) Stat() (fs.FileInfo, error) { return f.h.Stat() }

// Close releases the handle.
func (f *SimPageFile) Close() error { return f.h.Close() }

// simWALSegments returns the segment files of the WAL at walPath on disk,
// oldest first; none for a store with no segment directory.
func simWALSegments(disk *SimDisk, walPath string) []string {
	names, err := simReadDirNames(disk, wal.SegmentDir(walPath))
	if err != nil {
		return nil
	}
	var out []string
	for _, n := range names {
		if strings.HasSuffix(n, ".wal") && len(n) == 16+len(".wal") {
			out = append(out, wal.SegmentDir(walPath)+"/"+n)
		}
	}
	slices.Sort(out) // fixed-width hex names sort numerically
	return out
}

// simWALSegmentHeader is the size of a segment file's header.
const simWALSegmentHeader = 32

// simWALFrameImage returns the frame bytes of the WAL at walPath: every
// segment's bytes past its header, concatenated oldest first — a frame stream
// [wal.NewReader] decodes, whose offsets are log positions relative to the
// oldest retained segment. A store with no segments (a legacy single-file log)
// returns that file's bytes. read selects the visible or the durable image of
// a file.
func simWALFrameImage(disk *SimDisk, walPath string, read func(string) ([]byte, error)) ([]byte, error) {
	segs := simWALSegments(disk, walPath)
	if len(segs) == 0 {
		return read(walPath)
	}
	var out []byte
	for _, p := range segs {
		b, err := read(p)
		if err != nil {
			return nil, err
		}
		if len(b) > simWALSegmentHeader {
			out = append(out, b[simWALSegmentHeader:]...)
		}
	}
	return out, nil
}

// simWALTailSegment returns the newest segment of walPath holding a frame byte,
// and false when there is none.
func simWALTailSegment(disk *SimDisk, walPath string) (string, bool) {
	segs := simWALSegments(disk, walPath)
	for i := len(segs) - 1; i >= 0; i-- {
		b, err := disk.ReadFile(segs[i])
		if err == nil && len(b) > simWALSegmentHeader {
			return segs[i], true
		}
	}
	return "", false
}
