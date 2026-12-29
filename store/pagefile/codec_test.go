package pagefile

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"math"
	"testing"
	"testing/quick"
)

// specCRC computes the §4.3 checksum independently of ComputeCRC: CRC32C of
// page[0:8] ‖ page[12:PageSize] ‖ LE64(pageNo) ‖ u8(kind), as one buffer.
func specCRC(page *[PageSize]byte, pageNo uint64, kind FileKind) uint32 {
	buf := make([]byte, 0, PageSize+5)
	buf = append(buf, page[0:8]...)
	covered := page[12:]
	if pageNo == 0 {
		covered = page[12:4096] // the stamps have checksums of their own
	}
	buf = append(buf, covered...)
	buf = binary.LittleEndian.AppendUint64(buf, pageNo)
	buf = append(buf, byte(kind))
	return crc32.Checksum(buf, crc32.MakeTable(crc32.Castagnoli))
}

// specHeaderBytes lays out the §4.1 common header field by field.
func specHeaderBytes(lsn uint64, crc uint32, typ, ver uint8, flags uint16, owner uint64, lower, upper, items, reserved uint16) [32]byte {
	var b [32]byte
	binary.LittleEndian.PutUint64(b[0:], lsn)
	binary.LittleEndian.PutUint32(b[8:], crc)
	b[12] = typ
	b[13] = ver
	binary.LittleEndian.PutUint16(b[14:], flags)
	binary.LittleEndian.PutUint64(b[16:], owner)
	binary.LittleEndian.PutUint16(b[24:], lower)
	binary.LittleEndian.PutUint16(b[26:], upper)
	binary.LittleEndian.PutUint16(b[28:], items)
	binary.LittleEndian.PutUint16(b[30:], reserved)
	return b
}

func TestHeaderGoldenVector(t *testing.T) {
	h := PageHeader{
		LSN: 0x0102030405060708, CRC: 0xA1B2C3D4, Type: PageTypeBTreeLeaf, FormatVersion: 1,
		Flags: 0x0E0F, Owner: 0x1112131415161718, Lower: 0x0040, Upper: 0x4000, ItemCount: 0x0123, Reserved: 0x4567,
	}
	want := specHeaderBytes(h.LSN, h.CRC, 11, 1, 0x0E0F, h.Owner, 0x40, 0x4000, 0x123, 0x4567)
	var got [32]byte
	if err := EncodeHeader(h, got[:]); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("EncodeHeader = %x, want %x", got, want)
	}
	words := h.Words()
	for i := range words {
		if w := binary.LittleEndian.Uint64(want[8*i:]); words[i] != w {
			t.Fatalf("Words()[%d] = %#x, want %#x (§1.2 word of bytes %d–%d)", i, words[i], w, 8*i, 8*i+7)
		}
	}
	dec, err := DecodeHeader(want[:])
	if err != nil || dec != h {
		t.Fatalf("DecodeHeader = %+v, %v; want %+v", dec, err, h)
	}
}

func TestHeaderRoundTripProperty(t *testing.T) {
	f := func(lsn, owner uint64, crc uint32, typ, ver uint8, flags, lower, upper, items, res uint16) bool {
		h := PageHeader{LSN: lsn, Owner: owner, CRC: crc, Type: PageType(typ), FormatVersion: ver,
			Flags: flags, Lower: lower, Upper: upper, ItemCount: items, Reserved: res}
		var b [PageHeaderBytes]byte
		if EncodeHeader(h, b[:]) != nil {
			return false
		}
		d, err := DecodeHeader(b[:])
		w := h.Words()
		for i := range w {
			if binary.LittleEndian.Uint64(b[8*i:]) != w[i] {
				return false
			}
		}
		return err == nil && d == h && HeaderFromWords(w) == h
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 2000}); err != nil {
		t.Fatal(err)
	}
}

func TestHeaderShortBuffer(t *testing.T) {
	for _, n := range []int{0, 1, 31} {
		if _, err := DecodeHeader(make([]byte, n)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("DecodeHeader(len %d) = %v, want ErrCorrupt", n, err)
		}
		if err := EncodeHeader(PageHeader{}, make([]byte, n)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("EncodeHeader(len %d) = %v, want ErrCorrupt", n, err)
		}
	}
}

