package undo

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

const testStream = 5

var testTxID = mvcc.MakeTxID(testStream, 9, mvcc.ImplicitTxBit)

// le writes v at off of b, little-endian, with the given width.
func le(b []byte, off, width int, v uint64) {
	for i := range width {
		b[off+i] = byte(v >> (8 * i))
	}
}

func TestTxHdrGoldenVector(t *testing.T) {
	prev := MakePtr(14, 64)
	got := encodeTxHdr(nil, testTxID, 77, prev, TxCommitted, TxFlagHasPurgeWork)
	// §13.3 TXHDR (48 B): frame header, txid @8, commitTS @16, prevTxHdr @24,
	// state @32, txFlags @33, trailer @40.
	want := make([]byte, 48)
	le(want, 0, 1, 1)
	le(want, 4, 4, 48)
	le(want, 8, 8, testTxID)
	le(want, 16, 8, 77)
	le(want, 24, 8, uint64(prev))
	want[32], want[33] = 2, 1
	le(want, 40, 4, 48)
	if !bytes.Equal(got, want) {
		t.Fatalf("TXHDR = %x\nwant  %x", got, want)
	}
	r, err := decodeRecord(got, MakePtr(20, 64), testStream)
	if err != nil {
		t.Fatal(err)
	}
	if r.Kind != KindTxHdr || r.TxID != testTxID || r.CommitTS != 77 || r.PrevTxHdr != prev || r.State != TxCommitted || r.TxFlags != 1 || r.Bytes != 48 {
		t.Fatalf("decoded TXHDR = %+v", r)
	}
}

func TestUpdateGoldenVector(t *testing.T) {
	u := Update{
		Key: []byte{1, 2, 3, 4}, Image: []byte{9, 8, 7, 6, 5, 4, 3, 2, 1},
		PrevHeader: [3]uint64{0x11, 0x22, 0x33}, TargetID: 0, CID: 0x01020304, TargetKind: TargetSchema,
		Flags: FlagPurgeAction | FlagDelete,
	}
	n, err := checkUpdate(&u)
	if err != nil || n != 72+8+16 {
		t.Fatalf("checkUpdate = %d, %v", n, err)
	}
	got := encodeUpdate(nil, testTxID, &u, n)
	want := make([]byte, n)
	le(want, 0, 1, 2)
	le(want, 1, 1, 0b101) // PURGE_ACTION | DELETE
	le(want, 4, 4, uint64(n))
	le(want, 8, 8, testTxID)
	le(want, 16, 4, 0x01020304)
	want[20] = 4 // targetKind SCHEMA
	le(want, 22, 2, 4)
	le(want, 32, 8, 0x11)
	le(want, 40, 8, 0x22)
	le(want, 48, 8, 0x33)
	le(want, 56, 4, 9)
	copy(want[64:], u.Key)
	copy(want[72:], u.Image)
	le(want, n-8, 4, uint64(n))
	if !bytes.Equal(got, want) {
		t.Fatalf("UPDATE = %x\nwant   %x", got, want)
	}
	r, err := decodeRecord(got, MakePtr(20, 64), testStream)
	if err != nil {
		t.Fatal(err)
	}
	if r.Kind != KindUpdate || r.Flags != u.Flags || r.CID != u.CID || r.TargetKind != TargetSchema || r.PrevHeader != u.PrevHeader ||
		!bytes.Equal(r.Key, u.Key) || !bytes.Equal(r.Image, u.Image) || cap(r.Key) != len(r.Key) || cap(r.Image) != len(r.Image) {
		t.Fatalf("decoded UPDATE = %+v", r)
	}
}

