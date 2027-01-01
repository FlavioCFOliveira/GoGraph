package recovery

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// The analysis of a log whose transactions begin with a TX_BEGIN record of their own, as earlier builds log them,
// and of one in which the first undo record brings the TXHDR (rmp #4252).

// log4252 builds the records of transactions of one undo stream on one undo page, and gives them to a scan.
type log4252 struct {
	t       *testing.T
	sc      *pagedScan
	joined  bool // a TXHDR is logged with the first undo record
	pos     uint64
	lower   uint16
	image   bool // the next record carries an image of the page
	pending []byte
}

const undoPage4252 = 100 // a page of records

// bytes4252 returns an undo record of txid with the given kind and size, whose frame is right.
func bytes4252(kind undo.Kind, txid uint64, n int) []byte {
	b := make([]byte, n)
	b[0] = byte(kind)
	binary.LittleEndian.PutUint32(b[4:], uint32(n))
	binary.LittleEndian.PutUint64(b[8:], txid)
	binary.LittleEndian.PutUint64(b[n-8:], uint64(n))
	return b
}

// add logs a record of type typ that appends recs to the undo page.
func (l *log4252) add(typ wal.RecordType, txid uint64, main []byte, recs ...[]byte) {
	l.t.Helper()
	r := wal.Record{Type: typ, TxID: txid, Main: main}
	if len(recs) > 0 {
		b := wal.Block{FileKind: uint8(pagefile.FileKindUndo), PageNo: undoPage4252}
		b.Ops = opsOf(l.t, func(o *wal.OpBuffer) {
			for _, x := range recs {
				o.Append(x)
			}
		})
		if l.image {
			b.Ops, b.Image = nil, l.imageWith(recs...)
			l.image = false
		}
		for _, x := range recs {
			l.lower += uint16(len(x))
		}
		r.Blocks = []wal.Block{b}
	}
	p, err := wal.EncodeRecord(nil, &r)
	if err != nil {
		l.t.Fatal(err)
	}
	if err := l.sc.record(l.t.Context(), wal.Frame{Pos: l.pos, Payload: p}); err != nil {
		l.t.Fatalf("record type %d of %#x: %v", typ, txid, err)
	}
	l.pos += 1 << 16 // both logs have the same positions but for those of TX_BEGIN
}

// imageWith returns the undo page as it is after recs are appended.
func (l *log4252) imageWith(recs ...[]byte) []byte {
	l.t.Helper()
	f, err := l.sc.rd.pager.Fault(l.t.Context(), pagefile.FileKindUndo, undoPage4252)
	if err != nil {
		l.t.Fatal(err)
	}
	img, lower := bytes.Clone(l.sc.rd.arena.Frame(f)), l.lower
	for _, x := range recs {
		lower += uint16(copy(img[lower:], x))
	}
	binary.LittleEndian.PutUint16(img[offLower:], lower)
	return img
}

// begin starts txid.
func (l *log4252) begin(txid uint64) {
	hdr := bytes4252(undo.KindTxHdr, txid, undo.TxHdrBytes)
	if l.joined {
		l.pending = hdr
		return
	}
	at := l.pos
	main := wal.TxBeginMain{TxHdrPtr: uint64(undo.MakePtr(undoPage4252, l.lower)), Stream: uint16(mvcc.TxIDStream(txid))}
	l.add(wal.RecTxBegin, txid, wal.AppendTxBeginMain(nil, main), hdr)
	l.pos = at + 1
}

// write logs a change of txid: a WRITE, or a chain page, whose record names its undo record nowhere.
func (l *log4252) write(txid uint64, chain bool) {
	var recs [][]byte
	at := l.lower
	if l.pending != nil {
		recs, l.pending = append(recs, l.pending), nil
		at += undo.TxHdrBytes
	}
	if chain {
		l.add(wal.RecSys, txid, wal.AppendSysMain(nil, wal.SysOvfWrite, nil), append(recs, bytes4252(undo.KindChainAlloc, txid, undo.ChainAllocBytes))...)
		return
	}
	main := wal.AppendWriteMain(nil, wal.WriteMain{UndoPtr: uint64(undo.MakePtr(undoPage4252, at))})
	l.add(wal.RecWrite, txid, main, append(recs, bytes4252(undo.KindIndexBit, txid, undo.IndexBitBytes))...)
}

func newLog4252(t *testing.T, joined bool) *log4252 {
	t.Helper()
	c := newRedoCache(t, t.TempDir(), !hostLittleEndian)
	sc, err := newPagedScan(&PagedConfig{Pager: c.pager, Frames: c.frames, Arena: c.arena}, 0)
	if err != nil {
		t.Fatal(err)
	}
	l := &log4252{t: t, sc: sc, joined: joined, lower: undo.PageHeaderBytes, pos: 1}
	first := wal.Block{FileKind: uint8(pagefile.FileKindUndo), PageNo: undoPage4252, WillInit: true, Ops: opsOf(t, func(o *wal.OpBuffer) {
		o.Init(uint8(pagefile.PageTypeUndo), 0, make([]byte, 32))
		o.Hdr(undo.PageHeaderBytes, pagefile.PageSize, 0)
	})}
	p, err := wal.EncodeRecord(nil, &wal.Record{Type: wal.RecUndoPageInit, TxID: mvcc.MakeTxID(0, 1, 0), Main: wal.AppendUndoPageInitMain(nil, 0), Blocks: []wal.Block{first}})
	if err != nil {
		t.Fatal(err)
	}
	if err := sc.record(t.Context(), wal.Frame{Pos: 0, Payload: p}); err != nil {
		t.Fatal(err)
	}
	l.pos = 1 << 16
	return l
}