func TestHeaderValidate(t *testing.T) {
	v := func(typ PageType) PageHeader { return PageHeader{Type: typ, FormatVersion: 1} }
	with := func(h PageHeader, f func(*PageHeader)) PageHeader { f(&h); return h }
	tests := []struct {
		name   string
		h      PageHeader
		kind   FileKind
		page   uint64
		wantOK bool
	}{
		{"file header", v(PageTypeFileHeader), FileKindNodes, 0, true},
		{"meta", v(PageTypeMeta), FileKindUndo, 1, true},
		{"space map g0", v(PageTypeSpaceMap), FileKindProps, 2, true},
		{"space map g1", with(v(PageTypeSpaceMap), func(h *PageHeader) { h.Owner = 1 }), FileKindIndex, SpaceMapGroupPages, true},
		{"space map g1 wrong owner", v(PageTypeSpaceMap), FileKindIndex, SpaceMapGroupPages, false},
		{"space map in nodes.bin", v(PageTypeSpaceMap), FileKindNodes, 2, false},
		{"root dir 3", v(PageTypeRootDirectory), FileKindIndex, 3, true},
		{"root dir 7 owner 4", with(v(PageTypeRootDirectory), func(h *PageHeader) { h.Owner = 4 }), FileKindIndex, 7, true},
		{"root dir 7 owner 0", v(PageTypeRootDirectory), FileKindIndex, 7, false},
		{"root dir at 8", v(PageTypeRootDirectory), FileKindIndex, 8, false},
		{"undo dir 11 owner 8", with(v(PageTypeUndoDirectory), func(h *PageHeader) { h.Owner = 8 }), FileKindUndo, 11, true},
		{"node records", with(v(PageTypeNodeRecords), func(h *PageHeader) { h.ItemCount = 127 }), FileKindNodes, 2, true},
		{"node records over capacity", with(v(PageTypeNodeRecords), func(h *PageHeader) { h.ItemCount = 128 }), FileKindNodes, 2, false},
		{"rel records 255", with(v(PageTypeRelRecords), func(h *PageHeader) { h.ItemCount = 255 }), FileKindRels, 9, true},
		{"rel records in nodes.bin", v(PageTypeRelRecords), FileKindNodes, 9, false},
		{"node records at page 0", v(PageTypeNodeRecords), FileKindNodes, 0, false},
		{"record page owner", with(v(PageTypeNodeRecords), func(h *PageHeader) { h.Owner = 1 }), FileKindNodes, 2, false},
		{"record page with hole", with(v(PageTypeNodeRecords), func(h *PageHeader) { h.Lower, h.Upper = 64, 128 }), FileKindNodes, 2, false},
		{"leaf hole", with(v(PageTypeBTreeLeaf), func(h *PageHeader) { h.Lower, h.Upper = 64, PageSize }), FileKindIndex, 12, true},
		{"leaf hole below header", with(v(PageTypeBTreeLeaf), func(h *PageHeader) { h.Lower, h.Upper = 56, PageSize }), FileKindIndex, 12, false},
		{"leaf hole unaligned", with(v(PageTypeBTreeLeaf), func(h *PageHeader) { h.Lower, h.Upper = 68, PageSize }), FileKindIndex, 12, false},
		{"leaf hole inverted", with(v(PageTypeBTreeLeaf), func(h *PageHeader) { h.Lower, h.Upper = 128, 64 }), FileKindIndex, 12, false},
		{"leaf upper beyond page", with(v(PageTypeBTreeLeaf), func(h *PageHeader) { h.Lower, h.Upper = 64, math.MaxUint16&^7 }), FileKindIndex, 12, false},
		{"leaf in props.bin", v(PageTypeBTreeLeaf), FileKindProps, 12, false},
		{"overflow min hole", with(v(PageTypeOverflow), func(h *PageHeader) { h.Lower, h.Upper = 48, PageSize }), FileKindProps, 12, true},
		{"undo page", with(v(PageTypeUndo), func(h *PageHeader) { h.Lower, h.Upper, h.Owner = 64, PageSize, 7 }), FileKindUndo, 20, true},
		{"bad version", PageHeader{Type: PageTypeMeta, FormatVersion: 2}, FileKindNodes, 1, false},
		{"flags set", with(v(PageTypeMeta), func(h *PageHeader) { h.Flags = 1 }), FileKindNodes, 1, false},
		{"reserved set", with(v(PageTypeMeta), func(h *PageHeader) { h.Reserved = 1 }), FileKindNodes, 1, false},
		{"type none", v(PageTypeNone), FileKindNodes, 5, false},
		{"unknown type", v(PageType(13)), FileKindIndex, 20, false},
		{"meta at page 2", v(PageTypeMeta), FileKindNodes, 2, false},
		{"dynamic at space map position", v(PageTypeDynamic), FileKindProps, 2, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.h.Validate(tt.kind, tt.page)
			if tt.wantOK && err != nil {
				t.Fatalf("Validate = %v, want nil", err)
			}
			if !tt.wantOK {
				var ce *CorruptError
				if !errors.As(err, &ce) || !errors.Is(err, ErrCorrupt) || ce.Page != tt.page || ce.File != tt.kind {
					t.Fatalf("Validate = %v, want *CorruptError for %v page %d", err, tt.kind, tt.page)
				}
			}
		})
	}
	if err := v(PageTypeMeta).Validate(FileKind(0), 1); err == nil || errors.Is(err, ErrCorrupt) {
		t.Fatalf("Validate with invalid kind = %v, want a non-corruption programming error", err)
	}
}

