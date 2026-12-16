package wal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"reflect"
	"runtime"
	"slices"
	"testing"

	"pgregory.net/rapid"
)

// Tests of the WAL v5 record codec (docs/storage-format-v1.md §14; sprint 382
// task 3479): property round trips of records, op streams and every main-data
// kind, typed corruption on truncation and on every format violation, and
// allocation-free decoding of hostile lengths.

// v5TB is the part of testing.TB and *rapid.T the shared checkers use.
type v5TB interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

// v5Op is one generated op: how to append it and what decoding it must yield.
type v5Op struct {
	add  func(*OpBuffer)
	want Op
}

// v5GenOp draws one op valid on a page without a FIXED entry width.
func v5GenOp(t *rapid.T) v5Op {
	switch rapid.IntRange(0, 9).Draw(t, "op") {
	case 0:
		off := uint16(rapid.IntRange(pageHeaderBytes, PageSize-1).Draw(t, "putOff"))
		data := rapid.SliceOfN(rapid.Byte(), 0, min(64, PageSize-int(off))).Draw(t, "putData")
		return v5Op{func(o *OpBuffer) { o.Put(off, data) }, Op{Code: OpPut, Offset: off, Data: data}}
	case 1:
		off := uint16(rapid.IntRange(pageHeaderBytes, PageSize).Draw(t, "zeroOff"))
		n := uint16(rapid.IntRange(0, PageSize-int(off)).Draw(t, "zeroLen"))
		return v5Op{func(o *OpBuffer) { o.Zero(off, n) }, Op{Code: OpZero, Offset: off, Length: n}}
	case 2:
		lower := uint16(rapid.IntRange(0, PageSize/8).Draw(t, "lower") * 8)
		upper := uint16(rapid.IntRange(int(lower)/8, PageSize/8).Draw(t, "upper") * 8)
		items := rapid.Uint16().Draw(t, "items")
		return v5Op{func(o *OpBuffer) { o.Hdr(lower, upper, items) }, Op{Code: OpHdr, Lower: lower, Upper: upper, ItemCount: items}}
	case 3:
		idx := uint16(rapid.IntRange(0, maxSlots-1).Draw(t, "slot"))
		entry := rapid.SliceOfN(rapid.Byte(), 1, 6).Draw(t, "entryWords")
		e := bytes.Repeat(entry, 8)[:len(entry)*8]
		code := OpSlotInsert
		add := func(o *OpBuffer) { o.SlotInsert(idx, e) }
		if rapid.Bool().Draw(t, "replace") {
			code = OpSlotReplace
			add = func(o *OpBuffer) { o.SlotReplace(idx, e) }
		}
		return v5Op{add, Op{Code: code, Index: idx, Data: e}}
	case 4:
		idx := uint16(rapid.IntRange(0, maxSlots-1).Draw(t, "slotIdx"))
		if rapid.Bool().Draw(t, "truncate") {
			return v5Op{func(o *OpBuffer) { o.SlotTruncate(idx) }, Op{Code: OpSlotTruncate, Index: idx}}
		}
		return v5Op{func(o *OpBuffer) { o.SlotDelete(idx) }, Op{Code: OpSlotDelete, Index: idx}}
	case 5:
		rec := bytes.Repeat([]byte{rapid.Byte().Draw(t, "undoByte")}, 8*rapid.IntRange(2, 8).Draw(t, "undoWords"))
		return v5Op{func(o *OpBuffer) { o.Append(rec) }, Op{Code: OpAppend, Data: rec}}
	case 6:
		pg := uint32(rapid.IntRange(0, spaceMapGroupPages-1).Draw(t, "mapPage"))
		code := uint8(rapid.IntRange(0, spaceMapMaxCode).Draw(t, "mapCode"))
		return v5Op{func(o *OpBuffer) { o.MapSet(pg, code) }, Op{Code: OpMapSet, PageInGroup: pg, MapCode: code}}
	case 7:
		n := uint16(rapid.IntRange(1, dynUnits).Draw(t, "units"))
		first := uint16(rapid.IntRange(0, dynUnits-int(n)).Draw(t, "first"))
		v := uint8(rapid.IntRange(0, 1).Draw(t, "bit"))
		return v5Op{func(o *OpBuffer) { o.UnitsSet(first, n, v) }, Op{Code: OpUnitsSet, FirstUnit: first, Count: n, UnitValue: v}}
	case 8:
		return v5Op{func(o *OpBuffer) { o.DynRetire() }, Op{Code: OpDynRetire}}
	default:
		slot := uint8(rapid.IntRange(0, metaSlots-1).Draw(t, "metaSlot"))
		val := rapid.Uint64().Draw(t, "metaVal")
		return v5Op{func(o *OpBuffer) { o.MetaSet(slot, val) }, Op{Code: OpMetaSet, Slot: slot, Value: val}}
	}
}

// v5OpsEqual compares two decoded ops field by field (Data by content).
func v5OpsEqual(a, b Op) bool {
	da, db := a.Data, b.Data
	a.Data, b.Data = nil, nil
	return reflect.DeepEqual(a, b) && bytes.Equal(da, db)
}

// v5DecodeOps decodes a whole op stream for entry width w.
func v5DecodeOps(tb v5TB, ops []byte, w uint16) []Op {
	tb.Helper()
	c := NewOpCursor(ops, w)
	var out []Op
	for {
		op, ok, err := c.Next()
		if err != nil {
			tb.Fatalf("decode ops: %v", err)
		}
		if !ok {
			return out
		}
		out = append(out, op)
	}
}

// TestV5OpsRoundTrip_Property: every op an OpBuffer appends decodes, through
// OpCursor, to exactly the fields it was given, in order, and ValidateOps
// accepts the stream.
func TestV5OpsRoundTrip_Property(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		gen := rapid.SliceOfN(rapid.Custom(v5GenOp), 1, 12).Draw(t, "ops")
		var o OpBuffer
		for _, g := range gen {
			g.add(&o)
		}
		ops, err := o.Bytes()
		if err != nil {
			t.Fatalf("OpBuffer: %v", err)
		}
		if err := ValidateOps(ops, 0); err != nil {
			t.Fatalf("ValidateOps: %v", err)
		}
		got := v5DecodeOps(t, ops, 0)
		if len(got) != len(gen) {
			t.Fatalf("decoded %d ops, want %d", len(got), len(gen))
		}
		for i := range gen {
			if !v5OpsEqual(got[i], gen[i].want) {
				t.Fatalf("op %d: got %+v, want %+v", i, got[i], gen[i].want)
			}
		}
	})
}

