package pagefile

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc64"
	"io"
)

// MixedFilesError reports files of one store that do not belong together: a data file
// older than the WAL control file, or a page newer than the end of the log. A copy of a
// store that was open, or a restore of single files, gives such a directory. The store is
// not opened, and nothing was changed. It satisfies errors.Is(err, [ErrCorrupt]).
//
// Concurrency: read-only once returned, and safe for concurrent use.
type MixedFilesError struct {
	// File is the data file.
	File FileKind
	// Seq is the checkpoint of the file, and ControlSeq that of the control file.
	Seq, ControlSeq uint64
	// Page is the page that is newer than the log; 0 when a stamp tells.
	Page uint64
	// Reason says what does not fit.
	Reason string
}

func (e *MixedFilesError) Error() string {
	where := e.File.String()
	if e.Page != 0 {
		where += fmt.Sprintf(" page %d", e.Page)
	}
	return fmt.Sprintf("pagefile: the files of the store do not belong together: %s (checkpoint %d, control file %d): %s", where, e.Seq, e.ControlSeq, e.Reason)
}

// Is reports whether target is [ErrCorrupt].
func (e *MixedFilesError) Is(target error) bool { return target == ErrCorrupt }

// ErrSharedFiles is wrapped by every [*SharedFilesError].
var ErrSharedFiles = errors.New("pagefile: a file of the store has more than one link")

// SharedFilesError reports a file of the store that has a second hard link. The store
// writes its files in place, so two directories would spoil each other. The store is not
// opened: copy the data instead of linking it, or remove the other link. It wraps
// [ErrSharedFiles].
//
// Concurrency: read-only once returned, and safe for concurrent use.
type SharedFilesError struct {
	Path  string
	Links uint64
}

func (e *SharedFilesError) Error() string {
	return fmt.Sprintf("%v: %s has %d", ErrSharedFiles, e.Path, e.Links)
}

// Unwrap returns [ErrSharedFiles].
func (e *SharedFilesError) Unwrap() error { return ErrSharedFiles }

// CheckStamps checks that every data file is at least as new as checkpoint seq, the one
// the control file names, whose redo point is redoPos, in the history lineage (§5.5). It
// returns the highest redo point that a stamp proves: the log was durable to there.
func (d *DataFiles) CheckStamps(lineage, seq, redoPos uint64) (proved uint64, by FileKind, err error) {
	for _, k := range FileKinds() {
		mixed := &MixedFilesError{File: k, ControlSeq: seq}
		var low *Stamp
		for i := range d.stamps[k] {
			s := &d.stamps[k][i]
			if !d.stamped[k][i] || s.Lineage != lineage {
				continue
			}
			mixed.Seq = max(mixed.Seq, s.Seq)
			if s.RedoPos > proved || by == 0 {
				proved, by = s.RedoPos, k
			}
			if s.Seq >= seq && (low == nil || s.Seq < low.Seq) {
				low = s
			}
		}
		if low == nil {
			mixed.Reason = "the file is older than the last checkpoint, or of another copy of the store"
			return 0, 0, mixed
		}
		if low.RedoPos < redoPos {
			mixed.Seq, mixed.Reason = low.Seq, fmt.Sprintf("its redo point %d is below %d", low.RedoPos, redoPos)
			return 0, 0, mixed
		}
		fi, err := d.files[k].Stat()
		if err != nil {
			return 0, 0, fmt.Errorf("pagefile: open %s: %w: %w", k, ErrIOFailure, err)
		}
		if pagesOf(fi.Size()) < low.FilePages {
			mixed.Seq = low.Seq
			mixed.Reason = fmt.Sprintf("the file has %d pages, and had %d at that checkpoint: its end is lost", pagesOf(fi.Size()), low.FilePages)
			return 0, 0, mixed
		}
	}
	return proved, by, nil
}

