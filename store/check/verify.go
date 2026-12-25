// Package check checks the files of a closed store, and repairs a damaged end of its
// write-ahead log. An open of a store does neither: it refuses damage that it meets. The
// command gograph-check runs both.
package check

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/storefile"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// VerifyOptions configures [Verify]. The zero value is ready to use.
//
// Concurrency: a plain value, safe for concurrent reads when no goroutine modifies it.
type VerifyOptions struct {
	// CrossReferences also checks the content against itself: relationships against
	// nodes, indexes and constraints against properties, counters against a recount. It
	// takes several times as long, and memory in proportion to the number of nodes and
	// relationships.
	CrossReferences bool
	// MemoryBytes bounds the memory for what was written since the last checkpoint of a
	// store that was not closed; 0 selects DefaultMemoryBytes. The page cache of the
	// recovery (64 MiB) and what CrossReferences needs come on top. Verify fails with
	// ErrMemory when it is not enough.
	MemoryBytes int64
}

// DefaultMemoryBytes is the bound that VerifyOptions.MemoryBytes selects with 0. A store takes
// a checkpoint after 256 MiB of log by default.
const DefaultMemoryBytes int64 = 2 << 30

// ErrMemory reports that a store that was not closed holds more changes since its last
// checkpoint than VerifyOptions.MemoryBytes allows to recover in memory. It says nothing about
// the store: allow more, or open and close the store, and verify it then.
var ErrMemory = storecheck.ErrMemory

// VerifyFinding is one defect of a store.
//
// Concurrency: a plain value, safe for concurrent reads when no goroutine modifies it.
type VerifyFinding struct {
	// File is the file, relative to the directory of the store; empty for the whole store.
	File string
	// Page is the page in it, and -1 when the finding is about no single page.
	Page int64
	// Offset is the byte in the page, or for the write-ahead log the position; -1 when
	// there is none.
	Offset int64
	// Rule names the check that failed.
	Rule string
	// Text describes the finding.
	Text string
	// Harmless marks what a crash leaves and the next open puts right, and a stale index
	// entry (VerifyReport.StaleIndexEntries).
	Harmless bool
}

func (f VerifyFinding) String() string {
	s := f.File
	if f.Page >= 0 {
		s += fmt.Sprintf(" page %d", f.Page)
	}
	if f.Offset >= 0 {
		s += fmt.Sprintf(" at %d", f.Offset)
	}
	return fmt.Sprintf("%s: %s: %s", s, f.Rule, f.Text)
}

// VerifyReport is what [Verify] found.
//
// Concurrency: read-only once returned, and safe for concurrent use.
type VerifyReport struct {
	Findings []VerifyFinding
	// Truncated tells that there are more findings than the report keeps.
	Truncated bool
	// Recovered tells that the store was not closed and that its recovery, run in memory,
	// went through: the next open does the same. What the crash left and the recovery puts
	// right is among the findings, as harmless.
	Recovered bool
	// StaleIndexEntries counts the entries of indexes that no version of their node or
	// relationship justifies; at most 100 harmless findings name them. The answers of the
	// store are right, because every reader checks an entry against the record. A write that
	// was rolled back while the disk was full can leave one. docs/persistence.md says how to
	// remove them.
	StaleIndexEntries uint64
	// Pages and Frames are the pages and the records of the log that were read.
	Pages, Frames uint64
}

// OK reports whether the store is sound: no finding, or harmless ones only.
func (r *VerifyReport) OK() bool {
	if r.Truncated {
		return false
	}
	for i := range r.Findings {
		if !r.Findings[i].Harmless {
			return false
		}
	}
	return true
}