// fillPattern writes a deterministic non-zero pattern into page.
func fillPattern(page *[PageSize]byte, seed byte) {
	for i := range page {
		page[i] = byte(i*31) ^ seed
	}
}

func TestCRCMatchesSpecAndDetectsEveryByte(t *testing.T) {
	var page [PageSize]byte
	fillPattern(&page, 0x5A)
	const pageNo, kind = 0x0000_1234_5678_9ABC, FileKindDense
	if got, want := ComputeCRC(&page, pageNo, kind, 0), specCRC(&page, pageNo, kind); got != want {
		t.Fatalf("ComputeCRC = %#x, want %#x (§4.3)", got, want)
	}
	SetCRC(&page, pageNo, kind, 0)
	if empty, err := VerifyCRC(&page, pageNo, kind, 0); empty || err != nil {
		t.Fatalf("VerifyCRC of a sealed page = %v, %v", empty, err)
	}
	// One flipped bit in every byte (bit index rotating) must fail, the
	// stored CRC field included.
	for off := range PageSize {
		bit := byte(1) << (off % 8)
		page[off] ^= bit
		_, err := VerifyCRC(&page, pageNo, kind, 0)
		page[off] ^= bit
		var ce *CorruptError
		if !errors.As(err, &ce) || ce.Page != pageNo || ce.File != kind {
			t.Fatalf("flip of byte %d bit %d: VerifyCRC = %v, want *CorruptError", off, off%8, err)
		}
	}
	for _, tc := range []struct {
		page uint64
		kind FileKind
	}{{pageNo + 1, kind}, {pageNo ^ 1<<40, kind}, {pageNo, FileKindIndex}} {
		if _, err := VerifyCRC(&page, tc.page, tc.kind, 0); !errors.Is(err, ErrCorrupt) {
			t.Errorf("VerifyCRC at page %d kind %v = %v, want ErrCorrupt (misplaced page)", tc.page, tc.kind, err)
		}
	}
}

func TestCRCZeroPage(t *testing.T) {
	var page [PageSize]byte
	for _, k := range FileKinds() {
		for _, p := range []uint64{0, 1, 2, 1 << 47} {
			if empty, err := VerifyCRC(&page, p, k, 0); !empty || err != nil {
				t.Fatalf("VerifyCRC(zero, %d, %v) = %v, %v; want empty", p, k, empty, err)
			}
		}
	}
	page[PageSize-1] = 1
	if IsZeroPage(&page) {
		t.Fatal("IsZeroPage with the last byte set = true")
	}
	if empty, err := VerifyCRC(&page, 9, FileKindProps, 0); empty || !errors.Is(err, ErrCorrupt) {
		t.Fatalf("VerifyCRC of a non-zero page without CRC = %v, %v", empty, err)
	}
}

