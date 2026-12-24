package pagefile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// CopyOptions configures [DataFiles.CopyTo].
//
// Concurrency: read-only while a copy runs; its functions are called from the goroutine of the copy.
type CopyOptions struct {
	// Seq, Lineage and RedoPos go into the stamps of the copy.
	Seq, Lineage, RedoPos uint64
	// Bounds holds per file kind the value its bound slot had before the checkpoint Seq
	// began ([BoundSlot]): a page it covers must not read as zeros.
	Bounds [FileKindUndo + 1]uint64
	// Repair reads a page whose copy has a wrong checksum, because a write of it was
	// going on, from the page cache. It stops the store when the page is damaged.
	Repair func(ctx context.Context, k FileKind, pageNo uint64, dst *[PageSize]byte) error
	// Wait, when not nil, is called with the bytes of a page before it is read.
	Wait func(n int64) error
}

// CopyTo copies the data files into a new [PagesDir] in storeDir while the store is in
// use, and makes them durable. It returns the bytes read. The copy is right only together
// with the log from RedoPos to a position reached after CopyTo returned: a page that
// changed meanwhile is rebuilt from it.
func (d *DataFiles) CopyTo(ctx context.Context, storeDir string, o *CopyOptions) (int64, error) {
	dir := filepath.Join(storeDir, PagesDir)
	if err := d.fsys.MkdirAll(dir); err != nil {
		return 0, fmt.Errorf("pagefile: copy: %w", err)
	}
	total := int64(0)
	for _, k := range FileKinds() {
		n, err := d.copyFile(ctx, k, filepath.Join(dir, k.String()), o)
		total += n
		if err != nil {
			return total, err
		}
	}
	for _, p := range []string{dir, storeDir} {
		if err := d.fsys.SyncDir(p); err != nil {
			return total, fmt.Errorf("pagefile: copy: sync %s: %w", p, err)
		}
	}
	return total, nil
}

func (d *DataFiles) copyFile(ctx context.Context, k FileKind, path string, o *CopyOptions) (read int64, err error) {
	src := d.File(k)
	if src == nil {
		return 0, fmt.Errorf("pagefile: copy %s: %w", k, errInvalidFileKind)
	}
	fi, err := src.Stat()
	if err != nil {
		return 0, fmt.Errorf("pagefile: copy %s: %w: %w", k, ErrIOFailure, err)
	}
	pages := pagesOf(fi.Size())
	dst, err := d.fsys.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, Buffered)
	if err != nil {
		return 0, fmt.Errorf("pagefile: copy %s: %w", k, err)
	}
	defer func() {
		if cerr := dst.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("pagefile: copy %s: close: %w", k, cerr)
		}
	}()
	// The size first: a page of zeros is then left out, and a full disk shows early where
	// the file system reserves space.
	if err := dst.Truncate(int64(pages) * PageSize); err != nil { //nolint:gosec // G115: the size of a file
		return 0, fmt.Errorf("pagefile: copy %s: %w", k, WrapDiskFull(err))
	}
	page := alignedPage()
	seed := SeedOf(d.header.StoreID)
	for p := range pages {
		if err := ctx.Err(); err != nil {
			return read, err
		}
		if o.Wait != nil {
			if err := o.Wait(PageSize); err != nil {
				return read, err
			}
		}
		off := int64(p) * PageSize
		n, err := src.ReadAt(page[:], off)
		clear(page[n:])
		if err != nil && !errors.Is(err, io.EOF) {
			return read, fmt.Errorf("pagefile: copy %s: read page %d: %w: %w", k, p, ErrIOFailure, err)
		}
		read += PageSize
		if p == 0 {
			// The header, which nobody writes, and one stamp for the copy.
			clear(page[HeaderBlockBytes:])
			at := StampOffset(o.Seq)
			EncodeStamp(Stamp{Kind: k, StoreID: d.header.StoreID, Lineage: o.Lineage, Seq: o.Seq, RedoPos: o.RedoPos, FilePages: pages},
				(*[StampBlockBytes]byte)(page[at:]))
		} else {
			empty, err := VerifyCRC(page, p, k, seed)
			switch {
			case errors.Is(err, ErrCorrupt):
				if err := o.Repair(ctx, k, p, page); err != nil {
					return read, fmt.Errorf("pagefile: copy %s: page %d: %w", k, p, err)
				}
				if IsZeroPage(page) {
					continue
				}
				SetCRC(page, p, k, seed)
			case err != nil:
				return read, err
			case empty:
				if MustBeWritten(k, p, o.Bounds[k]) {
					return read, corrupt(k, p, "page is all-zero, but it was written: the file has lost it")
				}
				continue
			}
		}
		if _, err := dst.WriteAt(page[:], off); err != nil {
			return read, fmt.Errorf("pagefile: copy %s: write page %d: %w", k, p, WrapDiskFull(err))
		}
	}
	if err := dst.Sync(); err != nil {
		return read, fmt.Errorf("pagefile: copy %s: fsync: %w: %w", k, ErrIOFailure, err)
	}
	return read, nil
}

// Size returns the bytes of all data files.
func (d *DataFiles) Size() (int64, error) {
	total := int64(0)
	for _, k := range FileKinds() {
		fi, err := d.files[k].Stat()
		if err != nil {
			return 0, fmt.Errorf("pagefile: size of %s: %w: %w", k, ErrIOFailure, err)
		}
		total += fi.Size()
	}
	return total, nil
}

// RemoveCopy removes the files that [DataFiles.CopyTo] made in storeDir.
func (d *DataFiles) RemoveCopy(storeDir string) error {
	return removeDataDir(d.fsys, filepath.Join(storeDir, PagesDir))
}
