package walconf_test

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Codec rows of the WAL suite: they do not depend on the filesystem backend,
// so they run once here instead of once per backend in walconf.Run.

// randOp appends one random, valid op to a fresh buffer and returns its bytes,
// or nil when the drawn arguments were refused.
func randOp(r *rand.Rand) []byte {
	var o wal.OpBuffer
	off := uint16(32 + 8*r.IntN((wal.PageSize-64)/8))
	switch r.IntN(8) {
	case 0:
		o.Put(off, randgen.Bytes(r, 1+r.IntN(min(64, wal.PageSize-int(off)))))
	case 1:
		o.Zero(off, uint16(1+r.IntN(min(512, wal.PageSize-int(off)))))
	case 2:
		lower := uint16(32 + 8*r.IntN(100))
		upper := lower + uint16(8*r.IntN(100))
		o.Hdr(lower, upper, uint16(r.IntN(64)))
	case 3:
		o.MetaSet(uint8(r.IntN(64)), randgen.Uint64(r, 0, ^uint64(0)))
	case 4:
		o.MapSet(r.Uint32N(65408), uint8(r.IntN(4)))
	case 5:
		o.SlotDelete(uint16(r.IntN(100)))
	case 6:
		o.SlotTruncate(uint16(r.IntN(100)))
	default:
		o.Append(make([]byte, 8*(2+r.IntN(8))))
	}
	b, err := o.Bytes()
	if err != nil {
		return nil
	}
	return slices.Clone(b)
}

// randOps returns a stream of up to n valid ops and the end offset of each.
func randOps(r *rand.Rand, n int, willInit bool) ([]byte, []int) {
	var s []byte
	var ends []int
	if willInit {
		var o wal.OpBuffer
		o.Init(uint8(1+r.IntN(12)), r.Uint64(), randgen.Bytes(r, r.IntN(33)))
		b, err := o.Bytes()
		if err == nil {
			s = append(s, b...)
			ends = append(ends, len(s))
		}
	}
	for range n {
		if b := randOp(r); b != nil {
			s = append(s, b...)
			ends = append(ends, len(s))
		}
	}
	return s, ends
}

// TestFrameRoundTrip encodes and decodes frames of every version Encode
// writes, and checks that truncation and a payload flip are detected.
func TestFrameRoundTrip(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 200) {
		f := wal.Frame{Version: uint16(1 + r.IntN(int(wal.CurrentVersion))), Payload: randgen.Bytes(r, r.IntN(3000))}
		if f.Version >= wal.PositionedVersion {
			f.Pos = randgen.Uint64(r, 0, 1<<62)
			f.StoreID = randgen.Uint64(r, 1, ^uint64(0))
			f.PrevLen = uint32(randgen.Uint64(r, 0, 1<<31))
		}
		var buf bytes.Buffer
		n, err := wal.Encode(&buf, f)
		if err != nil {
			t.Fatalf("Encode(v%d, %d bytes): %v", f.Version, len(f.Payload), err)
		}
		if n != buf.Len() || n != wal.FrameSize(f) {
			t.Fatalf("Encode wrote %d bytes (buffer %d), FrameSize %d", n, buf.Len(), wal.FrameSize(f))
		}
		enc := slices.Clone(buf.Bytes())
		got, err := wal.Decode(bytes.NewReader(enc))
		if err != nil {
			t.Fatalf("Decode(v%d): %v", f.Version, err)
		}
		if got.Version != f.Version || got.Pos != f.Pos || got.StoreID != f.StoreID || got.PrevLen != f.PrevLen || !bytes.Equal(got.Payload, f.Payload) {
			t.Fatalf("frame round trip: got %+v, want %+v", got, f)
		}
		cut := r.IntN(len(enc))
		if _, err := wal.Decode(bytes.NewReader(enc[:cut])); cut > 0 && !errors.Is(err, wal.ErrTornFrame) {
			t.Fatalf("Decode of a frame cut at %d of %d bytes: %v, want wal.ErrTornFrame", cut, len(enc), err)
		}
		if len(f.Payload) > 0 {
			bad := slices.Clone(enc)
			bad[len(bad)-1-r.IntN(len(f.Payload))] ^= byte(1) << r.IntN(8)
			if _, err := wal.Decode(bytes.NewReader(bad)); !errors.Is(err, wal.ErrCRCMismatch) {
				t.Fatalf("Decode of a frame with a flipped payload bit: %v, want wal.ErrCRCMismatch", err)
			}
		}
	}
}

