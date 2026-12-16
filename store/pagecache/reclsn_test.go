package pagecache

import (
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestRecLSNBoundsFirstDirtyingRecord is the recLSN criterion against the real
// paged WAL: the recLSN a clean frame receives (PageLogger.BeginChange, the
// WAL insert position read before the record is reserved) is at or below the
// start of the first record that dirties the page — even when another record
// is appended in between — so a redo from MinRecLSN includes that record. A
// later change keeps the recLSN, and the write-back through the real WAL gate
// makes the WAL durable up to the page LSN before the page is written.
func TestRecLSNBoundsFirstDirtyingRecord(t *testing.T) {
	w, err := wal.OpenWithOptions(filepath.Join(t.TempDir(), "wal"), wal.Options{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := w.Close(); err != nil {
			t.Error(err)
		}
	}()
	c := newCache(t, cacheOpts{frames: 4})
	p, err := NewPager(&PagerConfig{
		Arena: c.arena, Frames: c.frames, Pages: c.pages, Source: c.ev, WAL: w,
		Files: map[pagefile.FileKind]pagefile.File{kNodes: c.file},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	l, err := NewPageLogger(c.arena, c.frames, w)
	if err != nil {
		t.Fatal(err)
	}
	ctx := ctxT(t)
	sysMain := wal.AppendSysMain(nil, wal.SysTokenCreate, nil)
	other, err := wal.EncodeRecord(nil, &wal.Record{Type: wal.RecSys, Main: sysMain})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.AppendRecord(other); err != nil { // the log does not start empty
		t.Fatal(err)
	}

	f, err := p.NewPage(ctx, kNodes, 9)
	if err != nil {
		t.Fatal(err)
	}
	before := uint64(w.InsertPos())
	if !l.BeginChange(f) {
		t.Fatal("BeginChange on a clean frame reported dirty")
	}
	rec, ok := c.frames.RecLSN(f)
	if !ok || rec < before {
		t.Fatalf("recLSN %d (dirty %v), insert position before it %d", rec, ok, before)
	}
	// A concurrent writer's record lands between the dirtying and the log.
	if _, err := w.AppendRecord(other); err != nil {
		t.Fatal(err)
	}
	firstStart := uint64(w.InsertPos()) // where the dirtying record starts
	var buf LogBuffer
	h := pagefile.PageHeader{Type: pagefile.PageTypeNodeRecords, FormatVersion: pagefile.PageFormatVersion}
	hw := h.Words()
	c.arena.StoreWords(f, 0, hw[:])
	lsn1, err := l.Log(&buf, &PageRecord{Type: wal.RecSys, Main: sysMain, Changes: []PageChange{{Frame: f}}})
	if err != nil {
		t.Fatal(err)
	}
	if rec > firstStart {
		t.Fatalf("recLSN %d above the start %d of the first dirtying record: redo from MinRecLSN would skip it", rec, firstStart)
	}
	if uint64(lsn1) <= firstStart || c.word(f, 0) != uint64(lsn1) {
		t.Fatalf("page LSN %d, record LSN %d, start %d", c.word(f, 0), lsn1, firstStart)
	}
	// A second change keeps the first recLSN.
	if l.BeginChange(f) {
		t.Fatal("BeginChange on a dirty frame reported clean")
	}
	lsn2, err := l.Log(&buf, &PageRecord{Type: wal.RecSys, Main: sysMain, Changes: []PageChange{{Frame: f}}})
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := c.frames.RecLSN(f); r != rec {
		t.Fatalf("recLSN moved from %d to %d", rec, r)
	}
	if m, _ := c.frames.MinRecLSN(); m != rec {
		t.Fatalf("MinRecLSN %d, want %d", m, rec)
	}
	c.frames.ExclusiveRelease(f)
	if err := p.WriteBack(ctx, f); err != nil {
		t.Fatal(err)
	}
	if d := w.DurablePos(); d < lsn2 {
		t.Fatalf("page written with LSN %d while the WAL is durable to %d", lsn2, d)
	}
	if c.frames.State(f).Dirty() {
		t.Fatal("frame dirty after write-back")
	}
	if got, _ := pagefile.DecodeHeader(c.file.page(9)[:]); got.LSN != uint64(lsn2) {
		t.Fatalf("written page LSN %d, want %d", got.LSN, lsn2)
	}
	if s := l.Stats(); s.Images == 0 {
		t.Logf("FPI stats %+v", s)
	}
}
