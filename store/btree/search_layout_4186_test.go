package btree

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestSearchByLayout_4186: the search in a page frame finds what the search in a copy of the page
// finds, on leaf and internal pages of each layout, for FIXED keys of 1 to 5 words that share
// their first words, and for SLOTTED keys of any length.
func TestSearchByLayout_4186(t *testing.T) {
	r := testfw.Begin(t).Rand()
	descs := []Descriptor{{Layout: LayoutSlotted, KeyFormat: KeyBytes}}
	for w := uint16(1); w <= 5; w++ {
		descs = append(descs, Descriptor{Layout: LayoutFixed, KeyFormat: KeyWords, KeyWidth: 8 * w, EntryWidth: 8 * (w + w%3)})
	}
	for _, d := range descs {
		if err := d.Validate(); err != nil {
			t.Fatal(err)
		}
		tr := &Tree{desc: d}
		newKey := func() []byte {
			if d.Layout == LayoutSlotted {
				k := make([]byte, 1+r.IntN(20)) // a stored key is not empty
				for i := range k {
					k[i] = byte(r.IntN(3)) * 0x7F
				}
				return k
			}
			k := make([]byte, d.KeyWidth)
			for i := 0; i < len(k); i += 8 {
				le.PutUint64(k[i:], []uint64{0, 1, 0x1FF, 1 << 63}[r.IntN(4)])
			}
			return k
		}
		hits, misses := 0, 0
		for round := range 60 {
			level := uint8(round % 2)
			var keys [][]byte
			for range r.IntN(60) {
				keys = append(keys, newKey())
			}
			slices.SortFunc(keys, tr.cmpKeys)
			keys = slices.CompactFunc(keys, func(a, b []byte) bool { return tr.cmpKeys(a, b) == 0 })

			var img [PageSize]byte
			var hdr [HeaderBytes - pagefile.PageHeaderBytes]byte
			le.PutUint64(hdr[16:], shapeWord(level, d, 0))
			le.PutUint64(hdr[24:], 7777)
			typ := pagefile.PageTypeBTreeLeaf
			if level > 0 {
				typ = pagefile.PageTypeBTreeInternal
			}
			if _, err := applyInit(&img, typ, 16, hdr[:]); err != nil {
				t.Fatal(err)
			}
			for i, k := range keys {
				var err error
				if d.Layout == LayoutFixed {
					e := make([]byte, d.widthAt(level))
					copy(e, k)
					if level > 0 {
						le.PutUint64(e[len(k):], uint64(1000+i))
					}
					_, err = applyFixedInsert(&img, i, e)
				} else {
					var v [childBytes]byte
					le.PutUint64(v[:], uint64(1000+i))
					_, err = applySlotInsert(&img, i, appendSlotted(nil, k, v[:], 0))
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			n := imgNode(&img)
			f := fref{w: make([]uint64, pageWords)}
			for i := range f.w {
				f.w[i] = le.Uint64(img[8*i:])
			}
			for probe := range len(keys) + 20 {
				key := newKey()
				if probe < len(keys) {
					key = keys[probe]
				}
				idx, found, ok := tr.leafSearch(&f, &n, key)
				wantIdx, wantFound, wantOK := tr.imgSearch(&img, &n, key, false)
				if idx != wantIdx || found != wantFound || ok != wantOK {
					t.Fatalf("%+v level %d: search of %x: %d %v %v, want %d %v %v", d, level, key, idx, found, ok, wantIdx, wantFound, wantOK)
				}
				if found {
					hits++
				} else {
					misses++
				}
				if level == 0 {
					continue
				}
				slot, child, ok := tr.childFor(&f, &n, key)
				wantSlot, _, _ := tr.imgSearch(&img, &n, key, true)
				wantChild, wantOK := tr.imgChild(&img, &n, wantSlot)
				if slot != wantSlot || child != wantChild || ok != wantOK {
					t.Fatalf("%+v: child for %x: %d %d %v, want %d %d %v", d, key, slot, child, ok, wantSlot, wantChild, wantOK)
				}
			}
		}
		if hits < 100 || d.KeyWidth != 8 && misses < 100 {
			t.Errorf("%+v: %d keys found, %d not: the test shows little", d, hits, misses)
		}
	}
}