// recordTypes are the record types with their txid rule: 0 none, 1 non-zero,
// 2 either.
var recordTypes = []struct {
	t    wal.RecordType
	txid int
}{
	{wal.RecWrite, 1}, {wal.RecTxBegin, 1}, {wal.RecCommit, 1}, {wal.RecCLR, 1}, {wal.RecEnd, 1},
	{wal.RecUndoPageInit, 1}, {wal.RecSMO, 0}, {wal.RecSys, 2}, {wal.RecPurge, 1}, {wal.RecCheckpoint, 0},
}

// TestRecordRoundTrip encodes random v5 records with image and op blocks and
// decodes them back.
func TestRecordRoundTrip(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 150) {
		rt := testfw.Pick(r, recordTypes)
		rec := wal.Record{Type: rt.t, Main: randgen.Bytes(r, r.IntN(200))}
		if rt.txid == 1 || (rt.txid == 2 && r.IntN(2) == 0) {
			rec.TxID = randgen.Uint64(r, 1, ^uint64(0))
		}
		var images [][]byte
		if rt.t != wal.RecCheckpoint {
			for range r.IntN(4) {
				b := wal.Block{FileKind: uint8(1 + r.IntN(6)), PageNo: randgen.Uint64(r, 1, 1<<48-1)}
				if r.IntN(3) == 0 {
					img := randgen.Bytes(r, wal.PageSize)
					if r.IntN(2) == 0 {
						off := 32 + 8*r.IntN(1000)
						n := 8 * r.IntN((wal.PageSize-off)/8+1)
						clear(img[off : off+n])
						b.HoleOffset, b.HoleBytes = uint16(off), uint16(n)
						if n == 0 {
							b.HoleOffset = 0
						}
					}
					b.Image = img
					images = append(images, img)
				} else {
					b.WillInit = r.IntN(3) == 0
					b.Ops, _ = randOps(r, 1+r.IntN(5), b.WillInit)
					if len(b.Ops) == 0 {
						b.WillInit = false
						b.Ops = randOp(r)
						for b.Ops == nil {
							b.Ops = randOp(r)
						}
					}
					images = append(images, nil)
				}
				rec.Blocks = append(rec.Blocks, b)
			}
		}
		size, err := wal.RecordSize(&rec)
		if err != nil {
			t.Fatalf("RecordSize(%+v): %v", rec, err)
		}
		enc, err := wal.EncodeRecord(nil, &rec)
		if err != nil {
			t.Fatalf("EncodeRecord: %v", err)
		}
		if len(enc) != size {
			t.Fatalf("EncodeRecord produced %d bytes, RecordSize %d", len(enc), size)
		}
		v, err := wal.DecodeRecord(enc)
		if err != nil {
			t.Fatalf("DecodeRecord: %v", err)
		}
		if v.Type() != rec.Type || v.TxID() != rec.TxID || !bytes.Equal(v.Main(), rec.Main) || v.BlockCount() != len(rec.Blocks) {
			t.Fatalf("record round trip: type %d txid %d main %d blocks %d, want %d %d %d %d",
				v.Type(), v.TxID(), len(v.Main()), v.BlockCount(), rec.Type, rec.TxID, len(rec.Main), len(rec.Blocks))
		}
		c := v.Blocks()
		page := make([]byte, wal.PageSize)
		for i, b := range rec.Blocks {
			bv, ok := c.Next()
			if !ok {
				t.Fatalf("block %d missing", i)
			}
			if bv.FileKind != b.FileKind || bv.PageNo != b.PageNo || !bytes.Equal(bv.Ops, b.Ops) || bv.HoleOffset != b.HoleOffset || bv.HoleBytes != b.HoleBytes {
				t.Fatalf("block %d: got %+v, want kind %d page %d ops %d hole %d+%d", i, bv, b.FileKind, b.PageNo, len(b.Ops), b.HoleOffset, b.HoleBytes)
			}
			if b.WillInit != (bv.Flags&wal.BlockWillInit != 0) {
				t.Fatalf("block %d: WILL_INIT %v, flags %#x", i, b.WillInit, bv.Flags)
			}
			if images[i] != nil {
				if err := bv.RestoreImage(page); err != nil || !bytes.Equal(page, images[i]) {
					t.Fatalf("block %d: RestoreImage err %v or image differs", i, err)
				}
			} else if err := wal.ValidateOps(bv.Ops, 0); err != nil {
				t.Fatalf("block %d: ValidateOps of an encoded stream: %v", i, err)
			}
		}
		if _, ok := c.Next(); ok {
			t.Fatalf("an extra block after %d", len(rec.Blocks))
		}
		if len(enc) > wal.RecordHeaderBytes {
			if _, err := wal.DecodeRecord(enc[:len(enc)-1]); !errors.Is(err, wal.ErrRecordCorrupt) {
				t.Fatalf("DecodeRecord of a record one byte short: %v, want wal.ErrRecordCorrupt", err)
			}
		}
	}
}