// TestBothFormsOfABegin_4252: random transactions, committed, rolled back and unfinished, logged in the two forms,
// with images of the undo page here and there. The log is cut after every record: the losers, with their header and their newest
// undo record, and the high-waters are the same.
func TestBothFormsOfABegin_4252(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	images := 0
	for range testfw.AtLeast(r, 10) {
		old, joined := newLog4252(t, false), newLog4252(t, true)
		both := func(do func(l *log4252)) {
			t.Helper()
			do(old)
			do(joined)
			a, err := old.sc.losers()
			if err != nil {
				t.Fatal(err)
			}
			b, err := joined.sc.losers()
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(a, b) || !slices.Equal(old.sc.highWaters(), joined.sc.highWaters()) {
				t.Fatalf("losers with a TX_BEGIN record %+v, without it %+v", a, b)
			}
		}
		for seq := uint64(1); seq < 12; seq++ {
			txid := mvcc.MakeTxID(0, seq, 0)
			// A transaction is in the new log from its first undo record on.
			start := func(l *log4252) { l.begin(txid) }
			for i := range 1 + r.IntN(3) {
				image, chain := r.IntN(3) == 0, r.IntN(3) == 0
				both(func(l *log4252) {
					if i == 0 {
						start(l)
					}
					l.image = image
					l.write(txid, chain)
				})
				if image {
					images++
				}
			}
			main := func(l *log4252) uint64 { return l.sc.streams[0].termHdr }
			switch r.IntN(3) {
			case 0:
				both(func(l *log4252) {
					m, err := wal.AppendCommitMain(nil, wal.CommitMain{CommitTS: seq, TxHdrPtr: main(l)})
					if err != nil {
						t.Fatal(err)
					}
					l.add(wal.RecCommit, txid, m)
				})
			default:
				both(func(l *log4252) { l.add(wal.RecCLR, txid, wal.AppendCLRMain(nil, main(l))) })
				both(func(l *log4252) { l.add(wal.RecEnd, txid, wal.AppendEndMain(nil, main(l))) })
			}
		}
	}
	if images == 0 {
		t.Error("no record carried an image: the test proves less than it says")
	}
}

// TestUndoRecordWithoutBeginIsRefused: a change of a transaction that the log has not begun is damage, unless its TXHDR lies right
// before the undo record and is its own.
func TestUndoRecordWithoutBeginIsRefused(t *testing.T) {
	testfw.Begin(t)
	txid, other := mvcc.MakeTxID(0, 2, 0), mvcc.MakeTxID(0, 1, 0)
	for _, image := range []bool{false, true} {
		l := newLog4252(t, true)
		l.begin(other)
		l.write(other, false)
		m, err := wal.AppendCommitMain(nil, wal.CommitMain{CommitTS: 1, TxHdrPtr: l.sc.streams[0].termHdr})
		if err != nil {
			t.Fatal(err)
		}
		l.add(wal.RecCommit, other, m)
		b := wal.Block{FileKind: uint8(pagefile.FileKindUndo), PageNo: undoPage4252}
		rec := bytes4252(undo.KindIndexBit, txid, undo.IndexBitBytes)
		if image {
			b.Image = l.imageWith(rec)
		} else {
			b.Ops = opsOf(t, func(o *wal.OpBuffer) { o.Append(rec) })
		}
		p, err := wal.EncodeRecord(nil, &wal.Record{Type: wal.RecWrite, TxID: txid, Blocks: []wal.Block{b},
			Main: wal.AppendWriteMain(nil, wal.WriteMain{UndoPtr: uint64(undo.MakePtr(undoPage4252, l.lower))})})
		if err != nil {
			t.Fatal(err)
		}
		if err := l.sc.record(t.Context(), wal.Frame{Pos: l.pos, Payload: p}); !errors.Is(err, ErrPagedCorrupt) {
			t.Errorf("image %t: a change without a begin gives %v", image, err)
		}
	}
}

