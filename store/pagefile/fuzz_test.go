package pagefile

import (
	"bytes"
	"errors"
	"testing"
)

// pageFrom copies data into a page image; when seal is set the §4.3 checksum
// is recomputed so the fuzzer reaches the structural checks behind it.
func pageFrom(data []byte, pageNo uint64, k FileKind, seal bool) *[PageSize]byte {
	var p [PageSize]byte
	copy(p[:], data)
	if seal && k.Valid() {
		SetCRC(&p, pageNo, k, 0)
	}
	return &p
}

// corruptionOrFormat reports whether err is one of the typed decoder classes.
func corruptionOrFormat(err error) bool {
	return errors.Is(err, ErrCorrupt) || errors.Is(err, ErrFormat) || errors.Is(err, errInvalidFileKind)
}

func FuzzDecodeHeaderValidate(f *testing.F) {
	var b [PageHeaderBytes]byte
	_ = EncodeHeader(PageHeader{Type: PageTypeBTreeLeaf, FormatVersion: 1, Lower: 64, Upper: PageSize, ItemCount: 3}, b[:])
	f.Add(b[:], uint64(12), uint8(FileKindIndex))
	f.Add(make([]byte, 31), uint64(0), uint8(1))
	f.Fuzz(func(t *testing.T, data []byte, pageNo uint64, kind uint8) {
		h, err := DecodeHeader(data)
		if err != nil {
			if len(data) >= PageHeaderBytes || !errors.Is(err, ErrCorrupt) {
				t.Fatalf("DecodeHeader(len %d) = %v", len(data), err)
			}
			return
		}
		var again [PageHeaderBytes]byte
		if EncodeHeader(h, again[:]) != nil || !bytes.Equal(again[:], data[:PageHeaderBytes]) {
			t.Fatal("header re-encode differs from its bytes")
		}
		if HeaderFromWords(h.Words()) != h {
			t.Fatal("Words/HeaderFromWords not inverse")
		}
		if err := h.Validate(FileKind(kind), pageNo); err != nil && !corruptionOrFormat(err) {
			t.Fatalf("Validate = %v, want a typed error", err)
		}
	})
}

func FuzzDecodeFileHeader(f *testing.F) {
	var p [PageSize]byte
	_ = EncodeFileHeader(FileHeader{Kind: FileKindNodes, StoreID: 42, Weight: WeightEncoding{Kind: WeightFixed, Width: 8, Copy: true}}, &p)
	f.Add(p[:128], uint8(FileKindNodes), true)
	f.Add(p[:128], uint8(FileKindRels), false)
	f.Add([]byte{}, uint8(3), true)
	f.Fuzz(func(t *testing.T, data []byte, kind uint8, seal bool) {
		k := FileKind(kind)
		page := pageFrom(data, 0, k, seal)
		h, err := DecodeFileHeader(page, k)
		if err != nil {
			if !corruptionOrFormat(err) {
				t.Fatalf("DecodeFileHeader = %v, want a typed error", err)
			}
			return
		}
		// Every accepted page is canonical: re-encoding it gives the same bytes.
		var again [PageSize]byte
		err = EncodeFileHeader(h, &again) // the stamps are not part of the header
		copy(again[HeaderBlockBytes:stampsEnd], page[HeaderBlockBytes:stampsEnd])
		if err != nil || again != *page {
			t.Fatalf("accepted file header does not re-encode identically: %v", err)
		}
	})
}

func FuzzDecodeMeta(f *testing.F) {
	var p [PageSize]byte
	_ = EncodeEmptyMeta(&p, FileKindIndex, 0)
	f.Add(p[:96], uint8(FileKindIndex), true)
	f.Add(p[:96], uint8(FileKindIndex), false)
	f.Fuzz(func(t *testing.T, data []byte, kind uint8, seal bool) {
		k := FileKind(kind)
		page := pageFrom(data, MetaPageNo, k, seal)
		m, err := DecodeMeta(page, k, 0)
		if err != nil {
			if !corruptionOrFormat(err) {
				t.Fatalf("DecodeMeta = %v, want a typed error", err)
			}
			return
		}
		var again [PageSize]byte
		if err := EncodeEmptyMeta(&again, k, 0); err != nil {
			t.Fatal(err)
		}
		copy(again[0:8], page[0:8])
		for i, s := range &m.Slots {
			again[64+8*i] = byte(s)
			for j := 1; j < 8; j++ {
				again[64+8*i+j] = byte(s >> (8 * j))
			}
		}
		SetCRC(&again, MetaPageNo, k, 0)
		if again != *page {
			t.Fatal("accepted meta page does not re-encode identically")
		}
	})
}

func FuzzSpaceMapImage(f *testing.F) {
	f.Add([]byte{}, uint64(0))
	hw := SpaceMapHeader(1).Words()
	b := make([]byte, 40)
	for i, w := range hw {
		for j := range 8 {
			b[8*i+j] = byte(w >> (8 * j))
		}
	}
	b[33] = 0xFF
	f.Add(b, uint64(1))
	f.Fuzz(func(t *testing.T, data []byte, g uint64) {
		var img [PageSize / 8]uint64
		for i := 0; i < len(data) && i < PageSize; i++ {
			img[i/8] |= uint64(data[i]) << (8 * (i % 8))
		}
		if err := checkMapImage(&img, FileKindProps, SpaceMapPageOf(g), g); err != nil && !errors.Is(err, ErrCorrupt) {
			t.Fatalf("checkMapImage = %v", err)
		}
		// Every field of the page decodes to a valid code.
		for i := range uint32(SpaceMapGroupPages) {
			w, shift, _ := SpaceMapField(i)
			if c := SpaceCodeAt(img[w], shift); !c.Valid() {
				t.Fatalf("field %d decodes to %v", i, c)
			}
		}
	})
}
