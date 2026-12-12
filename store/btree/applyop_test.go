package btree

import (
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// opCodes are the ops ApplyOp accepts.
var opCodes = []wal.OpCode{
	wal.OpInit, wal.OpPut, wal.OpZero, wal.OpHdr,
	wal.OpSlotInsert, wal.OpSlotDelete, wal.OpSlotReplace, wal.OpSlotTruncate,
	wal.OpFixedInsert, wal.OpFixedDelete, wal.OpFixedPut, wal.OpFixedTruncate, wal.OpFixedAppend,
}

// basePage builds a valid page image of variant v: a SLOTTED leaf with a few
// entries, a FIXED leaf of 24-byte entries, a FIXED internal page, or a
// root-directory page.
func basePage(v uint8) *[PageSize]byte {
	var img [PageSize]byte
	switch v % 4 {
	case 0:
		var hdr [32]byte
		le.PutUint64(hdr[16:], shapeWord(0, Descriptor{Layout: LayoutSlotted, KeyFormat: KeyBytes}, 0))
		mustApply(applyInit(&img, pagefile.PageTypeBTreeLeaf, 16, hdr[:]))
		for i := range 5 {
			mustApply(applySlotInsert(&img, i, appendSlotted(nil, []byte{byte(i), 'k'}, make([]byte, 40*i), 0)))
		}
		mustApply(applySlotDelete(&img, 2)) // dead space
	case 1, 2:
		d := Descriptor{Layout: LayoutFixed, KeyFormat: KeyWords, KeyWidth: 16, EntryWidth: 24}
		lvl := uint8(v % 4 / 2)
		var hdr [32]byte
		le.PutUint64(hdr[16:], shapeWord(lvl, d, 0))
		typ := pagefile.PageTypeBTreeLeaf
		if lvl > 0 {
			typ = pagefile.PageTypeBTreeInternal
			le.PutUint64(hdr[24:], 9)
		}
		mustApply(applyInit(&img, typ, 6, hdr[:]))
		w := d.widthAt(lvl)
		ents := make([]byte, 3*w)
		for i := range 3 {
			ents[i*w] = byte(i)
		}
		mustApply(applyFixedAppend(&img, 3, ents))
	case 3:
		mustApply(applyInit(&img, pagefile.PageTypeRootDirectory, 0, nil))
	}
	return &img
}

func mustApply(_ span, err error) {
	if err != nil {
		panic(err)
	}
}

// FuzzApplyOp feeds ApplyOp arbitrary ops on valid and damaged page images
// (header fields overwritten by the fuzzer): it must never panic, and an op
// it refuses must leave the page byte-for-byte unchanged (§14.4: "each
// bounds-checked; failure = corruption").
func FuzzApplyOp(f *testing.F) {
	f.Add(uint8(0), uint8(4), uint16(1), uint16(64), uint16(0), uint16(0), []byte{8, 0, 0, 0, 0, 0, 0, 0})
	f.Add(uint8(0), uint8(5), uint16(3), uint16(0), uint16(0), uint16(0), []byte{})
	f.Add(uint8(1), uint8(8), uint16(0), uint16(0), uint16(0), uint16(0), make([]byte, 24))
	f.Add(uint8(0x80), uint8(5), uint16(1000), uint16(64), uint16(100), uint16(2000), []byte{})
	f.Add(uint8(0x80), uint8(7), uint16(0), uint16(64), uint16(64), uint16(60000), []byte{})
	f.Add(uint8(0x80), uint8(6), uint16(1), uint16(64), uint16(16384), uint16(1200), make([]byte, 16))
	f.Fuzz(func(t *testing.T, variant, code uint8, index, a, b, damage uint16, data []byte) {
		img := basePage(variant)
		if variant&0x80 != 0 {
			// Damage the header: item count, then lower/upper from a and b.
			le.PutUint16(img[offCount:], damage)
			le.PutUint16(img[offLower:], a)
			le.PutUint16(img[offUpper:], b)
		}
		op := wal.Op{
			Code: opCodes[int(code)%len(opCodes)], Data: data,
			Index: index, Offset: a, Length: b, Lower: a, Upper: b, ItemCount: index,
			OffInEntry: a, Count: b, PageType: uint8(index), Owner: uint64(a),
		}
		before := *img
		err := ApplyOp(pagefile.FileKindIndex, 5, img, op)
		if err != nil {
			if !errors.Is(err, pagefile.ErrCorrupt) {
				t.Fatalf("refused op error does not wrap ErrCorrupt: %v", err)
			}
			if *img != before {
				t.Fatalf("refused op %v changed the page", op.Code)
			}
		}
	})
}

// TestApplyOpDamagedGeometry is the deterministic regression of the SLOTTED
// appliers' unchecked slot count (FuzzApplyOp's finding): an item count or
// lower bound inconsistent with the slot array is corruption, not a panic.
func TestApplyOpDamagedGeometry(t *testing.T) {
	for _, tc := range []struct {
		name         string
		code         wal.OpCode
		count, lower int
		upper        int
		index        uint16
		data         []byte
	}{
		{"delete-count-above-page", wal.OpSlotDelete, 60000, 64, 16384, 0, nil},
		{"delete-lower-below-slots", wal.OpSlotDelete, 100, 64, 16384, 1, nil},
		{"replace-index-beyond-page", wal.OpSlotReplace, 60000, 64, 16384, 59999, appendSlotted(nil, []byte("k"), nil, 0)},
		{"truncate-lower-below-slots", wal.OpSlotTruncate, 300, 64, 16384, 200, nil},
		{"insert-count-above-page", wal.OpSlotInsert, 60000, 64, 16384, 0, appendSlotted(nil, []byte("k"), nil, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			img := basePage(0)
			setHole(img, tc.lower, tc.upper, tc.count)
			before := *img
			err := func() (err error) {
				defer func() {
					if r := recover(); r != nil {
						err = fmt.Errorf("panic: %v", r)
					}
				}()
				return ApplyOp(pagefile.FileKindIndex, 5, img, wal.Op{Code: tc.code, Index: tc.index, Data: tc.data})
			}()
			if !errors.Is(err, pagefile.ErrCorrupt) {
				t.Fatalf("ApplyOp: %v, want corruption", err)
			}
			if *img != before {
				t.Fatal("refused op changed the page")
			}
		})
	}
}
