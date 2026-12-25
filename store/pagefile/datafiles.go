package pagefile

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// Store-directory names of docs/storage-format-v1.md §3.1–§3.2.
const (
	// PagesDir is the directory, inside the store directory, that holds the
	// six data files once their creation is committed.
	PagesDir = "pages"
	// PagesTmpDir is the directory the data files are created in before the
	// rename to [PagesDir] (§3.2 step 1).
	PagesTmpDir = "pages.tmp"
	// StagingDir is the directory in which the bulk builder keeps the log of a store until
	// the creation commits. Without a WAL control file beside it, it marks a creation that
	// never did (§3.2, §3.3).
	StagingDir = ".bulk-build"
	// CopyDir is an empty directory that marks a store that a backup or a repair is still
	// writing. Without a WAL control file beside it the copy was never finished.
	CopyDir = ".unfinished-copy"
	// MigrationMark begins the name of an empty directory that marks a store which a migration
	// has not published yet, or whose name may not be durable. An open refuses such a store.
	MigrationMark = ".migration-"
	// MigrationBuilding marks one that is not complete. It is there before the store is built.
	MigrationBuilding = MigrationMark + "building"
	// UnsyncedDir holds the progress of the first open of a copy while it makes the files and
	// their names durable.
	UnsyncedDir = ".unsynced-copy"
)

// FileKinds lists the six data-file kinds in §3.1 order. It is a fresh array
// on every call, so callers cannot change a shared table.
func FileKinds() [6]FileKind {
	return [6]FileKind{FileKindNodes, FileKindRels, FileKindProps, FileKindDense, FileKindIndex, FileKindUndo}
}

// CreateOptions configures [Create].
//
// A CreateOptions is a plain value; [Create] does not retain it. It is safe
// for concurrent reads when no goroutine modifies it.
type CreateOptions struct {
	// FS is the filesystem seam; nil selects NewOSFS(nil).
	FS FS
	// StoreID is the store identity, equal to the WAL control file's store id
	// written in §3.2 step 3; it must not be 0.
	StoreID uint64
	// Weight is the store's weight encoding (§9.2); fixed at creation.
	Weight WeightEncoding
	// Codecs are the names of the store's codecs.
	Codecs CodecNames
	// Lineage is the WAL control file's, for the first checkpoint stamp.
	Lineage uint64
	// CreatedUnixNano is the diagnostic creation time; 0 selects the current
	// time.
	CreatedUnixNano int64
}

