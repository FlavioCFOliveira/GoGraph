package wal

import (
	"bytes"
	"errors"
	"hash/crc32"
	"testing"
)

// crc32Castagnoli is the payload CRC a frame header covers.
func crc32Castagnoli(b []byte) uint32 { return crc32.Update(0, castagnoli, b) }

// Fuzz targets for every decoder of untrusted WAL v5 bytes (sprint 382 task
// 3479; CLAUDE.md: a fuzz target for every decoder of on-disk bytes). Each
// target asserts no panic, and every accepted input is checked differentially:
// re-encoding what the decoder returned reproduces the input byte for byte.

// FuzzV5DecodeRecord: DecodeRecord accepts only records EncodeRecord
// reproduces exactly from the decoded view, and every other input fails with
// ErrRecordCorrupt.
func FuzzV5DecodeRecord(f *testing.F) {
	for _, b := range v5SampleRecords(f) {
		f.Add(b)
	}
	var wi OpBuffer
	wi.Init(pageTypeBTreeLeaf, 1, v5FixedInitHdr(8))
	wi.FixedInsert(0, make([]byte, 8))
	wiOps, _ := wi.Bytes()
	if b, err := EncodeRecord(nil, &Record{Type: RecSMO, Blocks: []Block{{FileKind: 5, PageNo: 3, WillInit: true, Ops: wiOps}}, Main: AppendSMOMain(nil, SMOMain{Kind: SMOSplit})}); err == nil {
		f.Add(b)
	}
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, payload []byte) {
		v, err := DecodeRecord(payload)
		if err != nil {
			if !errors.Is(err, ErrRecordCorrupt) {
				t.Fatalf("DecodeRecord error %v does not wrap ErrRecordCorrupt", err)
			}
			return
		}
		r := Record{Type: v.Type(), TxID: v.TxID(), Main: v.Main()}
		c := v.Blocks()
		for {
			b, ok := c.Next()
			if !ok {
				break
			}
			blk := Block{FileKind: b.FileKind, PageNo: b.PageNo, Ops: b.Ops, WillInit: b.Flags&BlockWillInit != 0}
			if b.Flags&BlockImage != 0 {
				page := make([]byte, PageSize)
				if err := b.RestoreImage(page); err != nil {
					t.Fatalf("RestoreImage of a decoded image block: %v", err)
				}
				blk.Image, blk.HoleOffset, blk.HoleBytes = page, b.HoleOffset, b.HoleBytes
			}
			// The op parser must never panic, whatever width it is given.
			_ = ValidateOps(b.Ops, 0)
			_ = ValidateOps(b.Ops, 8)
			r.Blocks = append(r.Blocks, blk)
		}
		if len(r.Blocks) != v.BlockCount() {
			t.Fatalf("cursor yielded %d blocks, header says %d", len(r.Blocks), v.BlockCount())
		}
		v5FuzzMain(t, r.Type, r.Main)
		enc, err := EncodeRecord(nil, &r)
		if err != nil {
			t.Fatalf("re-encoding a decoded record: %v", err)
		}
		if !bytes.Equal(enc, payload) {
			t.Fatalf("re-encoding a decoded record differs from the input (%d vs %d bytes)", len(enc), len(payload))
		}
	})
}

// v5FuzzMain decodes main as the main data of t and, when it is accepted,
// asserts that re-encoding it reproduces it exactly.
func v5FuzzMain(t *testing.T, typ RecordType, main []byte) {
	t.Helper()
	var (
		enc []byte
		err error
	)
	switch typ {
	case RecWrite:
		var m WriteMain
		if m, err = DecodeWriteMain(main); err == nil {
			enc = AppendWriteMain(nil, m)
		}
	case RecTxBegin:
		var m TxBeginMain
		if m, err = DecodeTxBeginMain(main); err == nil {
			enc = AppendTxBeginMain(nil, m)
		}
	case RecCommit:
		var v CommitView
		if v, err = DecodeCommitMain(main); err == nil {
			m := CommitMain{CommitTS: v.CommitTS(), TxHdrPtr: v.TxHdrPtr()}
			for i := range v.DeltaCount() {
				d, _ := v.Delta(i)
				m.Deltas = append(m.Deltas, d)
			}
			enc, err = AppendCommitMain(nil, m)
		}
	case RecCLR:
		var p uint64
		if p, err = DecodeCLRMain(main); err == nil {
			enc = AppendCLRMain(nil, p)
		}
	case RecEnd:
		var p uint64
		if p, err = DecodeEndMain(main); err == nil {
			enc = AppendEndMain(nil, p)
		}
	case RecUndoPageInit:
		var s uint16
		if s, err = DecodeUndoPageInitMain(main); err == nil {
			enc = AppendUndoPageInitMain(nil, s)
		}
	case RecSMO:
		var m SMOMain
		if m, err = DecodeSMOMain(main); err == nil {
			enc = AppendSMOMain(nil, m)
		}
	case RecSys:
		var (
			k    SysKind
			body []byte
		)
		if k, body, err = DecodeSysMain(main); err == nil {
			enc = AppendSysMain(nil, k, body)
		}
	case RecPurge:
		var (
			k    PurgeKind
			body []byte
		)
		if k, body, err = DecodePurgeMain(main); err == nil {
			enc = AppendPurgeMain(nil, k, body)
		}
	case RecCheckpoint:
		var v CheckpointView
		if v, err = DecodeCheckpointMain(main); err == nil {
			m := &CheckpointMain{RedoLSN: v.RedoLSN(), MaxCommitTS: v.MaxCommitTS()}
			if k := v.HighWaterCount(); k > 0 {
				last, _ := v.HighWater(k - 1)
				m.StreamHighWater = make([]uint64, last+1)
				for i := range k {
					s, hw := v.HighWater(i)
					m.StreamHighWater[s] = hw
				}
			}
			for i := range v.ShardCount() {
				m.CapturePos = append(m.CapturePos, v.CapturePos(i))
			}
			for i := range v.ATTCount() {
				e, _ := v.ATT(i)
				m.ATT = append(m.ATT, e)
			}
			enc, err = AppendCheckpointMain(nil, m)
		}
	}
	if err != nil {
		if !errors.Is(err, ErrRecordCorrupt) {
			t.Fatalf("main data of type %#x: error %v does not wrap ErrRecordCorrupt", typ, err)
		}
		return
	}
	if !bytes.Equal(enc, main) {
		t.Fatalf("main data of type %#x does not re-encode to its input", typ)
	}
}

