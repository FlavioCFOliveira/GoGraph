package undo

import (
	"bytes"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// reencode rebuilds the bytes of a decoded record with the encoders; every
// accepted record is canonical.
func reencode(t *testing.T, r *Record) []byte {
	t.Helper()
	switch r.Kind {
	case KindTxHdr:
		return encodeTxHdr(nil, r.TxID, r.CommitTS, r.PrevTxHdr, r.State, r.TxFlags)
	case KindUpdate:
		u := Update{Key: r.Key, Image: r.Image, PrevHeader: r.PrevHeader, TargetID: r.TargetID, CID: r.CID, TargetKind: r.TargetKind, Flags: r.Flags}
		return encodeUpdate(nil, r.TxID, &u, r.Bytes)
	case KindIndexInsert:
		return encodeIndexInsert(nil, r.TxID, r.TreeID, r.Key, r.Bytes)
	case KindIndexBit:
		return encodeIndexBit(nil, r.TxID, r.TreeID, r.Bit, r.KeyWords[0], r.KeyWords[1])
	case KindChainAlloc:
		return encodeChainAlloc(nil, r.TxID, r.ChainFirst, r.ChainPages)
	}
	t.Fatalf("accepted unknown kind %d", r.Kind)
	return nil
}

func FuzzDecodeRecord(f *testing.F) {
	f.Add(encodeTxHdr(nil, testTxID, 0, MakePtr(3, 64), TxActive, 0), uint16(testStream))
	u := Update{Key: []byte("key"), Image: []byte{1, 2, 3}, TargetKind: TargetUserKey, Flags: FlagPurgeAction}
	n, _ := checkUpdate(&u)
	f.Add(encodeUpdate(nil, testTxID, &u, n), uint16(testStream))
	f.Add(encodeIndexInsert(nil, testTxID, 7, []byte{1}, IndexInsertBytes(1)), uint16(testStream))
	withID := encodeUpdate(nil, testTxID, &u, n)
	withID[24] = 1 // user-key UPDATE with a target id: refused
	f.Add(withID, uint16(testStream))
	f.Add(encodeIndexBit(nil, testTxID, 7, 3, 1, 2), uint16(testStream))
	f.Add(encodeChainAlloc(nil, testTxID, 9<<16, 1), uint16(testStream))
	f.Fuzz(func(t *testing.T, b []byte, stream uint16) {
		r, err := decodeRecord(b, MakePtr(20, 64), uint32(stream))
		if err != nil {
			if !errors.Is(err, ErrCorrupt) || !errors.Is(err, pagefile.ErrCorrupt) {
				t.Fatalf("decodeRecord error %v is not typed", err)
			}
			return
		}
		if r.Bytes != len(b) {
			t.Fatalf("Bytes %d for a %d-byte record", r.Bytes, len(b))
		}
		if again := reencode(t, &r); !bytes.Equal(again, b) {
			t.Fatalf("accepted %v record does not re-encode identically", r.Kind)
		}
		if r.Kind == KindUpdate {
			if _, err := checkUpdate(&Update{Key: r.Key, Image: r.Image, TargetID: r.TargetID, TargetKind: r.TargetKind, Flags: r.Flags}); err != nil {
				t.Fatalf("accepted UPDATE the encoder refuses: %v", err)
			}
		}
	})
}

func FuzzUndoPageHeaders(f *testing.F) {
	w := pageWords(3, 1, 0)
	f.Add(w[0], w[1], w[2], w[3], w[4], w[5], w[6], w[7], uint64(12), uint64(0), uint64(0), uint64(0), uint64(0))
	f.Fuzz(func(t *testing.T, w0, w1, w2, w3, w4, w5, w6, w7, page, d0, d1, d2, d3 uint64) {
		pw := [8]uint64{w0, w1, w2, w3, w4, w5, w6, w7}
		pi := DecodePageInfo(&pw)
		if err := pi.Validate(page); err != nil {
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("Validate error %v is not typed", err)
			}
		} else if pi.Header.Lower > pagefile.PageSize || pi.Stream >= MaxStreams || int(pi.FirstTxHdrOff) >= int(pi.Header.Lower) && pi.FirstTxHdrOff != 0 {
			t.Fatalf("accepted undo page info out of range: %+v", pi)
		}
		e, err := DecodeDirEntry([4]uint64{d0, d1, d2, d3}, 3)
		if err != nil {
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("DecodeDirEntry error %v is not typed", err)
			}
			return
		}
		if e.TailPage != 0 && !e.Head.shapeOK() {
			t.Fatal("accepted directory entry with an unshaped head")
		}
	})
}