// specFileHeader lays out the §5.1 file header byte by byte.
func specFileHeader(kind FileKind, storeID uint64, created int64, wk, ww, wc uint8) [PageSize]byte {
	var p [PageSize]byte
	h := specHeaderBytes(0, 0, 1, 1, 0, 0, 0, 0, 0, 0)
	copy(p[:], h[:])
	le := binary.LittleEndian
	copy(p[32:36], "GGPF")
	le.PutUint16(p[36:], 2)
	le.PutUint16(p[38:], FormatMinor)
	le.PutUint32(p[40:], 16384)
	p[44] = byte(kind)
	le.PutUint64(p[48:], storeID)
	le.PutUint64(p[56:], uint64(created))
	le.PutUint16(p[64:], 128)
	le.PutUint16(p[66:], 64)
	le.PutUint16(p[68:], 64)
	le.PutUint16(p[70:], 4096)
	p[72], p[73], p[74] = wk, ww, wc
	p[75] = 12
	le.PutUint16(p[76:], 4096)
	le.PutUint16(p[78:], 4096)
	le.PutUint32(p[80:], 16128)
	le.PutUint32(p[84:], 1024)
	le.PutUint32(p[88:], 2048)
	le.PutUint16(p[92:], 256)
	p[94], p[95] = 16, 1
	le.PutUint32(p[8:], specCRC(&p, 0, kind))
	return p
}

func TestFileHeaderGoldenVector(t *testing.T) {
	const created = -1234567890123
	tests := []struct {
		w          WeightEncoding
		wk, ww, wc uint8
	}{
		{WeightEncoding{Kind: WeightNone}, 0, 0, 0},
		{WeightEncoding{Kind: WeightFixed, Width: 8, Copy: true}, 1, 8, 1},
		{WeightEncoding{Kind: WeightFixed, Width: 16}, 1, 16, 0},
		{WeightEncoding{Kind: WeightCodec}, 2, 0, 0},
	}
	for _, k := range FileKinds() {
		for _, tt := range tests {
			want := specFileHeader(k, 0xDEADBEEFCAFEF00D, created, tt.wk, tt.ww, tt.wc)
			var got [PageSize]byte
			fillPattern(&got, 1) // EncodeFileHeader must overwrite the whole page
			h := FileHeader{Kind: k, StoreID: 0xDEADBEEFCAFEF00D, CreatedUnixNano: created, Weight: tt.w}
			if err := EncodeFileHeader(h, &got); err != nil {
				t.Fatalf("%v %+v: %v", k, tt.w, err)
			}
			if got != want {
				t.Fatalf("%v %+v: EncodeFileHeader differs from §5.1 at byte %d", k, tt.w, firstDiff(got[:], want[:]))
			}
			dec, err := DecodeFileHeader(&want, k)
			if err != nil || dec != h {
				t.Fatalf("%v %+v: DecodeFileHeader = %+v, %v", k, tt.w, dec, err)
			}
		}
	}
}

func firstDiff(a, b []byte) int {
	for i := range a {
		if a[i] != b[i] {
			return i
		}
	}
	return -1
}