// Create performs steps 1 and 2 of the creation protocol of
// docs/storage-format-v1.md §3.2 in storeDir:
//
//  1. remove a leftover PagesTmpDir of an earlier uncommitted creation;
//     create PagesTmpDir (0700); create the six data files with
//     O_EXCL|O_NOFOLLOW (0600); write page 0 (file header) and page 1 (empty
//     meta page) of each; fsync each file; fsync PagesTmpDir;
//  2. rename PagesTmpDir to [PagesDir]; fsync storeDir.
//
// Step 3 — writing wal.control version 4 with the same store id through a
// temporary file, rename and directory fsync — is the creation commit point
// and belongs to the caller (it owns the WAL control file). Until that rename
// is durable the store is uncommitted: the open gate (§3.3) discards it with
// [Discard].
//
// Create fails with [ErrStoreExists] when storeDir already holds a
// [PagesDir], and with the filesystem's error otherwise; a failure leaves at
// most a PagesTmpDir, which the next Create removes. Data files are written
// with buffered I/O: creation is not a hot path, and the per-file fsync makes
// the pages durable whatever the I/O mode used afterwards.
//
// Create must not run concurrently with any other operation on storeDir.
func Create(storeDir string, opts CreateOptions) error { //nolint:gocritic // hugeParam: published signature, called once per store
	fsys := opts.FS
	if fsys == nil {
		fsys = NewOSFS(nil)
	}
	if opts.StoreID == 0 {
		return fmt.Errorf("pagefile: create: %w", formatMismatch(FileKindNodes, "store id is zero"))
	}
	if !opts.Weight.Valid() {
		return fmt.Errorf("pagefile: create: %w", formatMismatch(FileKindNodes, "invalid weight encoding"))
	}
	created := opts.CreatedUnixNano
	if created == 0 {
		created = time.Now().UnixNano()
	}
	pagesDir := filepath.Join(storeDir, PagesDir)
	exists, err := filePresent(fsys, filepath.Join(pagesDir, FileKindNodes.String()))
	if err != nil {
		return fmt.Errorf("pagefile: create: %w", err)
	}
	if exists {
		return ErrStoreExists
	}
	tmpDir := filepath.Join(storeDir, PagesTmpDir)
	if err := removeDataDir(fsys, tmpDir); err != nil {
		return fmt.Errorf("pagefile: create: remove leftover %s: %w", PagesTmpDir, err)
	}
	if err := fsys.MkdirAll(tmpDir); err != nil {
		return fmt.Errorf("pagefile: create: %w", err)
	}
	// The store directory itself may have been created by MkdirAll; make its
	// entry durable in its parent before anything inside it is relied on.
	if err := fsys.SyncDir(filepath.Dir(filepath.Clean(storeDir))); err != nil {
		return fmt.Errorf("pagefile: create: sync parent of store directory: %w", err)
	}
	seed := SeedOf(opts.StoreID)
	for _, k := range FileKinds() {
		pages := initialPages(k)
		buf := make([]byte, pages*PageSize)
		at := func(pageNo uint64) *[PageSize]byte { return (*[PageSize]byte)(buf[pageNo*PageSize:]) }
		page0 := at(0)
		hdr := FileHeader{Kind: k, StoreID: opts.StoreID, CreatedUnixNano: created, Weight: opts.Weight, Codecs: opts.Codecs}
		if err := EncodeFileHeader(hdr, page0); err != nil {
			return fmt.Errorf("pagefile: create: %w", err)
		}
		EncodeStamp(Stamp{Kind: k, StoreID: opts.StoreID, Lineage: opts.Lineage, Seq: 1, FilePages: pages},
			(*[StampBlockBytes]byte)(page0[StampOffset(1):]))
		if err := EncodeEmptyMeta(at(MetaPageNo), k, seed); err != nil {
			return fmt.Errorf("pagefile: create: %w", err)
		}
		for p := uint64(MetaPageNo + 1); p < pages; p++ {
			if err := encodeInitial(at(p), k, p, seed); err != nil {
				return fmt.Errorf("pagefile: create: %w", err)
			}
		}
		if err := createFile(fsys, filepath.Join(tmpDir, k.String()), buf); err != nil {
			return fmt.Errorf("pagefile: create %s: %w", k, err)
		}
	}
	if err := fsys.SyncDir(tmpDir); err != nil {
		return fmt.Errorf("pagefile: create: sync %s: %w", PagesTmpDir, err)
	}
	if err := fsys.Rename(tmpDir, pagesDir); err != nil {
		return fmt.Errorf("pagefile: create: rename %s: %w", PagesTmpDir, err)
	}
	if err := fsys.SyncDir(storeDir); err != nil {
		return fmt.Errorf("pagefile: create: sync store directory: %w", err)
	}
	return nil
}

// createFile creates path exclusively, writes data at offset 0, fsyncs and
// closes it. Every error is returned; the fsync error is never retried.
func createFile(fsys FS, path string, data []byte) (err error) {
	f, err := fsys.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, Buffered)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()
	if _, err := f.WriteAt(data, 0); err != nil {
		return WrapDiskFull(err)
	}
	return f.Sync()
}

// filePresent reports whether path can be opened.
func filePresent(fsys FS, path string) (bool, error) {
	f, err := fsys.OpenFile(path, os.O_RDONLY, Buffered)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := f.Close(); err != nil {
		return true, err
	}
	return true, nil
}

