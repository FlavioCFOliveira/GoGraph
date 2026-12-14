package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/waltest"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// lastFramePayloadOffset returns the file offset of the first payload byte of
// the last frame in seg, a paged WAL segment: frames follow the segment
// header back to back, each a wal.HeaderSizeV2-byte header (payload length at
// header offset 8) followed by its payload. The last frame is inside the WAL
// tail a reopen scans from the last checkpoint's redo position.
func lastFramePayloadOffset(t *testing.T, seg []byte) int {
	t.Helper()
	last := -1
	for off := waltest.SegmentHeaderSize; off+wal.HeaderSizeV2 <= len(seg); {
		plen := int(binary.LittleEndian.Uint32(seg[off+8 : off+12]))
		if off+wal.HeaderSizeV2+plen > len(seg) {
			break
		}
		last = off
		off += wal.HeaderSizeV2 + plen
	}
	if last < 0 {
		t.Fatalf("WAL segment holds no complete frame (%d bytes)", len(seg))
	}
	return last + wal.HeaderSizeV2
}

// TestOpenStore_RefusesCorruptWAL is the example-level guard for task
// #1289: after a committed write, flipping a byte inside a durable WAL frame
// of the tail a reopen scans makes the open fail-stop, and the example's
// openStore helper must refuse to open the data directory for append
// rather than silently building on the damaged prefix and dropping every
// committed op past the corruption.
//
// The assertion exercises the real open path used by every subcommand
// (openStore -> store.OpenCtx, whose paged open scans the WAL tail and refuses
// a log that does not end cleanly before it writes anything). A
// clean (uncorrupted) directory is opened as a positive control so the
// harness is proven to accept a healthy WAL.
func TestOpenStore_RefusesCorruptWAL(t *testing.T) {
	dir := t.TempDir()
	if err := initEmpty(dir); err != nil {
		t.Fatalf("initEmpty: %v", err)
	}
	// Seed the canonical fixture: this commits a populated transaction to
	// the WAL through the example's own store, then closes it.
	var seedOut bytes.Buffer
	if err := runSeed(context.Background(), dir, &seedOut); err != nil {
		t.Fatalf("runSeed: %v", err)
	}

	walPath, err := waltest.TailSegmentPath(walPathOf(dir))
	if err != nil {
		t.Fatalf("locate WAL tail segment: %v", err)
	}
	raw, err := os.ReadFile(walPath) //nolint:gosec // path under t.TempDir
	if err != nil {
		t.Fatalf("read WAL: %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("seed produced an empty WAL; nothing to corrupt")
	}

	// Positive control: the un-corrupted directory must open cleanly.
	o, err := openStore(context.Background(), dir)
	if err != nil {
		t.Fatalf("openStore on a clean WAL: %v", err)
	}
	if err := o.Close(); err != nil {
		t.Fatalf("close clean store: %v", err)
	}

	// Flip a payload byte inside the last (durable) frame so its CRC32C no
	// longer validates. This is genuine corruption, not a torn tail.
	corrupt := append([]byte(nil), raw...)
	corrupt[lastFramePayloadOffset(t, corrupt)] ^= 0xFF
	if err := os.WriteFile(walPath, corrupt, 0o600); err != nil { //nolint:gosec // path under t.TempDir
		t.Fatalf("write corrupt WAL: %v", err)
	}

	_, err = openStore(context.Background(), dir)
	if err == nil {
		t.Fatal("openStore opened a corrupt WAL; it must refuse to append")
	}
	// store.OpenCtx refuses the unclean WAL before it writes anything, with
	// an error that wraps both store.ErrUncleanRecovery and the underlying CRC
	// sentinel, so callers can branch on it with errors.Is.
	if !errors.Is(err, wal.ErrCRCMismatch) {
		t.Fatalf("openStore error = %v, want it to wrap wal.ErrCRCMismatch", err)
	}
	if !strings.Contains(err.Error(), "open:") {
		t.Fatalf("openStore error = %q, want it scoped to the open path", err.Error())
	}

	// The corrupt WAL on disk must be left untouched by the refused open:
	// no new frame may have been appended.
	after, err := os.ReadFile(walPath) //nolint:gosec // path under t.TempDir
	if err != nil {
		t.Fatalf("re-read WAL: %v", err)
	}
	if len(after) != len(corrupt) {
		t.Fatalf("WAL length changed after a refused open: before=%d after=%d (must not append to a corrupt WAL)",
			len(corrupt), len(after))
	}
}
