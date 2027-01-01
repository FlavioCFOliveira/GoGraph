package wal

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// cutAt4125 is the file system of the operating system whose k-th read of a file ends the context.
type cutAt4125 struct {
	osWALFS
	reads, k int
	cancel   context.CancelFunc
}

type cutFile4125 struct {
	*os.File
	fs *cutAt4125
}

func (f *cutFile4125) Read(p []byte) (int, error) {
	f.fs.reads++
	if f.fs.reads == f.fs.k {
		f.fs.cancel()
	}
	return f.File.Read(p)
}

func (c *cutAt4125) OpenFile(path string, flag int) (WALFile, error) {
	f, err := c.osWALFS.OpenFile(path, flag)
	if err != nil {
		return nil, err
	}
	return &cutFile4125{File: f.(*os.File), fs: c}, nil
}

// TestOpenEndsWithTheContext_4125: a context that ends in any read of the scan fails the open with its
// error, whatever the cut read looks like, and nothing is changed: a scan that is cut must never
// pass for the end of the log.
func TestOpenEndsWithTheContext_4125(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "wal")
	opts := Options{FrameVersion: PagedVersion, RefuseUncleanTail: true}
	w, err := OpenWithOptions(base, opts)
	if err != nil {
		t.Fatal(err)
	}
	for range 40 {
		if _, err := w.AppendRecord([]byte("a record of the test")); err != nil {
			t.Fatal(err)
		}
	}
	end := w.InsertPos()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	// An end that was not synced: a frame of which a part was never written.
	seg := SegmentPath(base, 1)
	b, err := os.ReadFile(seg) //nolint:gosec // G304: a file of the test
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, make([]byte, 300<<10)...)
	if err := os.WriteFile(seg, b, 0o600); err != nil { //nolint:gosec // G703: as above
		t.Fatal(err)
	}
	cuts := 0
	for k := 1; ; k++ {
		ctx, cancel := context.WithCancel(t.Context())
		fs := &cutAt4125{k: k, cancel: cancel}
		w, err := OpenFSCtx(ctx, fs, base, opts)
		cancel()
		if err == nil { // not cut, or in the last read before the open writes
			if got := w.InsertPos(); got != end {
				t.Errorf("the log ends at %d, want %d", got, end)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			break
		}
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrUncleanTail) || errors.Is(err, ErrTornFrame) {
			t.Fatalf("read %d: %v, want the error of the context alone", k, err)
		}
		if after, err := os.ReadFile(seg); err != nil || !bytes.Equal(b, after) { //nolint:gosec // G304: as above
			t.Fatalf("read %d: the segment was changed (%v)", k, err)
		}
		cuts++
	}
	// The same for a reader of the log: it must not take the cut for the end.
	for k := 1; k <= cuts; k++ {
		ctx, cancel := context.WithCancel(t.Context())
		lg, err := OpenLogFSCtx(ctx, walLogFS{fsys: &cutAt4125{k: k, cancel: cancel}}, base, LogOptions{FrameVersion: PagedVersion})
		if err == nil {
			for range lg.Frames() {
			}
			err = lg.TailError()
		}
		if ctx.Err() != nil && (!errors.Is(err, context.Canceled) || errors.Is(err, ErrTornFrame)) {
			t.Errorf("read %d of a reader: %v, want the error of the context alone", k, err)
		}
		cancel()
	}
	if cuts < 5 {
		t.Errorf("only %d reads were cut", cuts)
	}
	t.Logf("%d reads were cut", cuts)
}

// TestSegmentLength_4125: what a reader refuses, no writer makes.
func TestSegmentLength_4125(t *testing.T) {
	base := filepath.Join(t.TempDir(), "wal")
	if _, err := OpenWithOptions(base, Options{FrameVersion: PagedVersion, SegmentSize: MaxSegmentSize + 1}); err == nil {
		t.Error("a segment size above the maximum is accepted")
	}
	w, err := OpenWithOptions(base, Options{FrameVersion: PagedVersion, SegmentSize: MaxSegmentSize})
	if err != nil {
		t.Fatal(err)
	}
	p := w.pl
	p.writeMu.Lock()
	if err := p.lockSegment(); err != nil {
		t.Fatal(err)
	}
	was := p.planSegBytes
	p.planSegBytes = maxDirectSegment - 100
	if err := p.makeRoom(101); !errors.Is(err, ErrNoRoom) {
		t.Errorf("a direct frame beyond the bound: %v, want ErrNoRoom", err)
	}
	p.planSegBytes, p.oneSegment = was, false
	p.resMu.Unlock()
	p.unlockWrite()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	// The longest that a writer can make: a full segment, a direct frame, and a buffer behind it.
	if longest := maxDirectSegment + MaxBufferBytes; longest > maxSegmentLength || MaxSegmentSize+MaxBufferBytes+maxFrameSize+PagedHeaderSize > maxDirectSegment {
		t.Errorf("a writer can make a segment of %d bytes, a reader accepts %d", longest, maxSegmentLength)
	}
	for _, tc := range []struct {
		size int64
		want error
	}{{maxSegmentLength, nil}, {maxSegmentLength + 1, ErrSegmentLength}} {
		if err := os.Truncate(SegmentPath(base, 1), tc.size); err != nil {
			t.Fatal(err)
		}
		_, err := OpenLogWithOptions(base, LogOptions{FrameVersion: PagedVersion})
		if !errors.Is(err, tc.want) || tc.want != nil && !errors.Is(err, pagefile.ErrCorrupt) {
			t.Errorf("a segment of %d bytes: %v, want %v", tc.size, err, tc.want)
		}
	}
}
