package pagecache

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestCheckpointBeginsWhileALargeRecordIsBuilt: a checkpoint that begins between the build of
// a record above half of the WAL buffer and its reservation makes the logger build the record
// again, with an image of the page (rmp #4060). The log holds the record once. Layer: short.
func TestCheckpointBeginsWhileALargeRecordIsBuilt(t *testing.T) {
	testfw.Begin(t)
	e := t3479NewEnv(t, 4, func(w *wal.Writer) WALGate { return w })
	f, err := e.pager.NewPage(context.Background(), pagefile.FileKindNodes, 1)
	if err != nil {
		t.Fatal(err)
	}
	var buf LogBuffer
	if _, err := e.change(t, &buf, nil, f, 1, false); err != nil { // the image after the open
		t.Fatal(err)
	}
	built := 0
	fault := func() {
		built++
		if built == 1 {
			if _, err := e.w.BeginCheckpoint(); err != nil {
				t.Error(err)
			}
		}
	}
	e.log.logFault.Store(&fault)
	e.log.BeginChange(f)
	var o wal.OpBuffer
	o.Hdr(72, pagefile.PageSize, 0)
	ops, err := o.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	main := make([]byte, wal.MinBufferBytes/2+1)
	lsn, err := e.log.LogWith(nil, &buf, &PageRecord{Type: wal.RecCommit, TxID: 1, Main: main, Changes: []PageChange{{Frame: f, Ops: ops}}})
	e.log.logFault.Store(nil)
	if err != nil {
		t.Fatal(err)
	}
	if built != 2 {
		t.Errorf("the record was built %d times, want 2", built)
	}
	if got := e.arena.Words(f)[0]; got != uint64(lsn) {
		t.Errorf("page LSN %d, want %d", got, lsn)
	}
	if cap(buf.rec) > wal.MaxSMORecordBytes {
		t.Errorf("the log buffer keeps %d bytes", cap(buf.rec))
	}
	e.frames.ExclusiveRelease(f)
	if err := e.w.SyncGroup(lsn); err != nil {
		t.Fatal(err)
	}
	if err := e.w.Close(); err != nil {
		t.Fatal(err)
	}
	blocks := t3479Blocks(t, e.walDir)
	if len(blocks) != 2 || blocks[1].Image == nil {
		t.Errorf("the log holds %d records, the last with an image: %v", len(blocks), len(blocks) > 0 && blocks[len(blocks)-1].Image != nil)
	}
}