// TestMainRoundTrips round-trips every main-data codec with biased values.
func TestMainRoundTrips(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	u64 := func() uint64 { return randgen.Uint64(r, 0, ^uint64(0)) }
	for range testfw.AtLeast(r, 100) {
		checkCommitMain(t, r)
		checkCheckpointMain(t, r)
		tb := wal.TxBeginMain{TxHdrPtr: u64(), Stream: uint16(r.IntN(4096))}
		if got, err := wal.DecodeTxBeginMain(wal.AppendTxBeginMain(nil, tb)); err != nil || got != tb {
			t.Fatalf("TX_BEGIN round trip: %+v %v, want %+v", got, err, tb)
		}
		wm := wal.WriteMain{UndoPtr: u64(), CID: uint32(u64())}
		if got, err := wal.DecodeWriteMain(wal.AppendWriteMain(nil, wm)); err != nil || got != wm {
			t.Fatalf("WRITE round trip: %+v %v, want %+v", got, err, wm)
		}
		sm := wal.SMOMain{TreeID: uint32(u64()), Kind: wal.SMOKind(1 + r.IntN(7))}
		if got, err := wal.DecodeSMOMain(wal.AppendSMOMain(nil, sm)); err != nil || got != sm {
			t.Fatalf("SMO round trip: %+v %v, want %+v", got, err, sm)
		}
		if _, err := wal.DecodeSMOMain(wal.AppendSMOMain(nil, wal.SMOMain{Kind: 0})); !errors.Is(err, wal.ErrRecordCorrupt) {
			t.Fatalf("DecodeSMOMain of kind 0: %v", err)
		}
		p := u64()
		if got, err := wal.DecodeCLRMain(wal.AppendCLRMain(nil, p)); err != nil || got != p {
			t.Fatalf("CLR round trip: %d %v, want %d", got, err, p)
		}
		if got, err := wal.DecodeEndMain(wal.AppendEndMain(nil, p)); err != nil || got != p {
			t.Fatalf("END round trip: %d %v, want %d", got, err, p)
		}
		st := uint16(r.IntN(4096))
		if got, err := wal.DecodeUndoPageInitMain(wal.AppendUndoPageInitMain(nil, st)); err != nil || got != st {
			t.Fatalf("UNDO_PAGE_INIT round trip: %d %v, want %d", got, err, st)
		}
		body := randgen.Bytes(r, r.IntN(100))
		sk := wal.SysKind(1 + r.IntN(int(wal.SysPageRetire)))
		if k, b, err := wal.DecodeSysMain(wal.AppendSysMain(nil, sk, body)); err != nil || k != sk || !bytes.Equal(b, body) {
			t.Fatalf("SYS round trip: %d %v", k, err)
		}
		if _, _, err := wal.DecodeSysMain([]byte{0}); !errors.Is(err, wal.ErrRecordCorrupt) {
			t.Fatalf("DecodeSysMain of kind 0: %v", err)
		}
		pk := wal.PurgeKind(1 + r.IntN(2))
		if k, b, err := wal.DecodePurgeMain(wal.AppendPurgeMain(nil, pk, body)); err != nil || k != pk || !bytes.Equal(b, body) {
			t.Fatalf("PURGE round trip: %d %v", k, err)
		}
		shard := uint8(r.IntN(256))
		if s, l, ok, err := wal.DecodeReserveIDs(wal.AppendReserveIDs(nil, shard, p)); err != nil || !ok || s != shard || l != p {
			t.Fatalf("ReserveIDs round trip: %d %d %v %v", s, l, ok, err)
		}
		var next [256]uint64
		for i := range next {
			next[i] = u64()
		}
		if got, ok, err := wal.DecodeNextIDsExact(wal.AppendNextIDsExact(nil, &next)); err != nil || !ok || got != next {
			t.Fatalf("NextIDsExact round trip: ok %v err %v", ok, err)
		}
	}
}

// TestValidateOpsTruncation requires every cut of a valid op stream inside an
// op to be refused and every cut at an op boundary to be accepted.
func TestValidateOpsTruncation(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 30) {
		ops, ends := randOps(r, 2+r.IntN(6), r.IntN(2) == 0)
		if err := wal.ValidateOps(ops, 0); err != nil {
			t.Fatalf("ValidateOps of a valid stream: %v", err)
		}
		for cut := 1; cut < len(ops); cut++ {
			err := wal.ValidateOps(ops[:cut], 0)
			boundary := slices.Contains(ends, cut)
			if boundary && err != nil {
				t.Fatalf("ValidateOps of a stream cut at op boundary %d: %v", cut, err)
			}
			if !boundary && !errors.Is(err, wal.ErrRecordCorrupt) {
				t.Fatalf("ValidateOps of a stream cut inside an op at %d of %d (boundaries %v): %v, want wal.ErrRecordCorrupt", cut, len(ops), ends, err)
			}
		}
	}
}