// v5FixedInitHdr returns INIT header bytes (page offset 32 on) of a FIXED
// B+tree page of entry width w.
func v5FixedInitHdr(w uint16) []byte {
	hdr := make([]byte, initEntryWidthOff+2)
	hdr[initLayoutOff] = btreeLayoutFixed
	binary.LittleEndian.PutUint16(hdr[initEntryWidthOff:], w)
	return hdr
}

// TestV5FixedOps covers the FIXED ops, whose width is not in the stream: the
// page's width (or an INIT of a FIXED B+tree page in the same stream) supplies
// it, and a FIXED op with no width is corruption.
func TestV5FixedOps(t *testing.T) {
	const w = 16
	entry := bytes.Repeat([]byte{0xAB}, w)
	var fixed OpBuffer
	fixed.FixedInsert(3, entry)
	fixed.FixedPut(3, 4, []byte{1, 2, 3, 4})
	fixed.FixedAppend(2, append(slices.Clone(entry), entry...))
	fixed.FixedDelete(1)
	fixed.FixedTruncate(2)
	fixedOps, err := fixed.Bytes()
	if err != nil {
		t.Fatalf("OpBuffer: %v", err)
	}

	var withInit OpBuffer
	withInit.Init(pageTypeBTreeLeaf, 7, v5FixedInitHdr(w))
	withInit.FixedInsert(0, entry)
	initOps, err := withInit.Bytes()
	if err != nil {
		t.Fatalf("OpBuffer: %v", err)
	}

	var badInit OpBuffer
	badInit.Init(pageTypeBTreeInternal, 7, v5FixedInitHdr(0))
	badInitOps, _ := badInit.Bytes()

	tests := []struct {
		name    string
		ops     []byte
		width   uint16
		corrupt bool
	}{
		{"page width supplies W", fixedOps, w, false},
		{"no width is corruption", fixedOps, 0, true},
		{"a wider page width bounds the index", fixedOps, 4096, true},
		{"INIT of a FIXED leaf sets W", initOps, 0, false},
		{"INIT of a FIXED page with W 0", badInitOps, 0, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateOps(tc.ops, tc.width)
			if tc.corrupt != (err != nil) {
				t.Fatalf("ValidateOps = %v, want corrupt %v", err, tc.corrupt)
			}
			if err != nil && !errors.Is(err, ErrRecordCorrupt) {
				t.Fatalf("error %v does not wrap ErrRecordCorrupt", err)
			}
		})
	}
	got := v5DecodeOps(t, fixedOps, w)
	want := []Op{
		{Code: OpFixedInsert, Index: 3, Data: entry},
		{Code: OpFixedPut, Index: 3, OffInEntry: 4, Data: []byte{1, 2, 3, 4}},
		{Code: OpFixedAppend, Count: 2, Data: append(slices.Clone(entry), entry...)},
		{Code: OpFixedDelete, Index: 1},
		{Code: OpFixedTruncate, Index: 2},
	}
	if len(got) != len(want) {
		t.Fatalf("decoded %d ops, want %d", len(got), len(want))
	}
	for i := range want {
		if !v5OpsEqual(got[i], want[i]) {
			t.Fatalf("op %d: got %+v, want %+v", i, got[i], want[i])
		}
	}
}

// TestV5OpBufferRejects pins the encoder side of every op bound: the first
// invalid op makes the buffer's error sticky and appends nothing more.
func TestV5OpBufferRejects(t *testing.T) {
	tests := []struct {
		name string
		add  func(*OpBuffer)
	}{
		{"INIT page type 0", func(o *OpBuffer) { o.Init(0, 0, nil) }},
		{"INIT page type above 12", func(o *OpBuffer) { o.Init(maxPageType+1, 0, nil) }},
		{"PUT into the header", func(o *OpBuffer) { o.Put(pageHeaderBytes-1, []byte{1}) }},
		{"PUT past the page", func(o *OpBuffer) { o.Put(PageSize-1, []byte{1, 2}) }},
		{"ZERO past the page", func(o *OpBuffer) { o.Zero(PageSize-8, 9) }},
		{"HDR unaligned", func(o *OpBuffer) { o.Hdr(33, 64, 0) }},
		{"HDR lower above upper", func(o *OpBuffer) { o.Hdr(128, 64, 0) }},
		{"SLOT entry unaligned", func(o *OpBuffer) { o.SlotInsert(0, make([]byte, 12)) }},
		{"SLOT entry too large", func(o *OpBuffer) { o.SlotReplace(0, make([]byte, btreeMaxEntryBytes+8)) }},
		{"SLOT index out of range", func(o *OpBuffer) { o.SlotDelete(maxSlots) }},
		{"APPEND too small", func(o *OpBuffer) { o.Append(make([]byte, 8)) }},
		{"MAP_SET code 4", func(o *OpBuffer) { o.MapSet(0, spaceMapMaxCode+1) }},
		{"MAP_SET page past the group", func(o *OpBuffer) { o.MapSet(spaceMapGroupPages, 0) }},
		{"UNITS_SET past unit 254", func(o *OpBuffer) { o.UnitsSet(250, 6, 1) }},
		{"UNITS_SET value 2", func(o *OpBuffer) { o.UnitsSet(0, 1, 2) }},
		{"META_SET slot 64", func(o *OpBuffer) { o.MetaSet(metaSlots, 1) }},
		{"FIXED_APPEND uneven", func(o *OpBuffer) { o.FixedAppend(3, make([]byte, 16)) }},
		{"FIXED_INSERT empty entry", func(o *OpBuffer) { o.FixedInsert(0, nil) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var o OpBuffer
			o.MetaSet(1, 1)
			before := o.Len()
			tc.add(&o)
			o.DynRetire()
			b, err := o.Bytes()
			if !errors.Is(err, ErrRecordInvalid) {
				t.Fatalf("Bytes error = %v, want ErrRecordInvalid", err)
			}
			if len(b) != before {
				t.Fatalf("buffer grew to %d bytes after the invalid op, want %d", len(b), before)
			}
			o.Reset()
			if _, err := o.Bytes(); err != nil || o.Len() != 0 {
				t.Fatalf("Reset left len %d err %v", o.Len(), err)
			}
		})
	}
}