func TestSmallRecordGoldenVectors(t *testing.T) {
	key := []byte("abcdefghij")
	n, err := checkIndexInsert(4095, key)
	if err != nil || n != 32+16 {
		t.Fatalf("checkIndexInsert = %d, %v", n, err)
	}
	idx := encodeIndexInsert(nil, testTxID, 4095, key, n)
	want := make([]byte, n)
	le(want, 0, 1, 3)
	le(want, 4, 4, uint64(n))
	le(want, 8, 8, testTxID)
	le(want, 16, 4, 4095)
	le(want, 20, 2, 10)
	copy(want[24:], key)
	le(want, n-8, 4, uint64(n))
	if !bytes.Equal(idx, want) {
		t.Fatalf("IDXINS = %x\nwant   %x", idx, want)
	}
	bit := encodeIndexBit(nil, testTxID, 6, 63, 0xAAAA, 0xBBBB)
	want = make([]byte, 48)
	le(want, 0, 1, 4)
	le(want, 4, 4, 48)
	le(want, 8, 8, testTxID)
	le(want, 16, 4, 6)
	want[20] = 63
	le(want, 24, 8, 0xAAAA)
	le(want, 32, 8, 0xBBBB)
	le(want, 40, 4, 48)
	if !bytes.Equal(bit, want) {
		t.Fatalf("IDXBIT = %x\nwant   %x", bit, want)
	}
	ca := encodeChainAlloc(nil, testTxID, 30<<16, 3)
	want = make([]byte, 40)
	le(want, 0, 1, 5)
	le(want, 4, 4, 40)
	le(want, 8, 8, testTxID)
	le(want, 16, 8, 30<<16)
	le(want, 24, 4, 3)
	le(want, 32, 4, 40)
	if !bytes.Equal(ca, want) {
		t.Fatalf("CHAINALLOC = %x\nwant       %x", ca, want)
	}
	for _, rec := range [][]byte{idx, bit, ca} {
		r, err := decodeRecord(rec, MakePtr(20, 64), testStream)
		if err != nil {
			t.Fatalf("kind %d: %v", rec[0], err)
		}
		switch r.Kind {
		case KindIndexInsert:
			if r.TreeID != 4095 || !bytes.Equal(r.Key, key) {
				t.Fatalf("IDXINS = %+v", r)
			}
		case KindIndexBit:
			if r.TreeID != 6 || r.Bit != 63 || r.KeyWords != [2]uint64{0xAAAA, 0xBBBB} {
				t.Fatalf("IDXBIT = %+v", r)
			}
		case KindChainAlloc:
			if r.ChainFirst != 30<<16 || r.ChainPages != 3 {
				t.Fatalf("CHAINALLOC = %+v", r)
			}
		}
	}
}

// TestUpdateRoundTripEveryTarget covers every target kind at its key bounds
// and images from empty to MaxImageBytes.
func TestUpdateRoundTripEveryTarget(t *testing.T) {
	tests := []struct {
		target TargetKind
		key    int
		id     uint64
	}{
		{TargetNode, 0, 7}, {TargetRel, 0, 8}, {TargetDense, 24, 9}, {TargetSchema, 4, 0},
		{TargetUserKey, 1, 0}, {TargetUserKey, MaxUserKeyBytes, 0},
	}
	for _, tt := range tests {
		for _, img := range []int{0, 1, 8, 40, MaxImageBytes - pad8(tt.key)} {
			for _, f := range []Flags{0, FlagPurgeAction | FlagDelete, FlagNewRun, FlagInserted} {
				if f&FlagInserted != 0 && img != 0 && tt.target != TargetSchema {
					continue
				}
				u := Update{Key: bytes.Repeat([]byte{0xC5}, tt.key), Image: bytes.Repeat([]byte{0x3A}, img), TargetID: tt.id,
					CID: 12, TargetKind: tt.target, Flags: f, PrevHeader: [3]uint64{1, 2, 3}}
				n, err := checkUpdate(&u)
				if err != nil {
					if UpdateBytes(tt.key, img) > MaxRecordBytes {
						continue
					}
					t.Fatalf("target %d key %d img %d: %v", tt.target, tt.key, img, err)
				}
				rec := encodeUpdate(nil, testTxID, &u, n)
				if len(rec) != n || n%8 != 0 || n > PayloadBytes {
					t.Fatalf("UPDATE of %d B (encoded %d)", n, len(rec))
				}
				r, err := decodeRecord(rec, MakePtr(30, 64), testStream)
				if err != nil || !bytes.Equal(r.Key, u.Key) || !bytes.Equal(r.Image, u.Image) || r.TargetID != tt.id || r.Flags != f {
					t.Fatalf("target %d key %d img %d: %+v, %v", tt.target, tt.key, img, r, err)
				}
			}
		}
	}
	if MaxRecordBytes != 16200 || PayloadBytes != 16320 {
		t.Fatalf("MaxRecordBytes %d / payload %d, want 16200 / 16320 (§2.2)", MaxRecordBytes, PayloadBytes)
	}
}