// WriteStamp records in page 0 of file k that every change below redoPos has been written
// to it, for checkpoint seq of the history lineage. The caller has made the log durable to
// redoPos, and fsyncs the file afterwards. It writes only the block of slot seq mod 2:
// neither the header nor the stamp of the checkpoint before.
func (d *DataFiles) WriteStamp(k FileKind, seq, lineage, redoPos uint64) error {
	f := d.File(k)
	if f == nil {
		return fmt.Errorf("pagefile: stamp %s: %w", k, errInvalidFileKind)
	}
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("pagefile: stamp %s: %w: %w", k, ErrIOFailure, err)
	}
	block := (*[StampBlockBytes]byte)(alignedPage()[:StampBlockBytes])
	EncodeStamp(Stamp{
		Kind: k, StoreID: d.header.StoreID, Lineage: lineage, Seq: seq, RedoPos: redoPos,
		FilePages: uint64(fi.Size()) / PageSize, //nolint:gosec // G115: a size is not negative
	}, block)
	if _, err := f.WriteAt(block[:], StampOffset(seq)); err != nil {
		return fmt.Errorf("pagefile: stamp %s: %w: %w", k, ErrIOFailure, err)
	}
	return nil
}

// PageRef names a page of a data file. It is a plain value.
//
// Concurrency: a plain value, safe for concurrent reads when no goroutine modifies it.
type PageRef struct {
	Kind FileKind
	Page uint64
}

// maxBadPages bounds the damaged pages [DataFiles.ScanCopy] remembers.
const maxBadPages = 65536

// ScanCopy reads every page of every data file, as the first open of a copy must before
// redo (§5.6): the copy may have been taken while the store was open. A page whose LSN is
// above end, the end of the log, holds changes that nothing else knows, and fails with a
// *[MixedFilesError]. A page with a wrong checksum may have been torn by the copy; redo
// must rebuild it, so it is returned in bad. A page of zeros is accepted: redo may still
// initialise it. progress, when not nil, is called with the pages read since its last
// call.
func (d *DataFiles) ScanCopy(ctx context.Context, end uint64, progress func(pages uint64)) (bad []PageRef, err error) {
	const batch = 64
	page := alignedPage()
	seed := SeedOf(d.header.StoreID)
	for _, k := range FileKinds() {
		f := d.files[k]
		n := uint64(0)
		// Page 0 was read at the open; it must be the same still.
		if _, err := f.ReadAt(page[:], 0); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("pagefile: check copy: read %s page 0: %w: %w", k, ErrIOFailure, err)
		}
		if h, err := DecodeFileHeader(page, k); err != nil || h.StoreID != d.header.StoreID {
			return nil, errors.Join(corrupt(k, 0, "the header changed while the copy was read"), err)
		}
		if stamps, ok, err := DecodeStamps(page, k, d.header.StoreID); err != nil || stamps != d.stamps[k] || ok != d.stamped[k] {
			return nil, errors.Join(corrupt(k, 0, "the checkpoint stamps changed while the copy was read"), err)
		}
		sums := newPieceSums()
		sums.add(0, page, false)
		for p := uint64(1); ; p++ {
			if p%batch == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if progress != nil {
					progress(n)
				}
				n = 0
			}
			got, err := f.ReadAt(page[:], int64(p)*PageSize)
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("pagefile: check copy: read %s page %d: %w: %w", k, p, ErrIOFailure, err)
			}
			if got == 0 {
				break
			}
			n++
			clear(page[got:])
			empty, verr := VerifyCRC(page, p, k, seed)
			sums.add(p, page, verr != nil)
			switch {
			case verr != nil:
				if len(bad) == maxBadPages {
					return nil, fmt.Errorf("pagefile: check copy: more than %d damaged pages: %w", maxBadPages, verr)
				}
				bad = append(bad, PageRef{Kind: k, Page: p})
			case empty:
			default:
				h, err := DecodeHeader(page[:])
				if err != nil {
					return nil, err
				}
				if h.LSN > end {
					return nil, &MixedFilesError{File: k, Page: p, Reason: fmt.Sprintf("the page has LSN %d, and the log ends at %d", h.LSN, end)}
				}
			}
			if got < PageSize {
				break
			}
		}
		if progress != nil && n > 0 {
			progress(n)
		}
		d.digests[k] = sums.done
	}
	return bad, nil
}

// rewritePages is the piece that [DataFiles.Rewrite] makes durable at a time: 256 MiB.
const rewritePages = 256 << 20 / PageSize