// v5Image returns a page image filled from seed with the hole [off, off+n)
// zeroed.
func v5Image(seed byte, off, n uint16) []byte {
	img := make([]byte, PageSize)
	for i := range img {
		img[i] = seed + byte(i*7)
	}
	clear(img[off : int(off)+int(n)])
	return img
}

// v5GenRecord draws a valid record of any type with up to 3 blocks.
func v5GenRecord(t *rapid.T) *Record {
	types := []RecordType{RecWrite, RecTxBegin, RecCommit, RecCLR, RecEnd, RecUndoPageInit, RecSMO, RecSys, RecPurge, RecCheckpoint}
	r := &Record{Type: rapid.SampledFrom(types).Draw(t, "type")}
	rule, _ := recordTxidRule(r.Type)
	switch rule {
	case txidNonZero:
		r.TxID = rapid.Uint64Min(1).Draw(t, "txid")
	case txidAny:
		r.TxID = rapid.Uint64().Draw(t, "txid")
	}
	if r.Type != RecCheckpoint {
		n := rapid.IntRange(0, 3).Draw(t, "blocks")
		for range n {
			b := Block{
				FileKind: uint8(rapid.IntRange(1, maxFileKind).Draw(t, "kind")),
				PageNo:   rapid.Uint64Range(1, maxPageNo).Draw(t, "page"),
			}
			switch rapid.IntRange(0, 2).Draw(t, "shape") {
			case 0: // image, maybe with a hole
				var off, hole uint16
				if rapid.Bool().Draw(t, "hole") {
					off = uint16(rapid.IntRange(pageHeaderBytes/8, PageSize/8-1).Draw(t, "holeOff") * 8)
					hole = uint16(rapid.IntRange(1, (PageSize-int(off))/8).Draw(t, "holeLen") * 8)
				}
				b.Image, b.HoleOffset, b.HoleBytes = v5Image(rapid.Byte().Draw(t, "seed"), off, hole), off, hole
			case 1: // ops
				var o OpBuffer
				for _, g := range rapid.SliceOfN(rapid.Custom(v5GenOp), 1, 4).Draw(t, "ops") {
					g.add(&o)
				}
				b.Ops, _ = o.Bytes()
			default: // WILL_INIT
				var o OpBuffer
				o.Init(uint8(rapid.IntRange(1, maxPageType).Draw(t, "pageType")), rapid.Uint64().Draw(t, "owner"), []byte{1, 2, 3})
				o.Hdr(64, 128, 1)
				b.Ops, _ = o.Bytes()
				b.WillInit = true
			}
			r.Blocks = append(r.Blocks, b)
		}
	}
	r.Main = rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(t, "main")
	return r
}

// v5CheckView asserts that v decodes to exactly r.
func v5CheckView(tb v5TB, v RecordView, r *Record) {
	tb.Helper()
	if v.Type() != r.Type || v.TxID() != r.TxID || v.BlockCount() != len(r.Blocks) || !bytes.Equal(v.Main(), r.Main) {
		tb.Fatalf("header: type %#x txid %d blocks %d main %d bytes; want %#x %d %d %d",
			v.Type(), v.TxID(), v.BlockCount(), len(v.Main()), r.Type, r.TxID, len(r.Blocks), len(r.Main))
	}
	c := v.Blocks()
	for i := range r.Blocks {
		want := &r.Blocks[i]
		got, ok := c.Next()
		if !ok {
			tb.Fatalf("block %d missing", i)
		}
		if got.FileKind != want.FileKind || got.PageNo != want.PageNo || got.Flags != want.blockFlags() ||
			got.HoleOffset != want.HoleOffset || got.HoleBytes != want.HoleBytes || !bytes.Equal(got.Ops, want.Ops) {
			tb.Fatalf("block %d: got %+v", i, got)
		}
		if want.Image != nil {
			page := make([]byte, PageSize)
			if err := got.RestoreImage(page); err != nil {
				tb.Fatalf("block %d: RestoreImage: %v", i, err)
			}
			if !bytes.Equal(page, want.Image) {
				tb.Fatalf("block %d: restored image differs", i)
			}
		} else if err := got.RestoreImage(make([]byte, PageSize)); !errors.Is(err, ErrRecordInvalid) {
			tb.Fatalf("block %d without image: RestoreImage = %v, want ErrRecordInvalid", i, err)
		}
	}
	if _, ok := c.Next(); ok {
		tb.Fatal("cursor yields a block past BlockCount")
	}
}

// TestV5RecordRoundTrip_Property: EncodeRecord then DecodeRecord reproduces
// every field of a valid record, RecordSize is the encoded length, and the
// encoder grows its destination at most once.
func TestV5RecordRoundTrip_Property(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		r := v5GenRecord(t)
		size, err := RecordSize(r)
		if err != nil {
			t.Fatalf("RecordSize: %v", err)
		}
		prefix := []byte("prefix")
		enc, err := EncodeRecord(slices.Clone(prefix), r)
		if err != nil {
			t.Fatalf("EncodeRecord: %v", err)
		}
		if !bytes.HasPrefix(enc, prefix) || len(enc)-len(prefix) != size {
			t.Fatalf("encoded %d bytes after the prefix, RecordSize %d", len(enc)-len(prefix), size)
		}
		v, err := DecodeRecord(enc[len(prefix):])
		if err != nil {
			t.Fatalf("DecodeRecord: %v", err)
		}
		v5CheckView(t, v, r)
	})
}