func TestUpdateEncoderRefusals(t *testing.T) {
	for name, u := range map[string]Update{
		"unknown target":        {TargetKind: 6},
		"unknown flag":          {TargetKind: TargetNode, Flags: 1 << 4},
		"node with key":         {TargetKind: TargetNode, Key: []byte{1}},
		"dense key 23":          {TargetKind: TargetDense, Key: make([]byte, 23)},
		"user key empty":        {TargetKind: TargetUserKey},
		"user key too long":     {TargetKind: TargetUserKey, Key: make([]byte, MaxUserKeyBytes+1)},
		"image too long":        {TargetKind: TargetNode, Image: make([]byte, MaxImageBytes+1)},
		"inserted with image":   {TargetKind: TargetRel, Flags: FlagInserted, Image: []byte{1}},
		"schema with target id": {TargetKind: TargetSchema, Key: make([]byte, 4), TargetID: 1},
		"record above max":      {TargetKind: TargetUserKey, Key: make([]byte, 4056), Image: make([]byte, MaxImageBytes)},
	} {
		if _, err := checkUpdate(&u); !errors.Is(err, ErrInvalidRecord) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := checkIndexInsert(0, []byte{1}); err == nil {
		t.Error("IDXINS tree 0 accepted")
	}
	if _, err := checkIndexInsert(4096, []byte{1}); err == nil {
		t.Error("IDXINS tree 4096 accepted")
	}
	if _, err := checkIndexInsert(1, make([]byte, MaxIndexKeyBytes+1)); err == nil {
		t.Error("IDXINS key above the entry cap accepted")
	}
	if checkIndexBit(1, 64) == nil || checkIndexBit(0, 1) == nil || checkChainAlloc(0, 1) == nil || checkChainAlloc(1, 0) == nil {
		t.Error("IDXBIT/CHAINALLOC bounds")
	}
}

func TestDecodeRecordRejections(t *testing.T) {
	tx := encodeTxHdr(nil, testTxID, 0, 0, TxActive, 0)
	u := Update{TargetKind: TargetNode, Image: []byte{1, 2, 3}, TargetID: 1}
	n, _ := checkUpdate(&u)
	up := encodeUpdate(nil, testTxID, &u, n)
	set := func(b []byte, off, width int, v uint64) []byte {
		c := append([]byte(nil), b...)
		le(c, off, width, v)
		return c
	}
	setTargetID := func(tk TargetKind, key []byte) []byte {
		su := Update{TargetKind: tk, Key: key}
		sn, _ := checkUpdate(&su)
		return set(encodeUpdate(nil, testTxID, &su, sn), 24, 8, 1)
	}
	setKeyPad := func() []byte {
		ku := Update{TargetKind: TargetSchema, Key: []byte{0, 0, 0, 1}}
		kn, _ := checkUpdate(&ku)
		return set(encodeUpdate(nil, testTxID, &ku, kn), 64+4, 1, 1)
	}
	tests := []struct {
		name string
		b    []byte
	}{
		{"empty", nil},
		{"unaligned", tx[:47]},
		{"header bytes mismatch", set(tx, 4, 4, 40)},
		{"trailer mismatch", set(tx, 40, 4, 40)},
		{"frame reserved", set(tx, 2, 1, 1)},
		{"txid not a txid", set(tx, 8, 8, 5)},
		{"txid of another stream", set(tx, 8, 8, mvcc.MakeTxID(testStream+1, 9, 0))},
		{"flags on TXHDR", set(tx, 1, 1, 1)},
		{"unknown kind", set(tx, 0, 1, 6)},
		{"TXHDR state 0", set(tx, 32, 1, 0)},
		{"TXHDR state 4", set(tx, 32, 1, 4)},
		{"TXHDR unknown txFlag", set(tx, 33, 1, 2)},
		{"TXHDR reserved", set(tx, 34, 1, 1)},
		{"active with commit ts", set(tx, 16, 8, 5)},
		{"committed without ts", set(tx, 32, 1, 2)},
		{"committed with txid ts", set(set(tx, 32, 1, 2), 16, 8, mvcc.TxIDBase)},
		{"history link unaligned", set(tx, 24, 8, uint64(MakePtr(3, 68)))},
		{"history link in header", set(tx, 24, 8, uint64(MakePtr(3, 32)))},
		{"UPDATE unknown flag", set(up, 1, 1, 1<<4)},
		{"UPDATE reserved byte", set(up, 21, 1, 1)},
		{"UPDATE key on node", set(up, 22, 2, 8)},
		{"UPDATE image size", set(up, 56, 4, 9)},
		{"UPDATE image above max", set(up, 56, 4, MaxImageBytes+1)},
		{"UPDATE image reserved", set(up, 60, 1, 1)},
		{"UPDATE inserted with image", set(up, 1, 1, uint64(FlagInserted))},
		{"UPDATE target 0", set(up, 20, 1, 0)},
		{"too long", append(make([]byte, MaxRecordBytes), make([]byte, 8)...)},
		{"UPDATE image padding", set(up, 64+3, 1, 1)},
		{"UPDATE schema with target id", setTargetID(TargetSchema, []byte{0, 0, 0, 1})},
		{"UPDATE user key with target id", setTargetID(TargetUserKey, []byte("k"))},
		{"UPDATE key padding", setKeyPad()},
		{"IDXINS key padding", set(encodeIndexInsert(nil, testTxID, 7, []byte{1}, IndexInsertBytes(1)), 25, 1, 0x30)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeRecord(tt.b, MakePtr(20, 64), testStream)
			var ce *CorruptError
			if !errors.As(err, &ce) || !errors.Is(err, pagefile.ErrCorrupt) || !errors.Is(err, ErrCorrupt) {
				t.Fatalf("decodeRecord = %v, want *CorruptError", err)
			}
		})
	}
}

