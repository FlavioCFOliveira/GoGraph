package wal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestFirstFrameCorruptionIsUncleanTail is the regression test of rmp #3730:
// a bit flip in the payload of the first frame of the segment that holds the
// oldest retained position is a checksum failure, which the format classifies
// as an unclean tail (ADR-004, docs/persistence.md §3), not as missing
// segments. The reader opens the log and stops at that frame with
// ErrCRCMismatch, and a RefuseUncleanTail open fails with a
// *UncleanTailError, before it changes any file. At the parent commit the
// listing refused the log with ErrSegmentGap in every row except
// reclaimed/v4.
func TestFirstFrameCorruptionIsUncleanTail(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		name     string
		version  uint16
		reclaimd bool // checkpoint and reclaim first: OR is the first frame of a later segment
	}{
		{"first-segment/v4", CurrentVersion, false},
		{"first-segment/v5", PagedVersion, false},
		{"reclaimed/v4", CurrentVersion, true},
		{"reclaimed/v5", PagedVersion, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			walPath := filepath.Join(env.TempDir(), "wal")
			opts := Options{SegmentSize: MinSegmentSize, FrameVersion: tc.version}
			w, err := OpenWithOptions(walPath, opts)
			if err != nil {
				t.Fatal(err)
			}
			for i := range 80 { // 80 frames of 32 KiB: three 1 MiB segments
				var mark int64
				if tc.version == PagedVersion {
					mark, err = w.AppendRecord(v5SysRecord(t, uint64(i), 32<<10))
				} else {
					mark, err = w.AppendRun(func(emit func([]byte) error) error { return emit(bytes.Repeat([]byte{0xA7}, 32<<10)) })
				}
				if err != nil {
					t.Fatalf("append %d: %v", i, err)
				}
				if err := w.SyncGroup(mark); err != nil {
					t.Fatalf("SyncGroup %d: %v", i, err)
				}
			}
			if tc.reclaimd {
				checkpointAndReclaim(t, w)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			segs := segmentPaths(t, walPath)
			if len(segs) == 0 {
				t.Fatal("no segment")
			}
			flipFirstFramePayload(t, env, segs[0])

			lg, err := OpenLogFSWithOptions(osLogFS{}, walPath, LogOptions{FrameVersion: tc.version})
			if err != nil {
				t.Fatalf("OpenLog of a log whose first retained frame is corrupt: %v, want the open to succeed and the scan to stop at the frame", err)
			}
			n := 0
			for range lg.Frames() {
				n++
			}
			if tail := lg.TailError(); n != 0 || !errors.Is(tail, ErrCRCMismatch) {
				t.Fatalf("scan: %d frames, tail %v; want 0 frames and ErrCRCMismatch", n, tail)
			}
			if err := lg.Close(); err != nil {
				t.Fatal(err)
			}

			before := walFiles(t, walPath)
			opts.RefuseUncleanTail = true
			w2, err := OpenWithOptions(walPath, opts)
			if err == nil {
				_ = w2.Close() // the open must fail; Close only releases the writer
				t.Fatal("RefuseUncleanTail accepted a log whose first retained frame is corrupt")
			}
			var ute *UncleanTailError
			if !errors.As(err, &ute) || !errors.Is(err, ErrUncleanTail) || !errors.Is(err, ErrCRCMismatch) || errors.Is(err, ErrSegmentGap) {
				t.Fatalf("RefuseUncleanTail open: %v, want a *UncleanTailError wrapping ErrUncleanTail and ErrCRCMismatch", err)
			}
			if after := walFiles(t, walPath); !equalFiles(before, after) {
				t.Fatal("the refused open changed the log files (storage format §15.7: refused without a write)")
			}
		})
	}
}

// TestTornFirstFrameAfterCheckpointStaysRefused is the control of the paged
// case of rmp #3730: after a checkpoint has reclaimed the prefix, a torn first
// frame in the only retained segment of a v5 log is not a benign torn tail
// (the frame was durable before the checkpoint was recorded), so the listing
// keeps refusing the log with ErrSegmentGap instead of streaming it as an
// empty log.
func TestTornFirstFrameAfterCheckpointStaysRefused(t *testing.T) {
	env := testfw.Begin(t)
	walPath := filepath.Join(env.TempDir(), "wal")
	w, err := OpenWithOptions(walPath, Options{SegmentSize: MinSegmentSize, FrameVersion: PagedVersion})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 80 {
		mark, err := w.AppendRecord(v5SysRecord(t, uint64(i), 32<<10))
		if err != nil {
			t.Fatal(err)
		}
		if err := w.SyncGroup(mark); err != nil {
			t.Fatal(err)
		}
	}
	checkpointAndReclaim(t, w)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	segs := segmentPaths(t, walPath)
	if len(segs) == 0 {
		t.Fatal("no segment")
	}
	// Truncate the oldest retained segment inside its first frame.
	cut := int64(segHeaderSize + PagedHeaderSize + 1 + env.Rand().IntN(1024))
	if err := os.Truncate(segs[0], cut); err != nil {
		t.Fatal(err)
	}
	for _, p := range segs[1:] { // later segments would make the torn frame a non-tail tear
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := OpenLogFSWithOptions(osLogFS{}, walPath, LogOptions{FrameVersion: PagedVersion}); !errors.Is(err, ErrSegmentGap) {
		t.Fatalf("OpenLog = %v, want ErrSegmentGap", err)
	}
}

// checkpointAndReclaim records a checkpoint at the durable end of w's log (a
// v5 writer raises its FPI horizon there first, as the paged checkpoint does)
// and reclaims the segments below it.
func checkpointAndReclaim(t *testing.T, w *Writer) {
	t.Helper()
	redo := w.DurableOffset()
	if w.FrameVersion() == PagedVersion {
		p0, err := w.BeginCheckpoint()
		if err != nil {
			t.Fatal(err)
		}
		redo = p0
	}
	if err := w.MarkCheckpoint(redo, redo); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ReclaimSegments(); err != nil {
		t.Fatal(err)
	}
}

// flipFirstFramePayload flips one random bit of a random payload byte of the
// first frame of segment path.
func flipFirstFramePayload(t *testing.T, env *testfw.Env, path string) {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: a segment under the test's own temporary directory.
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < segHeaderSize+PagedHeaderSize {
		t.Fatalf("segment %s holds no frame (%d bytes)", path, len(b))
	}
	plen := int(binary.LittleEndian.Uint32(b[segHeaderSize+8:]))
	if plen == 0 || segHeaderSize+PagedHeaderSize+plen > len(b) {
		t.Fatalf("segment %s: first frame payload length %d", path, plen)
	}
	r := env.Rand()
	off := segHeaderSize + PagedHeaderSize + r.IntN(plen-PagedHeaderSize) // inside the payload of either version
	b[off] ^= 1 << r.UintN(8)
	if err := os.WriteFile(path, b, 0o600); err != nil { //nolint:gosec // G703: path is a segment under the test's own temporary directory.
		t.Fatal(err)
	}
	env.Logf("flipped a bit of %s at offset %d (first frame payload %d bytes)", filepath.Base(path), off, plen)
}

// walFiles returns the bytes of every file under the log's directory.
func walFiles(t *testing.T, walPath string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(filepath.Dir(walPath), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: files under the test's own temporary directory.
		out[p] = b
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// equalFiles reports whether a and b hold the same paths with the same bytes.
func equalFiles(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for p, x := range a {
		if y, ok := b[p]; !ok || !bytes.Equal(x, y) {
			return false
		}
	}
	return true
}