// v5SampleRecords returns one valid encoded record per shape the AC names
// (END, CLR, CHECKPOINT with an ATT) plus an image record and an ops record.
func v5SampleRecords(tb testing.TB) map[string][]byte {
	tb.Helper()
	ckpt, err := AppendCheckpointMain(nil, &CheckpointMain{
		RedoLSN: 4096, MaxCommitTS: 77,
		StreamHighWater: []uint64{10, 0, 99},
		CapturePos:      []uint64{4096, 5000},
		ATT: []ATTEntry{
			{TxID: 5, TxHdrPtr: 1 << 20, LastUndoPtr: 2 << 20, Shard: 1, State: ATTActive},
			{TxID: 6, TxHdrPtr: 3 << 20, LastUndoPtr: 4 << 20, UndoNxtPtr: 5 << 20, Shard: 0, State: ATTAborting},
		},
	})
	if err != nil {
		tb.Fatalf("AppendCheckpointMain: %v", err)
	}
	var ops OpBuffer
	ops.Put(64, []byte("value"))
	ops.MapSet(3, 3)
	opsBytes, _ := ops.Bytes()
	recs := map[string]*Record{
		"END":        {Type: RecEnd, TxID: 9, Main: AppendEndMain(nil, 1<<16)},
		"CLR":        {Type: RecCLR, TxID: 9, Blocks: []Block{{FileKind: 1, PageNo: 2, Ops: opsBytes}}, Main: AppendCLRMain(nil, 1<<17)},
		"CHECKPOINT": {Type: RecCheckpoint, Main: ckpt},
		"WRITE image": {Type: RecWrite, TxID: 3, Main: AppendWriteMain(nil, WriteMain{CID: 1, UndoPtr: 8}),
			Blocks: []Block{{FileKind: 6, PageNo: 9, Image: v5Image(1, 64, 128), HoleOffset: 64, HoleBytes: 128}}},
	}
	out := make(map[string][]byte, len(recs))
	for name, r := range recs {
		b, err := EncodeRecord(nil, r)
		if err != nil {
			tb.Fatalf("%s: EncodeRecord: %v", name, err)
		}
		out[name] = b
	}
	return out
}

// TestV5TruncatedRecordIsCorrupt: every proper prefix of a valid record —
// END, CLR, CHECKPOINT and an image record — fails DecodeRecord with the typed
// corruption error, never a panic or a partial view.
func TestV5TruncatedRecordIsCorrupt(t *testing.T) {
	for name, enc := range v5SampleRecords(t) {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeRecord(enc); err != nil {
				t.Fatalf("whole record: %v", err)
			}
			for n := range len(enc) {
				if _, err := DecodeRecord(enc[:n]); !errors.Is(err, ErrRecordCorrupt) {
					t.Fatalf("prefix of %d/%d bytes: err %v, want ErrRecordCorrupt", n, len(enc), err)
				}
			}
			// A trailing byte is corruption too: the payload length is exact.
			if _, err := DecodeRecord(append(slices.Clone(enc), 0)); !errors.Is(err, ErrRecordCorrupt) {
				t.Fatalf("one trailing byte: err %v, want ErrRecordCorrupt", err)
			}
		})
	}
}

// TestV5RecordCorruption flips each format rule in a valid encoding and
// asserts DecodeRecord reports ErrRecordCorrupt.
func TestV5RecordCorruption(t *testing.T) {
	var ops OpBuffer
	ops.Put(64, []byte{1})
	opsBytes, _ := ops.Bytes()
	base, err := EncodeRecord(nil, &Record{Type: RecWrite, TxID: 1, Blocks: []Block{{FileKind: 1, PageNo: 5, Ops: opsBytes}}, Main: AppendWriteMain(nil, WriteMain{})})
	if err != nil {
		t.Fatalf("EncodeRecord: %v", err)
	}
	ref := RecordHeaderBytes // the block reference
	tests := []struct {
		name   string
		mutate func(b []byte)
	}{
		{"record flags set", func(b []byte) { b[1] = 1 }},
		{"record reserved set", func(b []byte) { b[3] = 1 }},
		{"unknown type", func(b []byte) { b[0] = 0x0B }},
		{"type 0", func(b []byte) { b[0] = 0 }},
		{"WRITE with txid 0", func(b []byte) { clear(b[8:16]) }},
		{"SMO with a txid", func(b []byte) { b[0] = byte(RecSMO) }},
		{"CHECKPOINT with a block", func(b []byte) { b[0] = byte(RecCheckpoint); clear(b[8:16]) }},
		{"block count overruns", func(b []byte) { b[2] = 200 }},
		{"file kind 0", func(b []byte) { b[ref] = 0 }},
		{"file kind 7", func(b []byte) { b[ref] = maxFileKind + 1 }},
		{"unknown block flag", func(b []byte) { b[ref+1] |= 0x80 }},
		{"OPS flag clear with op bytes", func(b []byte) { b[ref+1] = 0 }},
		{"WILL_INIT on a PUT stream", func(b []byte) { b[ref+1] |= BlockWillInit }},
		{"IMAGE with ops", func(b []byte) { b[ref+1] |= BlockImage }},
		{"hole without image", func(b []byte) { binary.LittleEndian.PutUint16(b[ref+4:], 8) }},
		{"block reserved u16 set", func(b []byte) { b[ref+6] = 1 }},
		{"block reserved u32 set", func(b []byte) { b[ref+20] = 1 }},
		{"page 0", func(b []byte) { clear(b[ref+8 : ref+16]) }},
		{"page above 2^48", func(b []byte) { binary.LittleEndian.PutUint64(b[ref+8:], maxPageNo+1) }},
		{"op bytes overrun", func(b []byte) { binary.LittleEndian.PutUint32(b[ref+16:], 1<<30) }},
		{"main length mismatch", func(b []byte) { binary.LittleEndian.PutUint32(b[4:], 15) }},
		{"main length huge", func(b []byte) { binary.LittleEndian.PutUint32(b[4:], ^uint32(0)) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := slices.Clone(base)
			tc.mutate(b)
			if _, err := DecodeRecord(b); !errors.Is(err, ErrRecordCorrupt) {
				t.Fatalf("DecodeRecord = %v, want ErrRecordCorrupt", err)
			}
		})
	}
	// An image block: a hole that is unaligned or leaves the page body.
	img, err := EncodeRecord(nil, &Record{Type: RecSMO, Blocks: []Block{{FileKind: 2, PageNo: 1, Image: v5Image(3, 0, 0)}}, Main: AppendSMOMain(nil, SMOMain{TreeID: 1, Kind: SMOSplit})})
	if err != nil {
		t.Fatalf("EncodeRecord image: %v", err)
	}
	for _, hole := range [][2]uint16{{0, 8}, {36, 8}, {64, 12}, {PageSize - 8, 16}, {8, 0}} {
		b := slices.Clone(img)
		binary.LittleEndian.PutUint16(b[ref+2:], hole[0])
		binary.LittleEndian.PutUint16(b[ref+4:], hole[1])
		if _, err := DecodeRecord(b); !errors.Is(err, ErrRecordCorrupt) {
			t.Fatalf("hole %v: DecodeRecord = %v, want ErrRecordCorrupt", hole, err)
		}
	}
}