// pieceSums builds one checksum for each piece of a file, over the header of each page, which
// holds the checksum of the page, and whether that is right; and over the whole of page 0.
type pieceSums struct {
	sum  hash.Hash64
	done []uint64 // of the pieces so far, the last one included
}

func newPieceSums() *pieceSums {
	return &pieceSums{sum: crc64.New(crc64.MakeTable(crc64.ECMA))}
}

// add adds page p, the one after the last one added.
func (s *pieceSums) add(p uint64, page *[PageSize]byte, damaged bool) {
	if len(s.done) == 0 || p%rewritePages == 0 {
		s.sum.Reset()
		s.done = append(s.done, 0)
	}
	b := page[:PageHeaderBytes]
	if p == 0 {
		b = page[:]
	}
	_, _ = s.sum.Write(b) // a hash returns no error
	if damaged {
		_, _ = s.sum.Write([]byte{1})
	}
	s.done[len(s.done)-1] = s.sum.Sum64()
}

// Digest returns a checksum of file k as the last [DataFiles.ScanCopy] read it. Another open of
// the same files gives the same one while no page has changed.
func (d *DataFiles) Digest(k FileKind) uint64 {
	sum := crc64.New(crc64.MakeTable(crc64.ECMA))
	for _, piece := range d.digests[k] {
		_, _ = sum.Write(binary.LittleEndian.AppendUint64(nil, piece)) // as above
	}
	return sum.Sum64()
}

// Rewrite writes the pages of file k from page from on again, each as it reads it, and fsyncs
// them in pieces of rewritePages; done is called with the first page not yet durable after each
// piece. from is 0 or such a page. The pages an earlier fsync could not write are clean in the
// cache of the operating system, and no later fsync writes them: only this makes them dirty
// again (rmp #4050, #4054).
//
// Such a page can leave the cache at any moment, and a read then gives what the disk holds: an
// older page, or zeros, which both look sound. So each piece is compared with what
// [DataFiles.ScanCopy] read before it counts as durable. When they differ, the page is on no
// disk any more: a *[CorruptError], and the next ScanCopy gives another [DataFiles.Digest].
func (d *DataFiles) Rewrite(ctx context.Context, k FileKind, from uint64, done func(next uint64) error) error {
	f, page, seed := d.files[k], alignedPage(), SeedOf(d.header.StoreID)
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("pagefile: write %s again: %w: %w", k, ErrIOFailure, err)
	}
	end := pagesOf(fi.Size())
	for p := from; p < end; {
		start, sums := p, newPieceSums()
		for stop := min(p+rewritePages, end); p < stop; p++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			clear(page[:])
			got, err := f.ReadAt(page[:], int64(p)*PageSize) //nolint:gosec // G115: p is below the size of the file
			if err != nil && !errors.Is(err, io.EOF) {
				return fmt.Errorf("pagefile: write %s again: read page %d: %w: %w", k, p, ErrIOFailure, err)
			}
			damaged := false
			if p > 0 {
				_, verr := VerifyCRC(page, p, k, seed)
				damaged = verr != nil
			}
			sums.add(p, page, damaged)
			if _, err := f.WriteAt(page[:got], int64(p)*PageSize); err != nil { //nolint:gosec // G115: as above
				return fmt.Errorf("pagefile: write %s again: page %d: %w: %w", k, p, ErrIOFailure, WrapDiskFull(err))
			}
		}
		if i := start / rewritePages; start%rewritePages != 0 || i >= uint64(len(d.digests[k])) || sums.done[0] != d.digests[k][i] {
			return corrupt(k, start, "a page from here on is not what the check of the copy read: it was lost by an fsync that failed")
		}
		if err := f.Sync(); err != nil {
			return fmt.Errorf("pagefile: write %s again: %w: %w", k, ErrIOFailure, err)
		}
		if err := done(p); err != nil {
			return err
		}
	}
	return nil
}

// checkLinks refuses a data file with more than one link.
func (d *DataFiles) checkLinks(k FileKind, path string) error {
	fi, err := d.files[k].Stat()
	if err != nil {
		return fmt.Errorf("pagefile: open %s: %w: %w", k, ErrIOFailure, err)
	}
	if n := linksOf(fi); n > 1 {
		return &SharedFilesError{Path: path, Links: n}
	}
	return nil
}