func TestPageInfoAndDirectory(t *testing.T) {
	w := pageWords(17, 3, 40)
	w[0] = 0x99 // page LSN, set by the WAL record
	pi := DecodePageInfo(&w)
	if err := pi.Validate(41); err != nil {
		t.Fatalf("fresh undo page: %v", err)
	}
	// §13.1 byte offsets: pageSeq @32, prevPage @40, nextPage @48, streamID @56, firstTxHdrOff @60.
	var b [64]byte
	for i, v := range w {
		binary.LittleEndian.PutUint64(b[8*i:], v)
	}
	if b[12] != byte(pagefile.PageTypeUndo) || binary.LittleEndian.Uint64(b[16:]) != 17 || binary.LittleEndian.Uint16(b[24:]) != 64 ||
		binary.LittleEndian.Uint16(b[26:]) != pagefile.PageSize || binary.LittleEndian.Uint64(b[32:]) != 3 || binary.LittleEndian.Uint64(b[40:]) != 40 ||
		binary.LittleEndian.Uint32(b[56:]) != 17 || offNextPage != 48 || offFirstTxHdr != 60 {
		t.Fatalf("undo page head %x does not match §13.1", b)
	}
	if h := pagefile.HeaderFromWords([4]uint64(w[:4])); h.Validate(pagefile.FileKindUndo, 41) != nil {
		t.Fatal("undo page header fails §4.4")
	}
	mut := func(f func(*[8]uint64)) PageInfo {
		c := w
		f(&c)
		return DecodePageInfo(&c)
	}
	for name, p := range map[string]PageInfo{
		"not undo":           mut(func(c *[8]uint64) { c[1] = c[1]&^(0xFF<<32) | 7<<32 }),
		"owner mismatch":     mut(func(c *[8]uint64) { c[2] = 18 }),
		"stream 4096":        mut(func(c *[8]uint64) { c[2], c[7] = 4096, 4096 }),
		"lower below head":   mut(func(c *[8]uint64) { c[3] = c[3]&^0xFFFF | 56 }),
		"upper not page end": mut(func(c *[8]uint64) { c[3] &^= 0xFFFF << 16 }),
		"items without data": mut(func(c *[8]uint64) { c[3] |= 1 << 32 }),
		"data without items": mut(func(c *[8]uint64) { c[3] = c[3]&^0xFFFF | 112 }),
		"first txhdr ≥ low":  mut(func(c *[8]uint64) { c[7] |= 64 << 32 }),
		"seq 0":              mut(func(c *[8]uint64) { c[4] = 0 }),
		"self link":          mut(func(c *[8]uint64) { c[6] = 41 }),
		"link above 48 bits": mut(func(c *[8]uint64) { c[5] = 1 << 48 }),
		"reserved field":     mut(func(c *[8]uint64) { c[3] |= 1 << 48 }),
	} {
		if err := p.Validate(41); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, tc := range []struct {
		stream int
		page   uint64
		off    int
	}{{0, 3, 32}, {510, 3, 32 + 510*32}, {511, 4, 32}, {MaxStreams - 1, 11, 32 + (4095%511)*32}} {
		if p, o := DirLocation(tc.stream); p != tc.page || o != tc.off {
			t.Errorf("DirLocation(%d) = %d, %d; want %d, %d (§13.2)", tc.stream, p, o, tc.page, tc.off)
		}
	}
	e, err := DecodeDirEntry([4]uint64{uint64(MakePtr(40, 64)), 41, 3, 0}, 3)
	if err != nil || e.Head != MakePtr(40, 64) || e.TailPage != 41 || e.HeadPageSeq != 3 || e.FreeFrom != 0 {
		t.Fatalf("DecodeDirEntry = %+v, %v", e, err)
	}
	// D614: word 3 is the free-from page (0 in an entry written before it).
	e, err = DecodeDirEntry([4]uint64{uint64(MakePtr(40, 64)), 41, 3, 37}, 3)
	if err != nil || e.FreeFrom != 37 {
		t.Fatalf("DecodeDirEntry with free-from = %+v, %v", e, err)
	}
	if e, err := DecodeDirEntry([4]uint64{}, 3); err != nil || e != (DirEntry{}) {
		t.Fatalf("empty directory entry: %+v, %v", e, err)
	}
	for name, w := range map[string][4]uint64{
		"empty with free-from":    {0, 0, 0, 1},
		"free-from above 48 bits": {uint64(MakePtr(40, 64)), 41, 3, 1 << 48},
		"empty with head":         {uint64(MakePtr(40, 64)), 0, 0, 0},
		"empty with seq":          {0, 0, 1, 0},
		"head unaligned":          {uint64(MakePtr(40, 65)), 41, 3, 0},
		"head null":               {0, 41, 3, 0},
		"head seq 0":              {uint64(MakePtr(40, 64)), 41, 0, 0},
		"tail above 48 bits":      {uint64(MakePtr(40, 64)), 1 << 48, 3, 0},
		"head past frame end":     {uint64(MakePtr(40, pagefile.PageSize-8)), 41, 3, 0},
	} {
		if _, err := DecodeDirEntry(w, 3); !errors.Is(err, ErrCorrupt) {
			t.Errorf("directory %s: %v", name, err)
		}
	}
	dh := pagefile.HeaderFromWords(dirHeaderWords(9))
	if err := dh.Validate(pagefile.FileKindUndo, 9); err != nil {
		t.Fatalf("directory page header: %v", err)
	}
}