// TestV5EncodeRecordRejects pins the encoder's own checks: nothing is appended
// for an invalid record, and RecordSize agrees.
func TestV5EncodeRecordRejects(t *testing.T) {
	put := func() []byte { var o OpBuffer; o.Put(64, []byte{1}); b, _ := o.Bytes(); return b }()
	dirtyHole := v5Image(9, 0, 0)
	tests := []struct {
		name string
		r    *Record
	}{
		{"unknown type", &Record{Type: 0x42, TxID: 1}},
		{"COMMIT with txid 0", &Record{Type: RecCommit}},
		{"CHECKPOINT with a txid", &Record{Type: RecCheckpoint, TxID: 1}},
		{"CHECKPOINT with a block", &Record{Type: RecCheckpoint, Blocks: []Block{{FileKind: 1, PageNo: 1, Ops: put}}}},
		{"256 blocks", &Record{Type: RecSMO, Blocks: make([]Block, MaxBlocks+1)}},
		{"short image", &Record{Type: RecSMO, Blocks: []Block{{FileKind: 1, PageNo: 1, Image: make([]byte, PageSize-1)}}}},
		{"non-zero hole", &Record{Type: RecSMO, Blocks: []Block{{FileKind: 1, PageNo: 1, Image: dirtyHole, HoleOffset: 64, HoleBytes: 64}}}},
		{"image with ops", &Record{Type: RecSMO, Blocks: []Block{{FileKind: 1, PageNo: 1, Image: v5Image(0, 0, 0), Ops: put}}}},
		{"image with WILL_INIT", &Record{Type: RecSMO, Blocks: []Block{{FileKind: 1, PageNo: 1, Image: v5Image(0, 0, 0), WillInit: true}}}},
		{"WILL_INIT without INIT", &Record{Type: RecSMO, Blocks: []Block{{FileKind: 1, PageNo: 1, Ops: put, WillInit: true}}}},
		{"WILL_INIT without ops", &Record{Type: RecSMO, Blocks: []Block{{FileKind: 1, PageNo: 1, WillInit: true}}}},
		{"hole without image", &Record{Type: RecSMO, Blocks: []Block{{FileKind: 1, PageNo: 1, Ops: put, HoleOffset: 64, HoleBytes: 8}}}},
		{"page 0", &Record{Type: RecSMO, Blocks: []Block{{FileKind: 1, PageNo: 0, Ops: put}}}},
		{"file kind 0", &Record{Type: RecSMO, Blocks: []Block{{FileKind: 0, PageNo: 1, Ops: put}}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := RecordSize(tc.r); !errors.Is(err, ErrRecordInvalid) {
				t.Fatalf("RecordSize = %v, want ErrRecordInvalid", err)
			}
			dst := []byte("keep")
			out, err := EncodeRecord(dst, tc.r)
			if !errors.Is(err, ErrRecordInvalid) || !bytes.Equal(out, dst) {
				t.Fatalf("EncodeRecord = %q, %v; want the destination unchanged and ErrRecordInvalid", out, err)
			}
		})
	}
}

// TestV5RecordSizeCapWithoutBlocks is the regression test of FINDING (task
// 3479): RecordSize checked the frame cap only per block, so a record without
// blocks whose main data fits the cap but whose header takes it over was
// accepted, and EncodeRecord built a payload every append refuses. The 1 GiB
// main slice is never written, so it costs address space, not resident memory.
func TestV5RecordSizeCapWithoutBlocks(t *testing.T) {
	over := &Record{Type: RecSys, Main: make([]byte, maxFrameSize-RecordHeaderBytes+1)}
	if n, err := RecordSize(over); !errors.Is(err, ErrRecordInvalid) {
		t.Fatalf("RecordSize = %d, %v; want ErrRecordInvalid for %d bytes over a cap of %d", n, err, RecordHeaderBytes+len(over.Main), maxFrameSize)
	}
	if out, err := EncodeRecord(nil, over); !errors.Is(err, ErrRecordInvalid) || out != nil {
		t.Fatalf("EncodeRecord = %d bytes, %v; want nothing and ErrRecordInvalid", len(out), err)
	}
	at := &Record{Type: RecSys, Main: over.Main[:len(over.Main)-1]}
	if n, err := RecordSize(at); err != nil || n != maxFrameSize {
		t.Fatalf("a record of exactly the cap: RecordSize = %d, %v", n, err)
	}
}

// TestV5RestoreImage: the restored page holds the image with its hole
// zero-filled, whatever the target held, and a wrong-sized target is refused
// untouched.
func TestV5RestoreImage(t *testing.T) {
	want := v5Image(5, 1024, 4096)
	enc, err := EncodeRecord(nil, &Record{Type: RecSMO, Blocks: []Block{{FileKind: 3, PageNo: 4, Image: want, HoleOffset: 1024, HoleBytes: 4096}}, Main: AppendSMOMain(nil, SMOMain{Kind: SMORootGrow})})
	if err != nil {
		t.Fatalf("EncodeRecord: %v", err)
	}
	if len(enc) != RecordHeaderBytes+BlockRefBytes+PageSize-4096+smoMainBytes {
		t.Fatalf("encoded %d bytes: the hole was not elided", len(enc))
	}
	v, err := DecodeRecord(enc)
	if err != nil {
		t.Fatalf("DecodeRecord: %v", err)
	}
	c := v.Blocks()
	b, _ := c.Next()
	page := bytes.Repeat([]byte{0xFF}, PageSize)
	if err := b.RestoreImage(page); err != nil || !bytes.Equal(page, want) {
		t.Fatalf("RestoreImage: err %v, equal %v", err, bytes.Equal(page, want))
	}
	short := bytes.Repeat([]byte{0xEE}, PageSize-1)
	if err := b.RestoreImage(short); !errors.Is(err, ErrRecordInvalid) || short[0] != 0xEE {
		t.Fatalf("short target: err %v, first byte %#x", err, short[0])
	}
}

