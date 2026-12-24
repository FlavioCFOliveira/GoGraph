package undo_test

// purge_txhdr_floor_3768_test.go — an absent head whose TXHDR is committed
// above the clock floor fail-stops the store (rmp #3768, storage audit of
// rmp #3755, finding F2).
//
// After a restart every head of the previous incarnation is absent from the
// commit-status table and keyed by its TXHDR commit timestamp, which recovery
// bounds: the clock floor it restores is at or above every replayed COMMIT.
// A TXHDR above the floor is therefore corruption. Accepted, it sorted after
// every live head, so its stream's history and undo pages were held for as
// long as writers kept committing.

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// TestPurge_AbsentTxHdrAboveClockFloorFailStops commits one transaction
// while purge holds every head, closes the store cleanly (the final
// checkpoint writes the TXHDR page back, so recovery redoes nothing on it),
// raises the TXHDR's commit timestamp above the clock floor on disk, and
// reopens: the purge start must fail with undo.ErrCorrupt.
func TestPurge_AbsentTxHdrAboveClockFloorFailStops(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	d := ffNewStore(t, env.Rand().Uint64())
	g, _ := ffOpen(t, d, func(p *undo.Purger) {
		undo.SetPurgeReadyFault(p, func(uint64) bool { return true }) // no head is purged
	})
	var txid uint64
	if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		_, err := tx.CreateNode(ctx, nil, nil)
		txid = tx.TxID() // assigned by the first write
		return err
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	floor := g.Components().Clock.ReadTS()
	ffCloseClean(t, g)

	forged := floor + 1<<20
	if forged >= mvcc.TxIDBase {
		t.Fatalf("forged commit timestamp %d is not a timestamp", forged)
	}
	setTxHdrCommitTS(t, d, txid, forged)

	c, err := paged.Assemble(ctx, ffDir, ffPagedOptions(d, ffOptions()))
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	err = c.Start(ctx)
	cctx, cancel := context.WithTimeout(context.Background(), ffWait)
	defer cancel()
	_ = c.Close(cctx) // the undo store has failed: an error is the expected outcome
	if cctx.Err() != nil {
		t.Fatal("Close of the failed store did not return before its deadline")
	}
	if !errors.Is(err, undo.ErrCorrupt) {
		t.Fatalf("open with a TXHDR committed at %d above the clock floor %d: error %v, want one wrapping undo.ErrCorrupt", forged, floor, err)
	}
}

// setTxHdrCommitTS finds the TXHDR of txid in undo.bin on d and sets its
// commit timestamp to ts, recomputing the page checksum (format §13.3: the
// frame word, then txid @8 and commitTS @16).
func setTxHdrCommitTS(t *testing.T, d *simdisk.Disk, txid, ts uint64) {
	t.Helper()
	path := filepath.Join(ffDir, pagefile.PagesDir, pagefile.FileKindUndo.String())
	data, err := d.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	frame := uint64(undo.KindTxHdr) | uint64(undo.TxHdrBytes)<<32
	le := binary.LittleEndian
	for pg := range uint64(len(data)) / pagefile.PageSize {
		base := pg * pagefile.PageSize
		for off := uint64(undo.PageHeaderBytes); off+undo.TxHdrBytes <= pagefile.PageSize; off += 8 {
			b := data[base+off:]
			if le.Uint64(b) != frame || le.Uint64(b[8:]) != txid {
				continue
			}
			var p [pagefile.PageSize]byte
			copy(p[:], data[base:base+pagefile.PageSize])
			le.PutUint64(p[off+16:], ts)
			pagefile.SetCRC(&p, pg, pagefile.FileKindUndo, pagefile.SeedOf(le.Uint64(data[48:])))
			h, err := d.OpenFile(path, os.O_RDWR)
			if err != nil {
				t.Fatalf("open %s: %v", path, err)
			}
			if _, err := h.Seek(int64(base), io.SeekStart); err != nil {
				t.Fatalf("seek %s: %v", path, err)
			}
			if _, err := h.Write(p[:]); err != nil {
				t.Fatalf("write %s page %d: %v", path, pg, err)
			}
			if err := h.Sync(); err != nil {
				t.Fatalf("sync %s: %v", path, err)
			}
			if err := h.Close(); err != nil {
				t.Fatalf("close %s: %v", path, err)
			}
			return
		}
	}
	t.Fatalf("no TXHDR of %#x in %s", txid, path)
}