// TestHeaderOfAnotherTransactionIsNoBegin: the TXHDR right before the undo record is that of the transaction before, which committed
// without an undo record. The log has not begun the transaction of the record, and is refused.
func TestHeaderOfAnotherTransactionIsNoBegin(t *testing.T) {
	testfw.Begin(t)
	txid, other := mvcc.MakeTxID(0, 2, 0), mvcc.MakeTxID(0, 1, 0)
	for _, joined := range []bool{false, true} { // the other header in the ops of the record, and in an image
		l := newLog4252(t, false)
		rec := bytes4252(undo.KindIndexBit, txid, undo.IndexBitBytes)
		b := wal.Block{FileKind: uint8(pagefile.FileKindUndo), PageNo: undoPage4252}
		at := l.lower + undo.TxHdrBytes
		if joined {
			b.Ops = opsOf(t, func(o *wal.OpBuffer) {
				o.Append(bytes4252(undo.KindTxHdr, other, undo.TxHdrBytes))
				o.Append(rec)
			})
		} else {
			l.begin(other)
			m, err := wal.AppendCommitMain(nil, wal.CommitMain{CommitTS: 1, TxHdrPtr: l.sc.streams[0].termHdr})
			if err != nil {
				t.Fatal(err)
			}
			l.add(wal.RecCommit, other, m)
			b.Image = l.imageWith(rec)
		}
		p, err := wal.EncodeRecord(nil, &wal.Record{Type: wal.RecWrite, TxID: txid, Blocks: []wal.Block{b},
			Main: wal.AppendWriteMain(nil, wal.WriteMain{UndoPtr: uint64(undo.MakePtr(undoPage4252, at))})})
		if err != nil {
			t.Fatal(err)
		}
		err = l.sc.record(t.Context(), wal.Frame{Pos: l.pos, Payload: p})
		if got := l.sc.streams[0]; got.termTx == txid {
			t.Errorf("ops %t: the header of %#x begins %#x (%v)", joined, other, txid, err)
		}
	}
}

// TestRecordBeforeIsWhole: what lies before an undo record is the end of the record before it, of any kind and size, or the header
// of the page. beginsTx finds a begin only behind a whole TXHDR of the transaction, whatever bytes the other records
// hold: each of them ends in its size (storage format §13.3).
func TestRecordBeforeIsWhole(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	txid := mvcc.MakeTxID(0, 5, 0)
	hdr := bytes4252(undo.KindTxHdr, txid, undo.TxHdrBytes)
	for range testfw.AtLeast(r, 2000) {
		img := make([]byte, pagefile.PageSize)
		at, want := undo.PageHeaderBytes, false
		for range r.IntN(4) {
			want = false
			var rec []byte
			switch undo.Kind(1 + r.IntN(5)) {
			case undo.KindTxHdr:
				rec, want = hdr, true
				if r.IntN(3) == 0 {
					rec, want = bytes4252(undo.KindTxHdr, txid+1, undo.TxHdrBytes), false
				}
			case undo.KindUpdate:
				rec = bytes4252(undo.KindUpdate, txid, undo.UpdateBytes(r.IntN(3)*8, r.IntN(200)))
			case undo.KindIndexInsert:
				rec = bytes4252(undo.KindIndexInsert, txid, undo.IndexInsertBytes(1+r.IntN(60)))
			case undo.KindIndexBit:
				rec = bytes4252(undo.KindIndexBit, txid, undo.IndexBitBytes)
			default:
				rec = bytes4252(undo.KindChainAlloc, txid, undo.ChainAllocBytes)
			}
			if undo.Kind(rec[0]) != undo.KindTxHdr { // forge a header in all that its kind leaves to others
				body := rec[16 : len(rec)-8]
				for i := range body {
					body[i] = hdr[(i+len(hdr)*8-len(body)-8)%len(hdr)]
				}
			}
			at += copy(img[at:], rec)
		}
		if got := beginsTx(wal.BlockView{PageNo: undoPage4252, Flags: wal.BlockImage, Image: img}, uint64(undo.MakePtr(undoPage4252, uint16(at))), txid); got != want {
			t.Fatalf("a record at %d: begins its transaction %t, want %t; before it % x", at, got, want, img[max(at-64, 0):at])
		}
	}
}

// TestImageThatLooksLikeABegin: the undo record before the last one is an UPDATE whose before-image, the value of a user,
// ends in the bytes of a TXHDR of the same transaction. Under an image of the page the last record does not begin the transaction again:
// a loser would get a header in the middle of its records.
func TestImageThatLooksLikeABegin(t *testing.T) {
	testfw.Begin(t)
	l := newLog4252(t, true)
	txid := mvcc.MakeTxID(0, 2, 0)
	l.begin(txid)
	l.write(txid, false)
	hdr := l.sc.streams[0].termHdr

	// Everything of a TXHDR but the trailer, which is that of the UPDATE.
	upd := bytes4252(undo.KindUpdate, txid, 160)
	copy(upd[160-undo.TxHdrBytes:160-8], bytes4252(undo.KindTxHdr, txid, undo.TxHdrBytes))
	at := l.lower
	l.add(wal.RecWrite, txid, wal.AppendWriteMain(nil, wal.WriteMain{UndoPtr: uint64(undo.MakePtr(undoPage4252, at))}), upd)
	for _, chain := range []bool{false, true} {
		l.image = true
		l.write(txid, chain)
		if got := l.sc.streams[0].termHdr; got != hdr {
			t.Fatalf("chain %t: the transaction begins at %#x now, want %#x", chain, got, hdr)
		}
		l.add(wal.RecWrite, txid, wal.AppendWriteMain(nil, wal.WriteMain{UndoPtr: uint64(undo.MakePtr(undoPage4252, l.lower))}), upd)
	}
}