// TestV5MainDataRoundTrip encodes and decodes the main data of every record
// type, including the amendment kinds (SYS ID_RETURN and PAGE_RETIRE), and
// asserts each decoder refuses its truncations and reserved-field violations.
func TestV5MainDataRoundTrip(t *testing.T) {
	t.Run("WRITE", func(t *testing.T) {
		m := WriteMain{CID: 0xDEADBEEF, UndoPtr: 1<<48 | 77}
		b := AppendWriteMain(nil, m)
		if got, err := DecodeWriteMain(b); err != nil || got != m {
			t.Fatalf("got %+v, %v", got, err)
		}
		v5CheckMainRefusals(t, b, func(b []byte) error { _, err := DecodeWriteMain(b); return err }, 4)
	})
	t.Run("TX_BEGIN", func(t *testing.T) {
		m := TxBeginMain{Stream: maxUndoStreams - 1, TxHdrPtr: 99}
		b := AppendTxBeginMain(nil, m)
		if got, err := DecodeTxBeginMain(b); err != nil || got != m {
			t.Fatalf("got %+v, %v", got, err)
		}
		v5CheckMainRefusals(t, b, func(b []byte) error { _, err := DecodeTxBeginMain(b); return err }, 2)
		bad := AppendTxBeginMain(nil, TxBeginMain{Stream: maxUndoStreams})
		if _, err := DecodeTxBeginMain(bad); !errors.Is(err, ErrRecordCorrupt) {
			t.Fatalf("stream 4096: %v", err)
		}
	})
	t.Run("COMMIT", func(t *testing.T) {
		for _, n := range []int{0, 1, 5} {
			m := CommitMain{CommitTS: 12, TxHdrPtr: 34}
			for i := range n {
				var d CountDelta
				d.Key[0], d.Key[23] = byte(i), 0xFF
				d.Delta = int64(i) - 3
				m.Deltas = append(m.Deltas, d)
			}
			b, err := AppendCommitMain(nil, m)
			if err != nil {
				t.Fatalf("AppendCommitMain: %v", err)
			}
			v, err := DecodeCommitMain(b)
			if err != nil || v.CommitTS() != 12 || v.TxHdrPtr() != 34 || v.DeltaCount() != n {
				t.Fatalf("%d deltas: view %+v, %v", n, v, err)
			}
			for i := range n {
				if d, ok := v.Delta(i); !ok || d != m.Deltas[i] {
					t.Fatalf("delta %d: %+v %v", i, d, ok)
				}
			}
			if _, ok := v.Delta(n); ok {
				t.Fatal("Delta past the count reports ok")
			}
			if _, ok := v.Delta(-1); ok {
				t.Fatal("Delta(-1) reports ok")
			}
			v5CheckMainRefusals(t, b, func(b []byte) error { _, err := DecodeCommitMain(b); return err }, 20)
		}
	})
	t.Run("CLR and END", func(t *testing.T) {
		if p, err := DecodeCLRMain(AppendCLRMain(nil, 1<<40)); err != nil || p != 1<<40 {
			t.Fatalf("CLR: %d %v", p, err)
		}
		if p, err := DecodeEndMain(AppendEndMain(nil, 7)); err != nil || p != 7 {
			t.Fatalf("END: %d %v", p, err)
		}
		v5CheckMainRefusals(t, AppendCLRMain(nil, 1), func(b []byte) error { _, err := DecodeCLRMain(b); return err }, -1)
		v5CheckMainRefusals(t, AppendEndMain(nil, 1), func(b []byte) error { _, err := DecodeEndMain(b); return err }, -1)
	})
	t.Run("UNDO_PAGE_INIT", func(t *testing.T) {
		if s, err := DecodeUndoPageInitMain(AppendUndoPageInitMain(nil, 4095)); err != nil || s != 4095 {
			t.Fatalf("%d %v", s, err)
		}
		if _, err := DecodeUndoPageInitMain(AppendUndoPageInitMain(nil, 4096)); !errors.Is(err, ErrRecordCorrupt) {
			t.Fatalf("stream 4096: %v", err)
		}
		v5CheckMainRefusals(t, AppendUndoPageInitMain(nil, 1), func(b []byte) error { _, err := DecodeUndoPageInitMain(b); return err }, -1)
	})
	t.Run("SMO", func(t *testing.T) {
		for k := SMOSplit; k <= SMOSubTreeDrop; k++ {
			m := SMOMain{TreeID: uint32(k) * 1000, Kind: k}
			if got, err := DecodeSMOMain(AppendSMOMain(nil, m)); err != nil || got != m {
				t.Fatalf("kind %d: %+v %v", k, got, err)
			}
		}
		for _, k := range []SMOKind{0, SMOSubTreeDrop + 1} {
			if _, err := DecodeSMOMain(AppendSMOMain(nil, SMOMain{Kind: k})); !errors.Is(err, ErrRecordCorrupt) {
				t.Fatalf("kind %d: %v", k, err)
			}
		}
		v5CheckMainRefusals(t, AppendSMOMain(nil, SMOMain{Kind: SMOMerge}), func(b []byte) error { _, err := DecodeSMOMain(b); return err }, -1)
	})
	t.Run("SYS", func(t *testing.T) {
		for k := SysTokenCreate; k <= SysPageRetire; k++ {
			body := []byte{byte(k), 1, 2}
			if k == SysIDReturn || k == SysPageRetire {
				body = nil // the amendment kinds carry their change in the blocks
			}
			got, gotBody, err := DecodeSysMain(AppendSysMain(nil, k, body))
			if err != nil || got != k || !bytes.Equal(gotBody, body) {
				t.Fatalf("kind %d: %d %v %v", k, got, gotBody, err)
			}
		}
		for _, b := range [][]byte{nil, {0}, {byte(SysPageRetire) + 1}} {
			if _, _, err := DecodeSysMain(b); !errors.Is(err, ErrRecordCorrupt) {
				t.Fatalf("main %v: %v", b, err)
			}
		}
	})
	t.Run("PURGE", func(t *testing.T) {
		for _, k := range []PurgeKind{PurgeRemove, PurgeAdvance} {
			got, body, err := DecodePurgeMain(AppendPurgeMain(nil, k, []byte{9}))
			if err != nil || got != k || !bytes.Equal(body, []byte{9}) {
				t.Fatalf("kind %d: %d %v %v", k, got, body, err)
			}
		}
		for _, b := range [][]byte{nil, {0}, {3}} {
			if _, _, err := DecodePurgeMain(b); !errors.Is(err, ErrRecordCorrupt) {
				t.Fatalf("main %v: %v", b, err)
			}
		}
	})
}