func TestFileHeaderEveryWeightEncoding(t *testing.T) {
	for kind := range 4 {
		for width := range 18 {
			for _, cp := range []bool{false, true} {
				w := WeightEncoding{Kind: WeightKind(kind), Width: uint8(width), Copy: cp}
				valid := (kind == 0 || kind == 2) && width == 0 && !cp ||
					kind == 1 && width >= 1 && width <= 16 && (!cp || width <= 8)
				if w.Valid() != valid {
					t.Fatalf("%+v Valid = %v, want %v", w, w.Valid(), valid)
				}
				var p [PageSize]byte
				err := EncodeFileHeader(FileHeader{Kind: FileKindRels, StoreID: 7, Weight: w}, &p)
				if !valid {
					if !errors.Is(err, ErrFormat) || !IsZeroPage(&p) {
						t.Fatalf("%+v: EncodeFileHeader = %v (page written %v), want ErrFormat and nothing written", w, err, !IsZeroPage(&p))
					}
					// The same encoding forged into a sealed page is refused on read.
					sp := specFileHeader(FileKindRels, 7, 0, uint8(kind), uint8(width), boolByte(cp))
					if _, err := DecodeFileHeader(&sp, FileKindRels); !errors.Is(err, ErrFormat) {
						t.Fatalf("%+v: DecodeFileHeader of forged page = %v, want ErrFormat", w, err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("%+v: %v", w, err)
				}
				d, err := DecodeFileHeader(&p, FileKindRels)
				if err != nil || d.Weight != w {
					t.Fatalf("%+v: round trip = %+v, %v", w, d.Weight, err)
				}
			}
		}
	}
}

func boolByte(b bool) uint8 {
	if b {
		return 1
	}
	return 0
}

func TestFileHeaderRejections(t *testing.T) {
	reseal := func(p *[PageSize]byte) { SetCRC(p, 0, FileKindIndex, 0) }
	tests := []struct {
		name    string
		mutate  func(*[PageSize]byte)
		wantErr error
	}{
		{"bad magic", func(p *[PageSize]byte) { p[32] = 'X'; reseal(p) }, ErrFormat},
		{"major 1", func(p *[PageSize]byte) { p[36] = 1; reseal(p) }, ErrFormat},
		{"major 3", func(p *[PageSize]byte) { p[36] = 3; reseal(p) }, ErrFormat},
		{"another revision", func(p *[PageSize]byte) { p[38]++; reseal(p) }, ErrFormat},
		{"checksum algorithm 1", func(p *[PageSize]byte) { p[98] = 1; reseal(p) }, ErrFormat},
		{"codec name too long", func(p *[PageSize]byte) { p[96] = 65; reseal(p) }, ErrFormat},
		{"codec name padding", func(p *[PageSize]byte) { p[128] = 'x'; reseal(p) }, ErrFormat},
		{"codec name not UTF-8", func(p *[PageSize]byte) { p[97], p[192] = 1, 0xFF; reseal(p) }, ErrFormat},
		{"page size 8 KiB", func(p *[PageSize]byte) { binary.LittleEndian.PutUint32(p[40:], 8192); reseal(p) }, ErrFormat},
		{"file kind mismatch", func(p *[PageSize]byte) { p[44] = byte(FileKindDense); reseal(p) }, ErrFormat},
		{"reserved 45", func(p *[PageSize]byte) { p[46] = 1; reseal(p) }, ErrFormat},
		{"store id zero", func(p *[PageSize]byte) { binary.LittleEndian.PutUint64(p[48:], 0); reseal(p) }, ErrFormat},
		{"node slot bytes", func(p *[PageSize]byte) { p[64] = 64; reseal(p) }, ErrFormat},
		{"tx stream bits", func(p *[PageSize]byte) { p[75] = 13; reseal(p) }, ErrFormat},
		{"hash algo", func(p *[PageSize]byte) { p[95] = 2; reseal(p) }, ErrFormat},
		{"weight copy 2", func(p *[PageSize]byte) { p[74] = 2; reseal(p) }, ErrFormat},
		{"reserved tail", func(p *[PageSize]byte) { p[PageSize-1] = 1; reseal(p) }, ErrFormat},
		{"page LSN set", func(p *[PageSize]byte) { p[0] = 1; reseal(p) }, ErrCorrupt},
		{"meta type at page 0", func(p *[PageSize]byte) { p[12] = byte(PageTypeMeta); reseal(p) }, ErrCorrupt},
		{"crc mismatch", func(p *[PageSize]byte) { p[50] ^= 1 }, ErrCorrupt},
		{"all zero", func(p *[PageSize]byte) { *p = [PageSize]byte{} }, ErrCorrupt},
		{"sealed for another kind", func(p *[PageSize]byte) { SetCRC(p, 0, FileKindNodes, 0) }, ErrCorrupt},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var p [PageSize]byte
			if err := EncodeFileHeader(FileHeader{Kind: FileKindIndex, StoreID: 99, Weight: WeightEncoding{Kind: WeightCodec}}, &p); err != nil {
				t.Fatal(err)
			}
			tt.mutate(&p)
			_, err := DecodeFileHeader(&p, FileKindIndex)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("DecodeFileHeader = %v, want %v", err, tt.wantErr)
			}
			if errors.Is(tt.wantErr, ErrFormat) && errors.Is(err, ErrCorrupt) {
				t.Fatalf("format mismatch reported as corruption: %v", err)
			}
		})
	}
	var p [PageSize]byte
	if err := EncodeFileHeader(FileHeader{Kind: FileKindIndex, StoreID: 0}, &p); !errors.Is(err, ErrFormat) {
		t.Fatalf("EncodeFileHeader with store id 0 = %v", err)
	}
	if err := EncodeFileHeader(FileHeader{Kind: 7, StoreID: 1}, &p); err == nil {
		t.Fatal("EncodeFileHeader with kind 7 succeeded")
	}
}

