package recovery

// Unit tests of the undo-stream coverage recovery derives after redo (rmp
// #3740, storage format §13.2): streamsNeeded over a fake undo.bin, and
// txTables, the choice between the built and the static transaction tables.

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// fakeUndo is an undo.bin of in-memory pages; absent pages read as zero.
type fakeUndo struct {
	pages map[uint64]*[pagefile.PageSize / 8]uint64
	err   error // returned by every read when set
}

func newFakeUndo() *fakeUndo {
	return &fakeUndo{pages: map[uint64]*[pagefile.PageSize / 8]uint64{}}
}

// read is the fake's pageReader.
func (f *fakeUndo) read(_ context.Context, page uint64, img *[pagefile.PageSize / 8]uint64) error {
	if f.err != nil {
		return f.err
	}
	if p, ok := f.pages[page]; ok {
		*img = *p
		return nil
	}
	*img = [pagefile.PageSize / 8]uint64{}
	if page >= undo.DirFirstPage && page <= undo.DirLastPage {
		w := pagefile.PageHeader{Type: pagefile.PageTypeUndoDirectory, Owner: page - undo.DirFirstPage}.Words()
		copy(img[:4], w[:]) // written at creation
	}
	return nil
}

// page returns page, creating it zeroed.
func (f *fakeUndo) page(n uint64) *[pagefile.PageSize / 8]uint64 {
	p, ok := f.pages[n]
	if !ok {
		p = new([pagefile.PageSize / 8]uint64)
		f.pages[n] = p
	}
	return p
}

// setHeader writes h into page n's header words.
func (f *fakeUndo) setHeader(n uint64, h pagefile.PageHeader) {
	w := h.Words()
	copy(f.page(n)[:4], w[:])
}

// setEntry writes the directory entry of stream s, with a valid directory
// page header unless the page already has one.
func (f *fakeUndo) setEntry(s int, w [4]uint64) {
	page, off := undo.DirLocation(s)
	p := f.page(page)
	if p[0] == 0 && p[1] == 0 && p[2] == 0 && p[3] == 0 {
		f.setHeader(page, pagefile.PageHeader{Type: pagefile.PageTypeUndoDirectory, Owner: page - undo.DirFirstPage})
	}
	copy(p[off/8:off/8+4], w[:])
}

// tailPageOf is the tail page the tests give stream s.
func tailPageOf(s int) uint64 { return 1000 + uint64(s) }

// stream writes a used stream s whose head is at offset headOff of its tail
// page, whose tail page's lower is lower, and whose freeFromPage is freeFrom
// (tailPageOf(s) when the caller passes 1).
func (f *fakeUndo) stream(s int, headOff, lower uint16, freeFrom uint64) {
	tail := tailPageOf(s)
	if freeFrom == 1 {
		freeFrom = tail
	}
	f.setEntry(s, [4]uint64{uint64(undo.MakePtr(tail, headOff)), tail, 1, freeFrom})
	f.setHeader(tail, pagefile.PageHeader{Type: pagefile.PageTypeUndo, Lower: lower})
}