// checkCommitMain round-trips one random COMMIT main data.
func checkCommitMain(t *testing.T, r *rand.Rand) {
	t.Helper()
	u64 := func() uint64 { return randgen.Uint64(r, 0, ^uint64(0)) }
	cm := wal.CommitMain{CommitTS: u64(), TxHdrPtr: u64()}
	for range r.IntN(20) {
		var d wal.CountDelta
		copy(d.Key[:], randgen.Bytes(r, len(d.Key)))
		d.Delta = randgen.Int64(r, -1<<63, 1<<63-1)
		cm.Deltas = append(cm.Deltas, d)
	}
	enc, err := wal.AppendCommitMain(nil, cm)
	if err != nil {
		t.Fatalf("AppendCommitMain: %v", err)
	}
	cv, err := wal.DecodeCommitMain(enc)
	if err != nil || cv.CommitTS() != cm.CommitTS || cv.TxHdrPtr() != cm.TxHdrPtr || cv.DeltaCount() != len(cm.Deltas) {
		t.Fatalf("COMMIT round trip: err %v ts %d ptr %d deltas %d", err, cv.CommitTS(), cv.TxHdrPtr(), cv.DeltaCount())
	}
	for i, d := range cm.Deltas {
		if got, ok := cv.Delta(i); !ok || got != d {
			t.Fatalf("COMMIT delta %d: %+v, want %+v", i, got, d)
		}
	}
	if _, err := wal.DecodeCommitMain(enc[:len(enc)-1]); !errors.Is(err, wal.ErrRecordCorrupt) {
		t.Fatalf("DecodeCommitMain of a short main: %v", err)
	}
}

// checkCheckpointMain round-trips one random CHECKPOINT main data.
func checkCheckpointMain(t *testing.T, r *rand.Rand) {
	t.Helper()
	u64 := func() uint64 { return randgen.Uint64(r, 0, ^uint64(0)) }
	ck := wal.CheckpointMain{RedoLSN: randgen.Uint64(r, 0, 1<<62), MaxCommitTS: u64()}
	for range r.IntN(5) {
		ck.CapturePos = append(ck.CapturePos, ck.RedoLSN+randgen.Uint64(r, 0, 1<<20))
	}
	ck.StreamHighWater = make([]uint64, r.IntN(4097))
	for i := range ck.StreamHighWater {
		if r.IntN(50) == 0 {
			ck.StreamHighWater[i] = randgen.Uint64(r, 1, 1<<49-1)
		}
	}
	if len(ck.CapturePos) > 0 {
		for range r.IntN(6) {
			ck.ATT = append(ck.ATT, wal.ATTEntry{TxID: randgen.Uint64(r, 1, ^uint64(0)), TxHdrPtr: u64(), LastUndoPtr: u64(), UndoNxtPtr: u64(),
				Shard: uint16(r.IntN(len(ck.CapturePos))), State: wal.ATTState(1 + r.IntN(2))})
		}
	}
	enc, err := wal.AppendCheckpointMain(nil, &ck)
	if err != nil {
		t.Fatalf("AppendCheckpointMain: %v", err)
	}
	kv, err := wal.DecodeCheckpointMain(enc)
	if err != nil || kv.RedoLSN() != ck.RedoLSN || kv.MaxCommitTS() != ck.MaxCommitTS || kv.ShardCount() != len(ck.CapturePos) || kv.ATTCount() != len(ck.ATT) {
		t.Fatalf("CHECKPOINT round trip: err %v", err)
	}
	for i, p := range ck.CapturePos {
		if kv.CapturePos(i) != p {
			t.Fatalf("CHECKPOINT capture %d: %d, want %d", i, kv.CapturePos(i), p)
		}
	}
	j := 0
	for s, hw := range ck.StreamHighWater {
		if hw == 0 {
			continue
		}
		if gs, ghw := kv.HighWater(j); gs != s || ghw != hw {
			t.Fatalf("CHECKPOINT high-water %d: (%d, %d), want (%d, %d)", j, gs, ghw, s, hw)
		}
		j++
	}
	if kv.HighWaterCount() != j {
		t.Fatalf("CHECKPOINT high-water count %d, want %d", kv.HighWaterCount(), j)
	}
	for i, e := range ck.ATT {
		if got, ok := kv.ATT(i); !ok || got != e {
			t.Fatalf("CHECKPOINT ATT %d: %+v, want %+v", i, got, e)
		}
	}
}