func TestMetaGoldenVectorAndRoundTrip(t *testing.T) {
	for _, k := range FileKinds() {
		var got [PageSize]byte
		fillPattern(&got, 3)
		if err := EncodeEmptyMeta(&got, k, 0); err != nil {
			t.Fatal(err)
		}
		var want [PageSize]byte
		h := specHeaderBytes(0, 0, 2, 1, 0, 0, 0, 0, 0, 0)
		copy(want[:], h[:])
		var slots [MetaSlots]uint64
		if k.HasSpaceMap() {
			slots[8] = 1 // the space map of group 0 is written at creation (§5.2)
			want[64+8*8] = 1
		}
		binary.LittleEndian.PutUint32(want[8:], specCRC(&want, 1, k))
		if got != want {
			t.Fatalf("%v: EncodeEmptyMeta differs from §5.2 at byte %d", k, firstDiff(got[:], want[:]))
		}
		m, err := DecodeMeta(&got, k, 0)
		if err != nil || m != (MetaPage{Slots: slots}) {
			t.Fatalf("%v: DecodeMeta(empty) = %+v, %v", k, m, err)
		}
		// Slot i at byte 64 + 8i (§5.2), and MetaSlotWord agrees.
		binary.LittleEndian.PutUint64(got[0:], 0xABCDEF)
		for i := range MetaSlots {
			w, ok := MetaSlotWord(i)
			if !ok || w*8 != 64+8*i {
				t.Fatalf("MetaSlotWord(%d) = %d, %v", i, w, ok)
			}
			binary.LittleEndian.PutUint64(got[64+8*i:], uint64(i)*0x0101010101010101+1)
		}
		SetCRC(&got, 1, k, 0)
		m, err = DecodeMeta(&got, k, 0)
		if err != nil || m.LSN != 0xABCDEF {
			t.Fatalf("%v: DecodeMeta = %+v, %v", k, m, err)
		}
		for i, s := range m.Slots {
			if s != uint64(i)*0x0101010101010101+1 {
				t.Fatalf("%v: slot %d = %#x", k, i, s)
			}
		}
	}
	for _, s := range []int{-1, MetaSlots} {
		if _, ok := MetaSlotWord(s); ok {
			t.Fatalf("MetaSlotWord(%d) ok", s)
		}
	}
}

func TestMetaRejections(t *testing.T) {
	for _, off := range []int{32, 63, 576, PageSize - 1} {
		var p [PageSize]byte
		if err := EncodeEmptyMeta(&p, FileKindIndex, 0); err != nil {
			t.Fatal(err)
		}
		p[off] = 1
		SetCRC(&p, 1, FileKindIndex, 0)
		if _, err := DecodeMeta(&p, FileKindIndex, 0); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("reserved byte %d set: DecodeMeta = %v, want ErrCorrupt", off, err)
		}
	}
	var zero [PageSize]byte
	if _, err := DecodeMeta(&zero, FileKindNodes, 0); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("DecodeMeta(all zero) = %v, want ErrCorrupt (creation always writes it)", err)
	}
	var p [PageSize]byte
	if err := EncodeEmptyMeta(&p, FileKindNodes, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeMeta(&p, FileKindRels, 0); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("meta of nodes.bin read as rels.bin = %v, want ErrCorrupt", err)
	}
}