// FuzzV5DecodeMain drives every main-data decoder directly: the first byte
// selects the record type.
func FuzzV5DecodeMain(f *testing.F) {
	for name, b := range v5SampleRecords(f) {
		v, err := DecodeRecord(b)
		if err != nil {
			f.Fatalf("%s: %v", name, err)
		}
		f.Add(append([]byte{byte(v.Type())}, v.Main()...))
	}
	commit, _ := AppendCommitMain(nil, CommitMain{CommitTS: 1, Deltas: []CountDelta{{Delta: -1}}})
	f.Add(append([]byte{byte(RecCommit)}, commit...))
	f.Add([]byte{byte(RecSys), byte(SysIDReturn)})
	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) == 0 {
			return
		}
		v5FuzzMain(t, RecordType(in[0]%uint8(RecCheckpoint)+1), in[1:])
	})
}

// FuzzV5ValidateOps: the op parser never panics, ValidateOps and a cursor walk
// agree, and every accepted op lies inside the stream.
func FuzzV5ValidateOps(f *testing.F) {
	var o OpBuffer
	o.Init(pageTypeBTreeLeaf, 3, v5FixedInitHdr(16))
	o.FixedAppend(1, make([]byte, 16))
	o.Put(64, []byte{1, 2})
	o.MapSet(7, 3)
	o.UnitsSet(0, 255, 1)
	o.DynRetire()
	o.MetaSet(63, 1)
	o.Append(make([]byte, 16))
	o.SlotInsert(1, make([]byte, 8))
	seed, _ := o.Bytes()
	f.Add(seed, uint16(0))
	f.Add(seed[12+24:], uint16(16))
	f.Fuzz(func(t *testing.T, ops []byte, width uint16) {
		verr := ValidateOps(ops, width)
		c := NewOpCursor(ops, width)
		total := 0
		for {
			op, ok, err := c.Next()
			if err != nil {
				if !errors.Is(err, ErrRecordCorrupt) || verr == nil {
					t.Fatalf("cursor error %v, ValidateOps %v", err, verr)
				}
				return
			}
			if !ok {
				break
			}
			total++
			if len(op.Data) > len(ops) {
				t.Fatalf("op data of %d bytes from a %d-byte stream", len(op.Data), len(ops))
			}
		}
		if verr != nil {
			t.Fatalf("ValidateOps = %v but the cursor accepted %d ops", verr, total)
		}
	})
}

// FuzzV5DecodePaged: the paged frame decoder never panics, accepts only
// version-6 frames, and a frame it accepts round-trips through the header
// encoder.
func FuzzV5DecodePaged(f *testing.F) {
	hdr := make([]byte, PagedHeaderSize)
	payload := v5SampleRecords(f)["END"]
	putPagedHeader(hdr, &frameHeader{length: uint32(len(payload)), pos: 4096, prevLen: 40, storeID: 0xABCD, durablePos: 4000, payloadCRC: crc32Castagnoli(payload)})
	f.Add(append(bytes.Clone(hdr), payload...))
	f.Add(hdr[:PagedHeaderSize-1])
	f.Fuzz(func(t *testing.T, in []byte) {
		fr, err := DecodePaged(bytes.NewReader(in))
		if err != nil {
			return
		}
		if fr.Version != PagedVersion {
			t.Fatalf("DecodePaged accepted version %d", fr.Version)
		}
		h := make([]byte, PagedHeaderSize, PagedHeaderSize+len(fr.Payload))
		putPagedHeader(h, &frameHeader{length: uint32(len(fr.Payload)), pos: fr.Pos, prevLen: fr.PrevLen, storeID: fr.StoreID, durablePos: fr.DurablePos, payloadCRC: crc32Castagnoli(fr.Payload)})
		if !bytes.Equal(append(h, fr.Payload...), in[:PagedHeaderSize+len(fr.Payload)]) {
			t.Fatal("an accepted frame does not re-encode to its input")
		}
		if _, err := Decode(bytes.NewReader(in)); !errors.Is(err, ErrUnsupportedVersion) {
			t.Fatalf("the current-engine decoder accepted a paged frame: %v", err)
		}
	})
}
