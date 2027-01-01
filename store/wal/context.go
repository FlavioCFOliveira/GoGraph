package wal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/storefile"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// The scan of a log that somebody else made ends when its context does, and does not read more
// than a segment can hold (rmp #4125).

const (
	// maxDirectSegment is the length up to which a direct frame may make a segment grow. A
	// segment is left at its target size, [MaxSegmentSize] at most, when the next one can be
	// created; else a direct frame, of 1 GiB at most, may still go into it.
	maxDirectSegment int64 = 4 << 30
	// maxSegmentLength is the length that no segment of a [PagedVersion] log exceeds: frames that
	// go through the buffer, of [MaxBufferBytes] at most, may follow the direct one.
	maxSegmentLength = 2 * maxDirectSegment
)

// ErrSegmentLength reports a segment longer than any that a writer makes. It wraps
// [pagefile.ErrCorrupt].
var ErrSegmentLength = fmt.Errorf("wal: a segment is longer than a segment can be: %w", pagefile.ErrCorrupt)

// checkSegmentLength refuses the segment f, at path, when it is longer than a segment can be. A
// log of v0.19.0 has no such bound, because a transaction of any size lies in one segment. A file
// that does not tell its length is not judged.
func checkSegmentLength(f io.Reader, path string, fam frameFamily) error {
	s, ok := f.(interface{ Stat() (fs.FileInfo, error) })
	if !ok || fam != familyPaged {
		return nil
	}
	fi, err := s.Stat()
	if errors.Is(err, errors.ErrUnsupported) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("wal: segment %q: %w", path, err)
	}
	if fi.Size() > maxSegmentLength {
		return fmt.Errorf("%w: %s has %d bytes, at most %d", ErrSegmentLength, path, fi.Size(), maxSegmentLength)
	}
	return nil
}

// ctxLogFS is a LogFS whose files are read only while ctx has not ended.
type ctxLogFS struct {
	LogFS
	ctx context.Context //nolint:containedctx // it is the context of the one scan that this LogFS is made for
}

// withContext returns fsys, bound to ctx when that can end.
func withContext(ctx context.Context, fsys LogFS) LogFS {
	if ctx.Done() == nil {
		return fsys
	}
	return ctxLogFS{LogFS: fsys, ctx: ctx}
}

// contextErr returns the error of the context that fsys is bound to, nil when it has not ended.
func contextErr(fsys LogFS) error {
	if c, ok := fsys.(ctxLogFS); ok && c.ctx.Err() != nil {
		return fmt.Errorf("wal: read the log: %w", c.ctx.Err())
	}
	return nil
}

// Open implements [LogFS].
func (c ctxLogFS) Open(path string) (io.ReadCloser, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	rc, err := c.LogFS.Open(path)
	if err != nil {
		return nil, err
	}
	return &ctxFile{Reader: storefile.ContextReader(c.ctx, rc), file: rc}, nil
}

// Identity implements [IdentityFS] where the wrapped file system does.
func (c ctxLogFS) Identity(path string) (FileIdentity, uint64, error) {
	if ids, ok := c.LogFS.(IdentityFS); ok {
		return ids.Identity(path)
	}
	return FileIdentity{}, 0, errors.ErrUnsupported
}

// SetModTime implements [IdentityFS]; a log is read only.
func (ctxLogFS) SetModTime(string, time.Time) error { return errors.ErrUnsupported }

// ctxFile is an open file of a ctxLogFS.
type ctxFile struct {
	io.Reader
	file io.ReadCloser
}

// Seek moves in the file when the wrapped one can. Nothing was read through f before.
func (f *ctxFile) Seek(off int64, whence int) (int64, error) {
	if s, ok := f.file.(io.Seeker); ok {
		return s.Seek(off, whence)
	}
	return 0, errors.ErrUnsupported
}

// Close closes the file.
func (f *ctxFile) Close() error { return f.file.Close() }

// Stat returns the metadata of the file when the wrapped one tells it.
func (f *ctxFile) Stat() (fs.FileInfo, error) {
	if s, ok := f.file.(interface{ Stat() (fs.FileInfo, error) }); ok {
		return s.Stat()
	}
	return nil, errors.ErrUnsupported
}