// TestSpaceMapLayoutMatchesSpec checks the word-level helpers against the
// byte formula of §6 for every page of a group: page g·G + i uses bits
// 2·(i mod 4) of byte 32 + i/4.
func TestSpaceMapLayoutMatchesSpec(t *testing.T) {
	var words [PageSize / 8]uint64
	var bytes [PageSize]byte
	for i := range uint32(SpaceMapGroupPages) {
		w, shift, ok := SpaceMapField(i)
		if !ok {
			t.Fatalf("SpaceMapField(%d) not ok", i)
		}
		c := SpaceCode(i*7) & 3
		words[w] = WithSpaceCode(words[w], shift, c)
		if got := SpaceCodeAt(words[w], shift); got != c {
			t.Fatalf("page %d: SpaceCodeAt = %v, want %v", i, got, c)
		}
		bytes[32+i/4] |= byte(c) << (2 * (i % 4))
	}
	for i := range words {
		if got := binary.LittleEndian.Uint64(bytes[8*i:]); got != words[i] {
			t.Fatalf("word %d = %#x, byte formula gives %#x", i, words[i], got)
		}
	}
	if _, _, ok := SpaceMapField(SpaceMapGroupPages); ok {
		t.Fatal("SpaceMapField(G) ok")
	}
	if SpaceMapGroupPages != 65408 {
		t.Fatalf("G = %d, want 65408 (§2.2)", SpaceMapGroupPages)
	}
	tests := []struct {
		kind      FileKind
		page      uint64
		g, mp     uint64
		inGroup   uint32
		ok        bool
		reserved  bool
		fixedType PageType
	}{
		{FileKindProps, 2, 0, 2, 2, true, true, PageTypeSpaceMap},
		{FileKindProps, 3, 0, 2, 3, true, false, 0},
		{FileKindDense, SpaceMapGroupPages, 1, SpaceMapGroupPages, 0, true, true, PageTypeSpaceMap},
		{FileKindIndex, 2*SpaceMapGroupPages + 5, 2, 2 * SpaceMapGroupPages, 5, true, false, 0},
		{FileKindIndex, 5, 0, 2, 5, true, true, PageTypeRootDirectory},
		{FileKindUndo, 11, 0, 2, 11, true, true, PageTypeUndoDirectory},
		{FileKindUndo, 12, 0, 2, 12, true, false, 0},
		{FileKindNodes, 2, 0, 0, 0, false, false, 0},
		{FileKindProps, 1 << 48, 0, 0, 0, false, false, 0},
	}
	for _, tt := range tests {
		g, mp, ig, ok := SpaceMapLocate(tt.kind, tt.page)
		if ok != tt.ok || ok && (g != tt.g || mp != tt.mp || ig != tt.inGroup) {
			t.Errorf("SpaceMapLocate(%v, %d) = %d, %d, %d, %v", tt.kind, tt.page, g, mp, ig, ok)
		}
		if tt.page < 1<<48 && IsReservedPage(tt.kind, tt.page) != tt.reserved {
			t.Errorf("IsReservedPage(%v, %d) = %v", tt.kind, tt.page, !tt.reserved)
		}
	}
	h := SpaceMapHeader(3)
	if err := h.Validate(FileKindProps, SpaceMapPageOf(3)); err != nil {
		t.Fatalf("SpaceMapHeader(3) does not validate at its page: %v", err)
	}
}

func TestCheckMapImage(t *testing.T) {
	var img [PageSize / 8]uint64
	if err := checkMapImage(&img, FileKindProps, 2, 0); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("a map page of zeros would free every page: %v, want ErrCorrupt", err)
	}
	img[100] = 1
	if err := checkMapImage(&img, FileKindProps, 2, 0); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("bits without header: %v", err)
	}
	hw := SpaceMapHeader(1).Words()
	copy(img[:4], hw[:])
	if err := checkMapImage(&img, FileKindProps, SpaceMapGroupPages, 1); err != nil {
		t.Fatalf("group 1 header: %v", err)
	}
	if err := checkMapImage(&img, FileKindProps, 2*SpaceMapGroupPages, 2); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("owner 1 read as group 2: %v", err)
	}
}