// TestStreamsNeeded covers each outcome of streamsNeeded: no work, losers,
// busy and drained streams, the legacy freeFromPage = 0, and every
// corruption branch (wrapping ErrPagedCorrupt) and a read error (returned
// as it is).
func TestStreamsNeeded(t *testing.T) {
	loser := func(s int) wal.ATTEntry { return wal.ATTEntry{TxID: mvcc.MakeTxID(s, 1, 0)} }
	readErr := errors.New("injected read error")
	tests := []struct {
		name    string
		build   func(f *fakeUndo)
		losers  []wal.ATTEntry
		want    int
		wantErr error
	}{
		{name: "no stream used", build: func(*fakeUndo) {}, want: 0},
		{name: "loser only", build: func(*fakeUndo) {}, losers: []wal.ATTEntry{loser(5)}, want: 6},
		{name: "busy head before the append position", build: func(f *fakeUndo) { f.stream(9, 64, 128, 1) }, want: 10},
		{name: "busy pages left to free", build: func(f *fakeUndo) { f.stream(9, 128, 128, 7) }, want: 10},
		{name: "busy head on an earlier page", build: func(f *fakeUndo) {
			f.setEntry(9, [4]uint64{uint64(undo.MakePtr(900, 64)), tailPageOf(9), 1, 900})
			f.setHeader(tailPageOf(9), pagefile.PageHeader{Type: pagefile.PageTypeUndo, Lower: 64})
		}, want: 10},
		{name: "legacy freeFromPage 0 counts busy", build: func(f *fakeUndo) { f.stream(9, 128, 128, 0) }, want: 10},
		{name: "drained stream above a busy one", build: func(f *fakeUndo) {
			f.stream(9, 128, 128, 1)
			f.stream(3, 64, 128, 1)
		}, want: 4},
		{name: "drained stream above a loser", build: func(f *fakeUndo) { f.stream(700, 256, 256, 1) }, losers: []wal.ATTEntry{loser(2)}, want: 3},
		{name: "stream in the last directory page", build: func(f *fakeUndo) { f.stream(undo.MaxStreams-1, 64, 72, 1) }, want: undo.MaxStreams},
		{name: "directory page of another type", build: func(f *fakeUndo) {
			f.setHeader(undo.DirFirstPage, pagefile.PageHeader{Type: pagefile.PageTypeUndo})
		}, wantErr: ErrPagedCorrupt},
		{name: "directory page of another owner", build: func(f *fakeUndo) {
			f.setHeader(undo.DirFirstPage+1, pagefile.PageHeader{Type: pagefile.PageTypeUndoDirectory, Owner: 0})
		}, wantErr: ErrPagedCorrupt},
		{name: "entries without a header", build: func(f *fakeUndo) {
			page, off := undo.DirLocation(4)
			f.page(page)[off/8+1] = 77
		}, wantErr: ErrPagedCorrupt},
		{name: "entry that does not decode", build: func(f *fakeUndo) {
			f.setEntry(4, [4]uint64{uint64(undo.MakePtr(50, 64)), 0, 0, 0})
		}, wantErr: ErrPagedCorrupt},
		{name: "tail page that is not an undo page", build: func(f *fakeUndo) {
			f.stream(9, 128, 128, 1)
			f.setHeader(tailPageOf(9), pagefile.PageHeader{Type: pagefile.PageTypeUndoDirectory, Lower: 128})
		}, wantErr: ErrPagedCorrupt},
		{name: "read error", build: func(f *fakeUndo) { f.err = readErr }, wantErr: readErr},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			f := newFakeUndo()
			tc.build(f)
			got, err := streamsNeeded(t.Context(), f.read, tc.losers)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("streamsNeeded = %d, %v; want an error wrapping %v", got, err, tc.wantErr)
				}
				if !errors.Is(tc.wantErr, ErrPagedCorrupt) && errors.Is(err, ErrPagedCorrupt) {
					t.Fatalf("read error reported as corruption: %v", err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("streamsNeeded = %d, %v; want %d", got, err, tc.want)
			}
		})
	}
}

// TestTxTables covers the static tables (accepted when they cover the
// streams in use, refused with ErrPagedStreams otherwise) and the builder
// (called with the stream count; its error wrapped; a nil result refused).
func TestTxTables(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	small, err := mvcc.NewCommitStatus(mvcc.CommitStatusConfig{Streams: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer small.Close()
	pool := new(undo.RollbackPool) // never used by txTables

	st, rp, err := txTables(ctx, &PagedConfig{Status: small, Rollback: pool}, 2)
	if err != nil || st != small || rp != pool {
		t.Fatalf("static tables covering the streams: %v, %v, %v", st, rp, err)
	}
	if _, _, err := txTables(ctx, &PagedConfig{Status: small, Rollback: pool}, 3); !errors.Is(err, ErrPagedStreams) {
		t.Fatalf("static table of 2 streams for 3 in use: %v, want ErrPagedStreams", err)
	}

	var asked int
	build := func(_ context.Context, n int) (*mvcc.CommitStatus, *undo.RollbackPool, error) {
		asked = n
		return small, pool, nil
	}
	if st, _, err := txTables(ctx, &PagedConfig{TxTables: build}, 2); err != nil || st != small || asked != 2 {
		t.Fatalf("builder: %v, %v, asked %d", st, err, asked)
	}
	if _, _, err := txTables(ctx, &PagedConfig{TxTables: build}, 5); !errors.Is(err, ErrPagedStreams) {
		t.Fatalf("builder returning a table too small: %v, want ErrPagedStreams", err)
	}
	boom := errors.New("builder failed")
	if _, _, err := txTables(ctx, &PagedConfig{TxTables: func(context.Context, int) (*mvcc.CommitStatus, *undo.RollbackPool, error) {
		return nil, nil, boom
	}}, 1); !errors.Is(err, boom) {
		t.Fatalf("builder error: %v, want it wrapped", err)
	}
	if _, _, err := txTables(ctx, &PagedConfig{TxTables: func(context.Context, int) (*mvcc.CommitStatus, *undo.RollbackPool, error) {
		return nil, nil, nil
	}}, 1); !errors.Is(err, ErrPagedConfig) {
		t.Fatalf("builder returning nothing: %v, want ErrPagedConfig", err)
	}
}