// removeDataDir removes the six data files of dir and then dir itself; a
// missing file or directory is not an error. A directory holding any other
// entry is not removed (Remove fails), so nothing outside the format is ever
// deleted.
func removeDataDir(fsys FS, dir string) error {
	for _, k := range FileKinds() {
		if err := fsys.Remove(filepath.Join(dir, k.String())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := fsys.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Discard removes the data files of an uncommitted creation from storeDir —
// both [PagesDir] and PagesTmpDir — and fsyncs storeDir. The open gate
// (§3.3) calls it only when the WAL control file is absent, which proves that
// the creation commit point was never reached; calling it on a committed
// store destroys the store. Only the six data-file names are removed: a
// directory holding anything else makes Discard fail.
//
// Discard must not run concurrently with any other operation on storeDir.
func Discard(fsys FS, storeDir string) error {
	if fsys == nil {
		fsys = NewOSFS(nil)
	}
	for _, d := range [2]string{PagesTmpDir, PagesDir} {
		if err := removeDataDir(fsys, filepath.Join(storeDir, d)); err != nil {
			return fmt.Errorf("pagefile: discard %s: %w", d, err)
		}
	}
	if err := fsys.SyncDir(storeDir); err != nil {
		return fmt.Errorf("pagefile: discard: sync store directory: %w", err)
	}
	return nil
}

// OpenOptions configures [OpenAll].
//
// An OpenOptions is a plain value; [OpenAll] does not retain it. It is safe
// for concurrent reads when no goroutine modifies it.
type OpenOptions struct {
	// FS is the filesystem seam; nil selects NewOSFS(nil).
	FS FS
	// IOMode is applied to every data file. The zero value is Buffered;
	// [DefaultIOMode] is the platform default (§3.1).
	IOMode IOMode
	// StoreID is the WAL control file's store id; every file header must
	// carry it. It must not be 0.
	StoreID uint64
	// Weight, when non-nil, is the encoding the caller opens the store with;
	// a store created with another encoding is refused (§9.2).
	Weight *WeightEncoding
	// Codecs, when non-nil, are the names of the codecs the caller opens the store
	// with; a store created with others is refused with a *[CodecMismatchError].
	Codecs *CodecNames
}

// DataFiles holds the six open data files of a paged store and the
// store-wide parameters of their file headers.
//
// DataFiles is safe for concurrent use: its fields are immutable after
// [OpenAll], and the files follow the concurrency contract of [File]. Close
// must not run concurrently with any other use of the files.
type DataFiles struct {
	dir     string
	mu      sync.RWMutex // guards files, which Close empties
	files   [FileKindUndo + 1]File
	header  FileHeader
	mode    IOMode
	fsys    FS
	store   string
	stamps  [FileKindUndo + 1][2]Stamp
	stamped [FileKindUndo + 1][2]bool
	digests [FileKindUndo + 1][]uint64 // of the pieces of each file, by the last ScanCopy
}

// OpenAll opens the six data files of the committed store in storeDir with
// opts.IOMode and validates every page 0 (§15.7 step 2): checksum, structure,
// the compiled constants, the file kind, the store id against opts.StoreID,
// and the weight encoding against the other files and against opts.Weight.
// Page 1 is not validated here: it is WAL-logged and may be torn until redo
// restores it (§5.2, §15.7).
//
// OpenAll writes nothing. It is called only after the open gate found the WAL control
// file: a leftover PagesTmpDir is then the residue of a committed creation, and
// [DataFiles.RemoveLeftover] removes it once every check of the open has passed
// (§3.3). A missing [PagesDir] yields an error
// satisfying errors.Is(err, fs.ErrNotExist) (with a control file present this
// is lost data files: corruption). A header failure yields a *[CorruptError]
// or a *[FormatError]; on any failure every opened file is closed.
func OpenAll(storeDir string, opts OpenOptions) (*DataFiles, error) {
	fsys := opts.FS
	if fsys == nil {
		fsys = NewOSFS(nil)
	}
	if opts.StoreID == 0 {
		return nil, fmt.Errorf("pagefile: open: %w", formatMismatch(FileKindNodes, "expected store id is zero"))
	}
	if !opts.IOMode.Valid() {
		return nil, fmt.Errorf("pagefile: open: invalid I/O mode %d", uint8(opts.IOMode))
	}
	d := &DataFiles{dir: filepath.Join(storeDir, PagesDir), mode: opts.IOMode, fsys: fsys, store: storeDir}
	page := alignedPage()
	for i, k := range FileKinds() {
		f, err := fsys.OpenFile(filepath.Join(d.dir, k.String()), os.O_RDWR, opts.IOMode)
		if err != nil {
			return nil, d.closeAfter(fmt.Errorf("pagefile: open %s: %w", k, err))
		}
		d.files[k] = f
		if err := d.checkLinks(k, filepath.Join(d.dir, k.String())); err != nil {
			return nil, d.closeAfter(fmt.Errorf("pagefile: open: %w", err))
		}
		if _, err := f.ReadAt(page[:], 0); err != nil {
			if errors.Is(err, io.EOF) {
				err = corrupt(k, 0, "file shorter than its header page")
			}
			return nil, d.closeAfter(fmt.Errorf("pagefile: open %s: read file header: %w", k, err))
		}
		h, err := DecodeFileHeader(page, k)
		if err != nil {
			return nil, d.closeAfter(fmt.Errorf("pagefile: open: %w", err))
		}
		if h.StoreID != opts.StoreID {
			return nil, d.closeAfter(fmt.Errorf("pagefile: open: %w", formatMismatch(k, "store id differs from the WAL control file")))
		}
		if i == 0 {
			d.header = h
		} else if h.Weight != d.header.Weight {
			return nil, d.closeAfter(fmt.Errorf("pagefile: open: %w", formatMismatch(k, "weight encoding differs between data files")))
		} else if h.Codecs != d.header.Codecs {
			return nil, d.closeAfter(fmt.Errorf("pagefile: open: %w", formatMismatch(k, "codec names differ between data files")))
		}
		if d.stamps[k], d.stamped[k], err = DecodeStamps(page, k, h.StoreID); err != nil {
			return nil, d.closeAfter(fmt.Errorf("pagefile: open: %w", err))
		}
	}
	if opts.Codecs != nil {
		if err := d.header.Codecs.Check(*opts.Codecs); err != nil {
			return nil, d.closeAfter(fmt.Errorf("pagefile: open: %w", err))
		}
	}
	if opts.Weight != nil && *opts.Weight != d.header.Weight {
		return nil, d.closeAfter(fmt.Errorf("pagefile: open: %w", formatMismatch(FileKindNodes, "store was created with another weight encoding")))
	}
	return d, nil
}

// metricLeftoverFailures counts the marks of a creation or of a copy that an open could not
// remove from a committed store.
const metricLeftoverFailures = "pagefile.leftover.remove_failures"

// Unfinished reports whether the store holds the mark of a creation or of a copy: the process
// that made the store has not seen its WAL control file durable, or died before it removed
// the mark. It is true when that cannot be read.
func (d *DataFiles) Unfinished() bool {
	dirs, ok := d.fsys.(DirFS)
	if !ok {
		return false
	}
	for _, mark := range [2]string{StagingDir, CopyDir} { // not the store itself: it may be a link
		if _, err := dirs.ReadDir(filepath.Join(d.store, mark)); !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	return false
}

// RemoveLeftover removes the PagesTmpDir and the StagingDir that a creation, and the CopyDir
// that a backup, may have left when it was cut behind its commit. The caller has made the WAL control file durable: a
// store that loses that file later must not look like a creation that never committed.
func (d *DataFiles) RemoveLeftover() error {
	if err := removeDataDir(d.fsys, filepath.Join(d.store, PagesTmpDir)); err != nil {
		return fmt.Errorf("pagefile: open: remove leftover %s: %w", PagesTmpDir, err)
	}
	if dirs, ok := d.fsys.(DirFS); ok {
		for _, name := range [3]string{StagingDir, CopyDir, UnsyncedDir} {
			// It holds nothing the store needs, so one that stays does not keep the store shut:
			// the next open tries again.
			if err := dirs.RemoveAll(filepath.Join(d.store, name)); err != nil {
				metrics.IncCounter(metricLeftoverFailures, 1)
			}
		}
	}
	return nil
}

// closeAfter closes every open file and returns cause joined with any close
// error.
func (d *DataFiles) closeAfter(cause error) error {
	if err := d.Close(); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

// File returns the open data file of kind k, or nil for an invalid kind or
// after Close.
func (d *DataFiles) File(k FileKind) File {
	if !k.Valid() {
		return nil
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.files[k]
}

// FS returns the filesystem the files were opened through.
func (d *DataFiles) FS() FS { return d.fsys }

// Dir returns the directory holding the data files.
func (d *DataFiles) Dir() string { return d.dir }

// IOMode returns the I/O mode the files were opened with.
func (d *DataFiles) IOMode() IOMode { return d.mode }

// StoreID returns the store id every file header carries.
func (d *DataFiles) StoreID() uint64 { return d.header.StoreID }

// Weight returns the store's weight encoding.
func (d *DataFiles) Weight() WeightEncoding { return d.header.Weight }

// Codecs returns the names of the codecs the store was created with.
func (d *DataFiles) Codecs() CodecNames { return d.header.Codecs }

// Stamps returns the checkpoint stamps that page 0 of file k held at open, and which of
// the two slots hold one.
func (d *DataFiles) Stamps(k FileKind) ([2]Stamp, [2]bool) { return d.stamps[k], d.stamped[k] }

// CreatedUnixNano returns the creation time recorded in nodes.bin.
func (d *DataFiles) CreatedUnixNano() int64 { return d.header.CreatedUnixNano }

// Close closes every data file and returns the joined close errors. It is
// idempotent. Durability is not Close's job: the store's final checkpoint
// fsyncs the files first (§15.8).
func (d *DataFiles) Close() error {
	var errs []error
	d.mu.Lock()
	defer d.mu.Unlock()
	for k := range d.files {
		f := d.files[k]
		if f == nil {
			continue
		}
		d.files[k] = nil
		if err := f.Close(); err != nil {
			errs = append(errs, fmt.Errorf("pagefile: close %s: %w", FileKind(k), err))
		}
	}
	return errors.Join(errs...)
}