func TestFirstFreeField(t *testing.T) {
	tests := []struct {
		w    uint64
		from uint
		want uint
		ok   bool
	}{
		{0, 0, 0, true},
		{0, 31, 31, true},
		{1, 0, 1, true},           // field 0 ALLOCATED
		{0b1110, 0, 2, true},      // fields 0 (OPEN), 1 (RETIRED... 0b11) busy
		{^uint64(0), 0, 0, false}, // every field RETIRED
		{0x5555555555555555, 0, 0, false},
		{0x5555555555555554, 1, 0, false}, // only field 0 free, search from 1
	}
	for _, tt := range tests {
		got, ok := firstFreeField(tt.w, tt.from)
		if ok != tt.ok || ok && got != tt.want {
			t.Errorf("firstFreeField(%#x, %d) = %d, %v; want %d, %v", tt.w, tt.from, got, ok, tt.want, tt.ok)
		}
	}
}

func TestAccessorsBounds(t *testing.T) {
	b := make([]byte, 16)
	hostile := []int{-1, math.MinInt, 16, 15, math.MaxInt, math.MaxInt - 1}
	for _, off := range hostile {
		if off < 16 && off >= 0 {
			continue
		}
		if _, err := U8(b, off); !errors.Is(err, ErrOutOfBounds) {
			t.Errorf("U8(%d) = %v", off, err)
		}
		if PutU8(b, off, 1) == nil {
			t.Errorf("PutU8(%d) succeeded", off)
		}
	}
	for _, tc := range []struct{ off, width int }{{15, 2}, {13, 4}, {9, 8}, {-1, 2}, {math.MaxInt - 1, 8}, {math.MinInt, 4}} {
		var err error
		switch tc.width {
		case 2:
			_, err = U16(b, tc.off)
			if e := PutU16(b, tc.off, 1); e == nil {
				t.Errorf("PutU16(%d) succeeded", tc.off)
			}
		case 4:
			_, err = U32(b, tc.off)
			if e := PutU32(b, tc.off, 1); e == nil {
				t.Errorf("PutU32(%d) succeeded", tc.off)
			}
		case 8:
			_, err = U64(b, tc.off)
			if e := PutU64(b, tc.off, 1); e == nil {
				t.Errorf("PutU64(%d) succeeded", tc.off)
			}
		}
		if !errors.Is(err, ErrOutOfBounds) || !errors.Is(err, ErrCorrupt) {
			t.Errorf("U%d(%d) = %v, want ErrOutOfBounds wrapping ErrCorrupt", tc.width*8, tc.off, err)
		}
	}
	for _, tc := range []struct{ off, n int }{{0, 17}, {17, 0}, {-1, 1}, {1, -1}, {8, math.MaxInt}, {math.MaxInt, math.MaxInt}} {
		if _, err := Bytes(b, tc.off, tc.n); !errors.Is(err, ErrOutOfBounds) {
			t.Errorf("Bytes(%d, %d) = %v", tc.off, tc.n, err)
		}
	}
	s, err := Bytes(b, 4, 8)
	if err != nil || len(s) != 8 || cap(s) != 8 {
		t.Fatalf("Bytes(4, 8) = len %d cap %d, %v; want capacity capped", len(s), cap(s), err)
	}
	if err := PutU64(b, 8, 0x0102030405060708); err != nil {
		t.Fatal(err)
	}
	if v, _ := U64(b, 8); v != 0x0102030405060708 || b[8] != 0x08 {
		t.Fatalf("U64 round trip = %#x, byte 8 = %#x (little-endian)", v, b[8])
	}
}

func TestIDKindGeometry(t *testing.T) {
	if IDNode.ExtentIDs() != 127 || IDRel.ExtentIDs() != 255 {
		t.Fatalf("extents %d/%d, want 127/255 (§5.4)", IDNode.ExtentIDs(), IDRel.ExtentIDs())
	}
	// §5.3: the last id lives in the last slot of page 2^48 − 1.
	for _, k := range []IDKind{IDNode, IDRel} {
		maxID := k.MaxID()
		if page := 2 + maxID/k.ExtentIDs(); page != 1<<48-1 || maxID%k.ExtentIDs() != k.ExtentIDs()-1 {
			t.Fatalf("%v MaxID %d lands on page %d slot %d", k, maxID, page, maxID%k.ExtentIDs())
		}
	}
	if IDNode.FileKind() != FileKindNodes || IDRel.FileKind() != FileKindRels {
		t.Fatal("IDKind.FileKind mismatch")
	}
	if FirstID != 1 {
		t.Fatalf("FirstID = %d, want 1 (D550)", FirstID)
	}
}