// v5CheckMainRefusals asserts decode refuses every truncation of b, b with one
// trailing byte, and — when reservedAt ≥ 0 — b with a reserved byte set.
func v5CheckMainRefusals(t *testing.T, b []byte, decode func([]byte) error, reservedAt int) {
	t.Helper()
	for n := range len(b) {
		if err := decode(b[:n]); !errors.Is(err, ErrRecordCorrupt) {
			t.Fatalf("truncated to %d/%d bytes: %v", n, len(b), err)
		}
	}
	if err := decode(append(slices.Clone(b), 0, 0, 0, 0, 0, 0, 0, 0)); !errors.Is(err, ErrRecordCorrupt) {
		t.Fatalf("8 trailing bytes: %v", err)
	}
	if reservedAt >= 0 {
		c := slices.Clone(b)
		c[reservedAt] = 1
		if err := decode(c); !errors.Is(err, ErrRecordCorrupt) {
			t.Fatalf("reserved byte %d set: %v", reservedAt, err)
		}
	}
}

// TestV5CheckpointMain: the checkpoint main data (redo LSN, max commit ts,
// per-stream txid high-water, ATT capture positions and entries) round-trips
// through a property, and each encoder and decoder bound is enforced.
func TestV5CheckpointMain(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		redo := rapid.Uint64Range(0, 1<<40).Draw(t, "redo")
		m := &CheckpointMain{
			RedoLSN:         redo,
			MaxCommitTS:     rapid.Uint64().Draw(t, "ts"),
			StreamHighWater: rapid.SliceOfN(rapid.SampledFrom([]uint64{0, 1, 7, 1<<49 - 1, ^uint64(0)}), 0, 8).Draw(t, "hw"),
			CapturePos:      rapid.SliceOfN(rapid.Uint64Range(redo, 1<<41), 0, 4).Draw(t, "capture"),
		}
		if len(m.CapturePos) > 0 {
			for range rapid.IntRange(0, 5).Draw(t, "att") {
				m.ATT = append(m.ATT, ATTEntry{
					TxID:        rapid.Uint64Min(1).Draw(t, "txid"),
					TxHdrPtr:    rapid.Uint64().Draw(t, "hdr"),
					LastUndoPtr: rapid.Uint64().Draw(t, "last"),
					UndoNxtPtr:  rapid.Uint64().Draw(t, "next"),
					Shard:       uint16(rapid.IntRange(0, len(m.CapturePos)-1).Draw(t, "shard")),
					State:       rapid.SampledFrom([]ATTState{ATTActive, ATTAborting}).Draw(t, "state"),
				})
			}
		}
		b, err := AppendCheckpointMain(nil, m)
		if err != nil {
			t.Fatalf("AppendCheckpointMain: %v", err)
		}
		v, err := DecodeCheckpointMain(b)
		if err != nil {
			t.Fatalf("DecodeCheckpointMain: %v", err)
		}
		var want [][2]uint64 // (stream, high-water) of every non-zero high-water
		for s, hw := range m.StreamHighWater {
			if hw != 0 {
				want = append(want, [2]uint64{uint64(s), hw})
			}
		}
		if v.RedoLSN() != m.RedoLSN || v.MaxCommitTS() != m.MaxCommitTS || v.HighWaterCount() != len(want) ||
			v.ShardCount() != len(m.CapturePos) || v.ATTCount() != len(m.ATT) {
			t.Fatalf("view counts differ from %+v", m)
		}
		if len(b) != checkpointFixedBytes+checkpointHWBytes*len(want)+8*len(m.CapturePos)+attEntryBytes*len(m.ATT) {
			t.Fatalf("encoded %d bytes; zero high-waters must not be encoded", len(b))
		}
		for i, e := range want {
			if s, hw := v.HighWater(i); uint64(s) != e[0] || hw != e[1] {
				t.Fatalf("high-water entry %d = (%d, %d), want (%d, %d)", i, s, hw, e[0], e[1])
			}
		}
		for i, p := range m.CapturePos {
			if v.CapturePos(i) != p {
				t.Fatalf("shard %d capture %d, want %d", i, v.CapturePos(i), p)
			}
		}
		for i, e := range m.ATT {
			if got, ok := v.ATT(i); !ok || got != e {
				t.Fatalf("ATT %d: %+v, want %+v", i, got, e)
			}
		}
		s0, hw0 := v.HighWater(-1)
		s1, hw1 := v.HighWater(len(want))
		if _, ok := v.ATT(len(m.ATT)); ok || s0 != -1 || hw0 != 0 || s1 != -1 || hw1 != 0 || v.CapturePos(len(m.CapturePos)) != 0 {
			t.Fatal("an out-of-range accessor reports a value")
		}
		for n := range len(b) {
			if _, err := DecodeCheckpointMain(b[:n]); !errors.Is(err, ErrRecordCorrupt) {
				t.Fatalf("truncated to %d/%d: %v", n, len(b), err)
			}
		}
	})

	valid := func() *CheckpointMain {
		return &CheckpointMain{RedoLSN: 100, StreamHighWater: []uint64{0, 7, 0, 9}, CapturePos: []uint64{100}, ATT: []ATTEntry{{TxID: 1, State: ATTActive}}}
	}
	encodeInvalid := []struct {
		name   string
		mutate func(*CheckpointMain)
	}{
		{"capture below redo", func(m *CheckpointMain) { m.CapturePos[0] = 99 }},
		{"ATT txid 0", func(m *CheckpointMain) { m.ATT[0].TxID = 0 }},
		{"ATT state 0", func(m *CheckpointMain) { m.ATT[0].State = 0 }},
		{"ATT state 3", func(m *CheckpointMain) { m.ATT[0].State = 3 }},
		{"ATT shard out of range", func(m *CheckpointMain) { m.ATT[0].Shard = 1 }},
		{"4097 streams", func(m *CheckpointMain) { m.StreamHighWater = make([]uint64, maxUndoStreams+1) }},
	}
	for _, tc := range encodeInvalid {
		t.Run("encode "+tc.name, func(t *testing.T) {
			m := valid()
			tc.mutate(m)
			if out, err := AppendCheckpointMain([]byte{1}, m); !errors.Is(err, ErrRecordInvalid) || len(out) != 1 {
				t.Fatalf("AppendCheckpointMain = %d bytes, %v; want ErrRecordInvalid, nothing appended", len(out), err)
			}
		})
	}
	good, err := AppendCheckpointMain(nil, valid())
	if err != nil {
		t.Fatalf("AppendCheckpointMain: %v", err)
	}
	hw := checkpointFixedBytes          // two high-water entries: streams 1 and 3
	capture := hw + 2*checkpointHWBytes // one shard
	att := capture + 8                  // one ATT entry
	decodeInvalid := []struct {
		name   string
		mutate func([]byte)
	}{
		{"high-water count 4097", func(b []byte) { binary.LittleEndian.PutUint16(b[16:], maxUndoStreams+1) }},
		{"high-water count understated", func(b []byte) { binary.LittleEndian.PutUint16(b[16:], 1) }},
		{"high-water zero", func(b []byte) { clear(b[hw+checkpointHWBytes+2 : hw+2*checkpointHWBytes]) }},
		{"high-water streams equal", func(b []byte) { binary.LittleEndian.PutUint16(b[hw+checkpointHWBytes:], 1) }},
		{"high-water streams descending", func(b []byte) {
			binary.LittleEndian.PutUint16(b[hw:], 3)
			binary.LittleEndian.PutUint16(b[hw+checkpointHWBytes:], 1)
		}},
		{"high-water stream 4096", func(b []byte) { binary.LittleEndian.PutUint16(b[hw+checkpointHWBytes:], maxUndoStreams) }},
		{"capture below redo", func(b []byte) { binary.LittleEndian.PutUint64(b[capture:], 99) }},
		{"ATT txid 0", func(b []byte) { clear(b[att : att+8]) }},
		{"ATT state 3", func(b []byte) { b[att+32] = 3 }},
		{"ATT reserved byte", func(b []byte) { b[att+33] = 1 }},
		{"ATT shard out of range", func(b []byte) { b[att+34] = 1 }},
		{"ATT reserved u32", func(b []byte) { b[att+36] = 1 }},
		{"entry count overstated", func(b []byte) { binary.LittleEndian.PutUint32(b[20:], 2) }},
		{"entry count huge", func(b []byte) { binary.LittleEndian.PutUint32(b[20:], ^uint32(0)) }},
	}
	for _, tc := range decodeInvalid {
		t.Run("decode "+tc.name, func(t *testing.T) {
			b := slices.Clone(good)
			tc.mutate(b)
			if _, err := DecodeCheckpointMain(b); !errors.Is(err, ErrRecordCorrupt) {
				t.Fatalf("DecodeCheckpointMain = %v, want ErrRecordCorrupt", err)
			}
		})
	}
}

