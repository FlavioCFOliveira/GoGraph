package storecheck

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// pageSize is the data-file page size (§2.1).
const pageSize = pagefile.PageSize

// page is one data-file page image.
type page = [pageSize]byte

// walBaseName is the base name of a paged store's write-ahead log inside its
// directory (§3.1: wal.control, wal.d/); paged.WALFileName holds the same
// value.
const walBaseName = "wal"

// walFile is the Finding.File of findings located in the logical log.
const walFile = "wal"

// ctxEvery is the number of loop iterations between two context checks.
const ctxEvery = 256

// checker is the state of one Check. It belongs to one goroutine.
type checker struct {
	ctx   context.Context //nolint:containedctx // the checker is the state of one Check call and does not outlive it
	in    Input
	level Level
	rep   *Report
	// cur is the level the running checks belong to.
	cur Level
	// steps counts loop iterations for ctxEvery.
	steps uint64
	// held is what charge has counted.
	held int64
	// benign counts the benign findings.
	benign int

	files [7]pagefile.File
	// pages is each file's page count, a trailing partial page included,
	// raised to cover the pages the WAL tail creates beyond the file.
	pages [7]uint64
	// size is each file's size in bytes.
	size [7]int64
	// types is each page's validated header type after level 1;
	// PageTypeNone for an all-zero page or a page that failed level 1.
	types [7][]pagefile.PageType
	// bad marks the pages that failed level 1; later levels skip them.
	bad [7][]bool
	// lsn is each page's page LSN (0 for an all-zero or failed page).
	lsn [7][]uint64

	hdr   pagefile.FileHeader
	hdrOK bool
	ctl   wal.Control
	ctlOK bool
	log   walInfo

	redo *redoState
	s2   *structure
	s3   *crossref

	scratch page
}

// newChecker returns the checker of one Check.
func newChecker(ctx context.Context, in Input, level Level) *checker {
	return &checker{ctx: ctx, in: in, level: level, rep: &Report{Level: level}, cur: LevelChecksum}
}

// close releases the data files.
func (c *checker) close() {
	for i, f := range c.files {
		if f != nil {
			_ = f.Close() // read-only handle: a close error loses nothing
			c.files[i] = nil
		}
	}
}

// tick checks ctx every ctxEvery calls.
func (c *checker) tick() error {
	c.steps++
	if c.steps%ctxEvery == 0 {
		return c.ctx.Err()
	}
	return nil
}

// fileName returns the Finding.File of data file k.
func fileName(k pagefile.FileKind) string { return pagefile.PagesDir + "/" + k.String() }

// add records a finding of the running level.
func (c *checker) add(kind Kind, file string, pg uint64, off int64, format string, args ...any) {
	if kind.Benign() {
		c.benign++
		if c.benign > maxBenign {
			return
		}
	}
	if len(c.rep.Findings) >= MaxFindings {
		c.rep.Truncated = true
		return
	}
	c.rep.Findings = append(c.rep.Findings, Finding{
		Level: c.cur, File: file, Page: pg, Offset: off, Kind: kind, Detail: fmt.Sprintf(format, args...),
	})
}

// addPage records a finding located in page pg of data file k.
func (c *checker) addPage(kind Kind, k pagefile.FileKind, pg uint64, off int64, format string, args ...any) {
	c.add(kind, fileName(k), pg, off, format, args...)
}

// openData opens the data file of kind k read-only and records its page
// count. A missing file is a finding; any other error is returned.
func (c *checker) openData(k pagefile.FileKind) error {
	p := filepath.Join(c.in.Dir, pagefile.PagesDir, k.String())
	f, err := c.in.FS.OpenFile(p, os.O_RDONLY, pagefile.Buffered)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			c.add(KindFile, fileName(k), NoPage, -1, "data file missing")
			return nil
		}
		return fmt.Errorf("storecheck: open %s: %w", p, err)
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close() // the stat error is the result
		return fmt.Errorf("storecheck: stat %s: %w", p, err)
	}
	size := st.Size()
	if size < 0 {
		_ = f.Close() // the size error is the result
		return fmt.Errorf("storecheck: %s reports a negative size", p)
	}
	if size%pageSize != 0 {
		c.add(KindFile, fileName(k), NoPage, -1, "file size %d is not a multiple of the page size", size)
	}
	c.files[k] = f
	c.size[k] = size
	n := (uint64(size) + pageSize - 1) / pageSize
	c.pages[k] = n
	c.types[k] = make([]pagefile.PageType, n)
	c.bad[k] = make([]bool, n)
	c.lsn[k] = make([]uint64, n)
	return nil
}

// readPage reads page pg of file k into dst: the redo overlay's image when
// the WAL tail changed the page, else the file's. A page at or beyond the end
// of the file reads as all-zero (§1.8).
func (c *checker) readPage(k pagefile.FileKind, pg uint64, dst *page) error {
	if c.redo != nil {
		if p, ok := c.redo.pages[pageKey{k, pg}]; ok {
			*dst = *p
			return nil
		}
	}
	return c.readDisk(k, pg, dst)
}

// readDisk reads page pg of file k from the file into dst. A page at or
// beyond the end of the file reads as all-zero (§1.8); the missing tail of a
// partial last page reads as zero.
func (c *checker) readDisk(k pagefile.FileKind, pg uint64, dst *page) error {
	if c.files[k] == nil || pg >= (uint64(c.size[k])+pageSize-1)/pageSize { //nolint:gosec // G115: size is not negative
		clear(dst[:])
		return nil
	}
	off := int64(pg) * pageSize //nolint:gosec // G115: pg is below the file's page count
	n, err := c.files[k].ReadAt(dst[:], off)
	if err != nil {
		if !errors.Is(err, io.EOF) || off+int64(n) != c.size[k] {
			return fmt.Errorf("storecheck: read %s page %d: %w", fileName(k), pg, err)
		}
		clear(dst[n:])
	}
	return nil
}

// usable reports whether page pg of file k exists and passed level 1.
func (c *checker) usable(k pagefile.FileKind, pg uint64) bool {
	return c.files[k] != nil && pg < c.pages[k] && !c.bad[k][pg]
}

// typeOf returns the validated type of page pg of file k; PageTypeNone for
// an all-zero, absent or failed page.
func (c *checker) typeOf(k pagefile.FileKind, pg uint64) pagefile.PageType {
	if !c.usable(k, pg) {
		return pagefile.PageTypeNone
	}
	return c.types[k][pg]
}

// logFS adapts the WAL seam to the read-only surface of wal.OpenLogFS.
type logFS struct{ fs WALFS }

// Open opens path read-only.
func (l logFS) Open(path string) (io.ReadCloser, error) {
	f, err := l.fs.OpenFile(path, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// ReadDir lists dir.
func (l logFS) ReadDir(dir string) ([]string, error) { return l.fs.ReadDir(dir) }