// Verify reads the whole store in dir and checks it: every checksum, the headers and
// stamps, the log, the space maps, the trees and the records (docs/persistence.md). It
// writes nothing. No process may have the store open (wal.ErrWALLocked).
//
// A store that was not closed, because its process was killed or the power failed, is judged
// as the next open finds it: Verify runs the recovery of an open in memory and checks its
// result. That needs a second reading, and memory in proportion to what was written since the
// last checkpoint (VerifyOptions.MemoryBytes). A store that the recovery refuses is damaged,
// and so is one whose files are: a wrong checksum, header or log record is reported even when
// the recovery goes through.
//
// The error reports that the check could not run: dir holds no store, or one that a build
// with another format wrote (store.ErrFormat), its creation never committed
// (store.ErrUncommittedStore), a name of the store stands for a link, a named pipe or another
// special file (store.ErrUnsafeFile), a file cannot be read, the memory does not
// suffice (ErrMemory), or ctx ended. A damaged store gives a report and no error.
//
// The recovery in memory leaves the counters store.recovery.* and the gauges of the process
// alone, with two exceptions: its end sets paged.admission.* and store.pagecache.goroutines,
// until the next publication of a store that the process has open, at most 10 s later.
// The counters and latencies of the log, of checkpoints and of the purge count its work too.
//
// After an unexpected end of the log (PagedOutcome.DiscardedTail of the open, without a
// power failure), run it before the store takes new writes: it names the pages that are
// newer than the log, and new writes hide them.
func Verify(ctx context.Context, dir string, o VerifyOptions) (*VerifyReport, error) {
	unlock, err := lockForReading(dir)
	if err != nil {
		return nil, fmt.Errorf("check: verify %q: %w", dir, err)
	}
	defer unlock()
	return verify(ctx, dir, o)
}

// verify is Verify without the lock.
func verify(ctx context.Context, dir string, o VerifyOptions) (*VerifyReport, error) {
	level := storecheck.LevelStructure
	if o.CrossReferences {
		level = storecheck.LevelCrossRef
	}
	rep, recovered, err := verifyStore(ctx, pagefile.NewOSFS(nil), readOnlyWALFS{}, dir, level, o.MemoryBytes)
	if err != nil {
		return nil, fmt.Errorf("check: verify %q: %w", dir, err)
	}
	out := &VerifyReport{Truncated: rep.Truncated, Recovered: recovered, StaleIndexEntries: rep.Stats.StaleEntries, Pages: rep.Stats.Pages, Frames: rep.Stats.Frames}
	for i := range rep.Findings {
		f := &rep.Findings[i]
		page := int64(-1)
		if f.Page != storecheck.NoPage {
			page = int64(f.Page) //nolint:gosec // G115: a page number
		}
		out.Findings = append(out.Findings, VerifyFinding{File: f.File, Page: page, Offset: f.Offset, Rule: string(f.Kind), Text: f.Detail, Harmless: f.Kind.Benign()})
	}
	return out, nil
}

// readOnlyWALFS reads the log through the operating system.
type readOnlyWALFS struct{}

func (readOnlyWALFS) OpenFile(path string, _ int) (wal.WALFile, error) {
	f, err := storefile.OpenFile(path, os.O_RDONLY)
	if err != nil {
		return nil, err // not f: a nil *os.File is no nil WALFile
	}
	return f, nil
}

func (readOnlyWALFS) ReadDir(dir string) ([]string, error) { return pagefile.NewOSFS(nil).ReadDir(dir) }

// otherFormat returns the format error of a store whose data files this build cannot read,
// because another one wrote them: that is no damage. A store of this format with a file of
// another one is damaged, and gives nil.
func otherFormat(dir string) error {
	var other error
	for _, k := range pagefile.FileKinds() {
		page, err := firstPage(filepath.Join(dir, pagefile.PagesDir, k.String()))
		if err != nil {
			continue // the check says what is wrong with the file
		}
		switch _, err := pagefile.DecodeFileHeader(page, k); {
		case err == nil:
			return nil
		case errors.Is(err, pagefile.ErrFormat) && other == nil:
			other = err
		}
	}
	return other
}

// firstPage reads page 0 of the data file at path.
func firstPage(path string) (*[pagefile.PageSize]byte, error) {
	f, err := storefile.OpenFile(path, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // read only
	var page [pagefile.PageSize]byte
	_, err = io.ReadFull(f, page[:])
	return &page, err
}

// lockForReading makes sure that no process has the store in dir open, for as long as the
// caller reads it, and that there is one. It creates nothing: a store without a lock file
// has never been opened where it is, so nobody holds it.
func lockForReading(dir string) (unlock func(), err error) {
	walPath := filepath.Join(dir, paged.WALFileName)
	// A lost or damaged control file is damage, and the check says so.
	if err := store.CheckFormat(dir); err != nil && !errors.Is(err, store.ErrCorruption) && !errors.Is(err, wal.ErrControlCorrupt) {
		return nil, err
	}
	if err := otherFormat(dir); err != nil {
		return nil, err
	}
	lock, err := wal.LockDirForReading(walPath)
	if errors.Is(err, fs.ErrNotExist) {
		return func() {}, nil
	}
	if err != nil {
		return nil, err
	}
	return lock.Unlock, nil
}
