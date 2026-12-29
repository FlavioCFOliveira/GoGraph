package pagecache

import (
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// Page-table geometry: a leaf maps 2^12 consecutive pages of one file (16 KiB
// of uint32 entries), the chunk size of Neo4j's translation table (insight only,
// GPLv3; phase1-neo4j §2.1) and close to Kùzu's 2^10 frame groups (MIT).
const (
	leafShift   = 12
	leafEntries = 1 << leafShift
	leafMask    = leafEntries - 1
	leafBytes   = leafEntries * 4

	// minDirEntries is the first directory size of a file (covers 1 GiB of
	// 16 KiB pages); directories double from there.
	minDirEntries = 16
	// dirEntryBytes is the RAM of one directory entry (one leaf pointer).
	dirEntryBytes = int64(unsafe.Sizeof(atomic.Pointer[ptLeaf]{}))
)

// ptLeaf is one page-table leaf: frame indexes, [UnmappedFrame] when unmapped.
type ptLeaf [leafEntries]atomic.Uint32

// ptDir is a page-table directory: one leaf pointer per 2^12 pages.
type ptDir []atomic.Pointer[ptLeaf]

// fileTable is the page table of one data file. Lookups and entry updates are
// lock-free; mu serialises only leaf installation and directory growth.
type fileTable struct {
	dir atomic.Pointer[ptDir]

	mu       sync.Mutex
	reserved int64 // bytes charged for this file's directory and leaves; guarded by mu
}

// PageTable maps (file, page) to the frame holding that page (sprint 382 task
// 3397; docs/storage-format-v1.md §16: uint32 entries, 0xFFFFFFFF unmapped).
// Each data file has a two-level table: a directory of lazily allocated leaves
// of 2^12 entries. Directory and leaves are reserved through the budget account
// before they are allocated, because the table grows with the database, not with
// the cache.
//
// Concurrent faults of one page are de-duplicated by [PageTable.Bind]: the
// first faulter installs its frame (state FILLING, exclusive latch held, 3390
// C8); later faulters get that frame back and park on its latch.
//
// PageTable is safe for concurrent use by any number of goroutines. Lookup is
// wait-free (three atomic loads); Bind and Unbind are one CAS once the leaf
// exists; leaf installation and directory growth take a per-file mutex.
type PageTable struct {
	files []fileTable
	acct  *memtrack.Account

	closed atomic.Bool
}

// NewPageTable returns an empty page table for files data files, file kinds
// 0 to files-1 (at most [MaxFiles]). Memory is reserved through acct as the
// table grows; a nil acct leaves it unaccounted.
func NewPageTable(files int, acct *memtrack.Account) (*PageTable, error) {
	if files <= 0 || files > MaxFiles {
		return nil, fmt.Errorf("%w: file count %d not in [1, %d]", ErrInvalidConfig, files, MaxFiles)
	}
	return &PageTable{files: make([]fileTable, files), acct: acct}, nil
}

// Lookup returns the frame holding page of file, and false when the page is
// unmapped (or out of range). It allocates nothing and takes no lock.
//
// The result is a hint: the caller confirms it with the frame's binding word,
// through [FrameTable.OptimisticBegin] or after taking a latch (3390 C3).
func (pt *PageTable) Lookup(file uint8, page uint64) (uint32, bool) {
	if int(file) >= len(pt.files) {
		return UnmappedFrame, false
	}
	d := pt.files[file].dir.Load()
	if d == nil {
		return UnmappedFrame, false
	}
	li := page >> leafShift
	if li >= uint64(len(*d)) {
		return UnmappedFrame, false
	}
	l := (*d)[li].Load()
	if l == nil {
		return UnmappedFrame, false
	}
	f := l[page&leafMask].Load()
	return f, f != UnmappedFrame
}

// Bind maps page of file to frame if the page is unmapped. It returns
// (frame, true, nil) when it installed the mapping, and (current, false, nil)
// when another frame already holds the page: the caller then waits on that
// frame instead of filling its own (fault de-duplication). It fails, mapping
// nothing, with an error wrapping [ErrPageOutOfRange] for a page above
// [MaxPageNo] or an unknown file, with [ErrClosed] after Close, and with the
// budget's error (wrapping memtrack.ErrPoolExhausted) when the leaf or directory
// the page needs cannot be reserved.
func (pt *PageTable) Bind(file uint8, page uint64, frame uint32) (uint32, bool, error) {
	if frame == UnmappedFrame {
		return UnmappedFrame, false, fmt.Errorf("%w: frame index %#x", ErrInvalidConfig, frame)
	}
	e, err := pt.entry(file, page)
	if err != nil {
		return UnmappedFrame, false, err
	}
	for {
		cur := e.Load()
		if cur != UnmappedFrame {
			return cur, false, nil
		}
		if e.CompareAndSwap(UnmappedFrame, frame) {
			return frame, true, nil
		}
	}
}

// Unbind removes the mapping of page of file if it still names frame, and
// reports whether it did. Eviction calls it under the frame's exclusive latch.
func (pt *PageTable) Unbind(file uint8, page uint64, frame uint32) bool {
	if int(file) >= len(pt.files) || page > MaxPageNo {
		return false
	}
	d := pt.files[file].dir.Load()
	if d == nil {
		return false
	}
	li := page >> leafShift
	if li >= uint64(len(*d)) {
		return false
	}
	l := (*d)[li].Load()
	if l == nil {
		return false
	}
	return l[page&leafMask].CompareAndSwap(frame, UnmappedFrame)
}

// Reserved returns the bytes the table holds against its budget account.
func (pt *PageTable) Reserved() int64 {
	var n int64
	for i := range pt.files {
		ft := &pt.files[i]
		ft.mu.Lock()
		n += ft.reserved
		ft.mu.Unlock()
	}
	return n
}

// Close drops every leaf and directory and returns their reservation to the
// budget account. It is idempotent. The caller guarantees that no Lookup, Bind
// or Unbind runs during or after Close.
func (pt *PageTable) Close() {
	if !pt.closed.CompareAndSwap(false, true) {
		return
	}
	for i := range pt.files {
		ft := &pt.files[i]
		ft.mu.Lock()
		ft.dir.Store(nil)
		if pt.acct != nil {
			pt.acct.Release(ft.reserved)
		}
		ft.reserved = 0
		ft.mu.Unlock()
	}
}

// entry returns the entry of page in file, installing its leaf (and growing the
// directory) when needed.
func (pt *PageTable) entry(file uint8, page uint64) (*atomic.Uint32, error) {
	if int(file) >= len(pt.files) || page > MaxPageNo {
		return nil, fmt.Errorf("%w: file %d page %d", ErrPageOutOfRange, file, page)
	}
	ft := &pt.files[file]
	li := page >> leafShift
	if d := ft.dir.Load(); d != nil && li < uint64(len(*d)) {
		if l := (*d)[li].Load(); l != nil {
			return &l[page&leafMask], nil
		}
	}
	l, err := pt.installLeaf(ft, li)
	if err != nil {
		return nil, err
	}
	return &l[page&leafMask], nil
}

// covers reports whether the directory of file already reaches page: to map it then
// allocates at most one leaf.
func (pt *PageTable) covers(file uint8, page uint64) bool {
	d := pt.files[file].dir.Load()
	return d != nil && page>>leafShift < uint64(len(*d))
}

// installLeaf returns leaf li of ft, allocating it (and a larger directory)
// under ft.mu after reserving their memory.
func (pt *PageTable) installLeaf(ft *fileTable, li uint64) (*ptLeaf, error) {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	if pt.closed.Load() {
		return nil, ErrClosed
	}
	d := ft.dir.Load()
	if d == nil || li >= uint64(len(*d)) {
		nd, err := pt.growDir(ft, d, li)
		if err != nil {
			return nil, err
		}
		d = nd
	}
	if l := (*d)[li].Load(); l != nil {
		return l, nil
	}
	if err := pt.reserve(ft, leafBytes); err != nil {
		return nil, err
	}
	l := new(ptLeaf)
	for i := range l {
		l[i].Store(UnmappedFrame)
	}
	(*d)[li].Store(l)
	return l, nil
}

// growDir publishes a directory large enough for leaf li, doubling from the
// current size, and copies the existing leaf pointers. Readers holding the old
// directory still see consistent leaves: leaves are only installed under ft.mu,
// so the copy cannot miss one. Called with ft.mu held.
func (pt *PageTable) growDir(ft *fileTable, old *ptDir, li uint64) (*ptDir, error) {
	oldLen := uint64(0)
	if old != nil {
		oldLen = uint64(len(*old))
	}
	n := max(oldLen, minDirEntries)
	for n <= li {
		n *= 2
	}
	// li <= MaxPageNo>>leafShift = 2^36-1, so n <= 2^37 entries. The Pager bounds
	// page numbers by the size of the file (§1.4 rule 5, [Pager.checkFar]), so the
	// directory stays proportional to the file (8 bytes per 2^12 pages); the
	// budget and this address-space check refuse the rest.
	if n > uint64(math.MaxInt)/uint64(dirEntryBytes) {
		return nil, fmt.Errorf("%w: directory of %d entries", ErrPageOutOfRange, n)
	}
	need := int64(n) * dirEntryBytes
	if err := pt.reserve(ft, need); err != nil {
		return nil, err
	}
	nd := make(ptDir, n)
	if old != nil {
		for i := range *old {
			nd[i].Store((*old)[i].Load())
		}
	}
	ft.dir.Store(&nd)
	if oldLen > 0 {
		freed := int64(oldLen) * dirEntryBytes
		ft.reserved -= freed
		if pt.acct != nil {
			pt.acct.Release(freed)
		}
	}
	return &nd, nil
}

// reserve charges n bytes for ft's structures. Called with ft.mu held.
func (pt *PageTable) reserve(ft *fileTable, n int64) error {
	if pt.acct != nil {
		if err := pt.acct.Reserve(n); err != nil {
			return fmt.Errorf("pagecache: page table: %w", err)
		}
	}
	ft.reserved += n
	return nil
}
