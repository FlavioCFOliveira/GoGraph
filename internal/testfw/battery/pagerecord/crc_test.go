package pagerecord_test

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// flipPages is the number of random pages whose every single-bit flip
// TestCRCDetectsEveryBitFlip checks.
const flipPages = 4

// randomPage fills page with random bytes and stamps the checksum of page
// pageNo of kind k.
func randomPage(r *rand.Rand, page *[pagefile.PageSize]byte, pageNo uint64, k pagefile.FileKind) {
	for i := 0; i < len(page); i += 8 {
		binary.LittleEndian.PutUint64(page[i:], r.Uint64())
	}
	pagefile.SetCRC(page, pageNo, k, 0)
}

// TestCRCDetectsEveryBitFlip flips every bit of random pages, one at a
// time, and requires VerifyCRC to refuse each (Lucene
// TestAllFilesDetectMismatchedChecksum).
func TestCRCDetectsEveryBitFlip(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	start := time.Now()
	var page [pagefile.PageSize]byte
	for range flipPages {
		k := testfw.Pick(r, []pagefile.FileKind{pagefile.FileKindNodes, pagefile.FileKindRels, pagefile.FileKindProps, pagefile.FileKindDense, pagefile.FileKindIndex, pagefile.FileKindUndo})
		pageNo := randgen.Uint64(r, 1, 1<<48-1) // the checksum of page 0 covers its header block only
		randomPage(r, &page, pageNo, k)
		if empty, err := pagefile.VerifyCRC(&page, pageNo, k, 0); err != nil || empty {
			t.Fatalf("VerifyCRC of an intact page: empty %v err %v", empty, err)
		}
		for i := range page {
			for b := range 8 {
				page[i] ^= 1 << b
				empty, err := pagefile.VerifyCRC(&page, pageNo, k, 0)
				page[i] ^= 1 << b
				var ce *pagefile.CorruptError
				if empty || !errors.As(err, &ce) || !errors.Is(err, pagefile.ErrCorrupt) {
					t.Fatalf("flip of bit %d of byte %d of %s page %d: empty %v err %v, want a *pagefile.CorruptError", b, i, k, pageNo, empty, err)
				}
			}
		}
	}
	t.Logf("pagerecord: %d pages x %d single-bit flips verified in %v", flipPages, 8*pagefile.PageSize, time.Since(start))
}

// TestCRCReference checks ComputeCRC against hash/crc32 with the Castagnoli
// table over the byte range of §4.3, its storage at bytes 8-11, and that the
// page number and file kind are mixed in.
func TestCRCReference(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	table := crc32.MakeTable(crc32.Castagnoli)
	var page [pagefile.PageSize]byte
	for range testfw.AtLeast(r, 200) {
		k := pagefile.FileKind(1 + r.IntN(6))
		pageNo := randgen.Uint64(r, 0, 1<<48-1)
		randomPage(r, &page, pageNo, k)
		c := crc32.Update(0, table, page[0:8])
		if pageNo == 0 {
			c = crc32.Update(c, table, page[12:pagefile.HeaderBlockBytes])
		} else {
			c = crc32.Update(c, table, page[12:])
		}
		var tail [9]byte
		binary.LittleEndian.PutUint64(tail[:8], pageNo)
		tail[8] = byte(k)
		c = crc32.Update(c, table, tail[:])
		if got := pagefile.ComputeCRC(&page, pageNo, k, 0); got != c {
			t.Fatalf("ComputeCRC = %#x, reference CRC32C over §4.3 = %#x", got, c)
		}
		if stored := binary.LittleEndian.Uint32(page[8:12]); stored != c {
			t.Fatalf("SetCRC stored %#x at bytes 8-11, want %#x", stored, c)
		}
		if _, err := pagefile.VerifyCRC(&page, pageNo^1, k, 0); !errors.Is(err, pagefile.ErrCorrupt) {
			t.Fatalf("a page verified at the wrong page number: %v", err)
		}
		other := pagefile.FileKind(int(k)%6 + 1)
		if _, err := pagefile.VerifyCRC(&page, pageNo, other, 0); !errors.Is(err, pagefile.ErrCorrupt) {
			t.Fatalf("a page of %s verified as %s: %v", k, other, err)
		}
	}
}

// TestAllZeroPage checks the §1.8 all-zero rule.
func TestAllZeroPage(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	var page [pagefile.PageSize]byte
	for range testfw.AtLeast(r, 50) {
		clear(page[:])
		k := pagefile.FileKind(1 + r.IntN(6))
		pageNo := randgen.Uint64(r, 0, 1<<48-1)
		if !pagefile.IsZeroPage(&page) {
			t.Fatalf("IsZeroPage of a zero page is false")
		}
		if empty, err := pagefile.VerifyCRC(&page, pageNo, k, 0); !empty || err != nil {
			t.Fatalf("VerifyCRC of an all-zero page: empty %v err %v, want valid and empty", empty, err)
		}
		if _, err := pagefile.DecodeMeta(&page, k, 0); !errors.Is(err, pagefile.ErrCorrupt) {
			t.Fatalf("DecodeMeta of an all-zero page: %v, want pagefile.ErrCorrupt (creation always writes the meta page)", err)
		}
		i := r.IntN(pagefile.PageSize - 4)
		if i >= 8 {
			i += 4 // skip the checksum field
		}
		page[i] = byte(1 + r.IntN(255))
		if pagefile.IsZeroPage(&page) {
			t.Fatalf("IsZeroPage true with byte %d set", i)
		}
		if empty, err := pagefile.VerifyCRC(&page, pageNo, k, 0); empty || !errors.Is(err, pagefile.ErrCorrupt) {
			t.Fatalf("VerifyCRC of a zero page with byte %d set and no checksum: empty %v err %v", i, empty, err)
		}
	}
}