// TestV5DecodeHostileLengthsAllocateNothing feeds decoded lengths and counts
// far beyond the payload (a 1 GiB op stream, 2^32−1 ATT entries, 2^32−1 count
// deltas) and asserts each decoder refuses them without allocating.
func TestV5DecodeHostileLengthsAllocateNothing(t *testing.T) {
	var ops OpBuffer
	ops.Put(64, []byte{1})
	opsBytes, _ := ops.Bytes()
	rec, err := EncodeRecord(nil, &Record{Type: RecSMO, Blocks: []Block{{FileKind: 1, PageNo: 1, Ops: opsBytes}}, Main: AppendSMOMain(nil, SMOMain{Kind: SMOSplit})})
	if err != nil {
		t.Fatalf("EncodeRecord: %v", err)
	}
	binary.LittleEndian.PutUint32(rec[RecordHeaderBytes+16:], 1<<30)
	ckpt := make([]byte, checkpointFixedBytes)
	binary.LittleEndian.PutUint32(ckpt[20:], ^uint32(0))
	commit := make([]byte, commitMainFixedBytes)
	binary.LittleEndian.PutUint32(commit[16:], ^uint32(0))
	put := []byte{byte(OpPut), 64, 0, 0xFF, 0xFF}
	cases := []struct {
		name string
		run  func() error
	}{
		{"DecodeRecord", func() error { _, err := DecodeRecord(rec); return err }},
		{"DecodeCheckpointMain", func() error { _, err := DecodeCheckpointMain(ckpt); return err }},
		{"DecodeCommitMain", func() error { _, err := DecodeCommitMain(commit); return err }},
		{"ValidateOps", func() error { return ValidateOps(put, 0) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.run(); !errors.Is(err, ErrRecordCorrupt) {
				t.Fatalf("err %v, want ErrRecordCorrupt", err)
			}
			// The error path formats its message; nothing sized by the
			// hostile value (at least 1 GiB) may be allocated.
			if n := v5AllocBytesPerRun(func() { _ = tc.run() }); n > 64<<10 {
				t.Fatalf("refusing a hostile length allocates %d bytes per call", n)
			}
		})
	}
	valid := v5SampleRecords(t)["CHECKPOINT"]
	if n := testing.AllocsPerRun(100, func() {
		v, err := DecodeRecord(valid)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodeCheckpointMain(v.Main()); err != nil {
			t.Fatal(err)
		}
	}); n != 0 {
		t.Fatalf("decoding a valid CHECKPOINT record allocates %.0f times, want 0", n)
	}
}

// v5AllocBytesPerRun returns the mean bytes f allocates per call over 20 calls.
func v5AllocBytesPerRun(f func()) uint64 {
	const runs = 20
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	for range runs {
		f()
	}
	runtime.ReadMemStats(&b)
	return (b.TotalAlloc - a.TotalAlloc) / runs
}
