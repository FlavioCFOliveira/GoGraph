package pagefile

import (
	"encoding/binary"
	"hash/crc32"
)

// castagnoli is the CRC32C (Castagnoli) table, the polynomial every GoGraph
// on-disk checksum uses (store/wal/format.go). It is initialised once and
// only read afterwards.
var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// Seed is the state in which the page checksums of one store start. It is a plain value.
//
// Concurrency: a plain value, safe for concurrent reads when no goroutine modifies it.
type Seed uint32

// SeedOf returns the seed of the store with id storeID: CRC32C(LE64(storeID)).
func SeedOf(storeID uint64) Seed {
	return Seed(crc32.Checksum(binary.LittleEndian.AppendUint64(nil, storeID), castagnoli))
}

// ComputeCRC returns the page checksum of docs/storage-format-v1.md §4.3:
//
//	CRC32C(LE64(storeID) ‖ page[0:8] ‖ page[12:PageSize] ‖ LE64(pageNo) ‖ u8(kind))
//
// seed is the checksum of the store id ([SeedOf]). The stored crc32c field (bytes
// 8–11) is excluded; the store id, the page number and the file kind are mixed in so
// that a page of another store, at the wrong offset or in the wrong file fails
// verification. Page 0 carries the store id itself and ignores seed. ComputeCRC reads the page as given: the caller
// passes a stable image (a private write-back copy, or a frame no writer can
// change), with the page LSN already set.
func ComputeCRC(page *[PageSize]byte, pageNo uint64, kind FileKind, seed Seed) uint32 {
	covered, crc := page[offType:], uint32(seed)
	if pageNo == 0 {
		crc = 0
		covered = page[offType:HeaderBlockBytes] // the rest of page 0 has checksums of its own (§5.1)
	}
	crc = crc32.Update(crc, castagnoli, page[:offCRC])
	crc = crc32.Update(crc, castagnoli, covered)
	return updateTail(crc, pageNo, kind)
}

// updateTail extends crc with LE64(pageNo) ‖ u8(kind) by the bytewise table
// algorithm (the hash/crc32 reference form, identical in result to
// crc32.Update). Folding the 9 trailing bytes from registers avoids the heap
// allocation a stack buffer passed to crc32.Update would cost, because
// crc32.Update leaks its slice argument.
//
//nolint:gosec // G115: byte(x) selects the low byte for the table index, as the CRC algorithm defines.
func updateTail(crc uint32, pageNo uint64, kind FileKind) uint32 {
	crc = ^crc
	for i := range 8 {
		crc = castagnoli[byte(crc)^byte(pageNo>>(8*i))] ^ (crc >> 8)
	}
	crc = castagnoli[byte(crc)^byte(kind)] ^ (crc >> 8)
	return ^crc
}

// SetCRC computes the checksum of page (see [ComputeCRC]) and stores it in the
// crc32c field. It is the last change made to a write-back image.
func SetCRC(page *[PageSize]byte, pageNo uint64, kind FileKind, seed Seed) {
	binary.LittleEndian.PutUint32(page[offCRC:offCRC+4], ComputeCRC(page, pageNo, kind, seed))
}

// VerifyCRC checks the checksum of page pageNo of a file of kind k, as read
// from disk into a frame held under its exclusive latch (3392 R8).
//
// An all-zero page is valid and means never written (§1.8, PostgreSQL
// PageIsVerified, bufpage.c REL_18_7): VerifyCRC returns empty = true and a
// nil error without a CRC check. Any other page whose stored checksum differs
// from [ComputeCRC] yields a *[CorruptError]. A page that verifies returns
// empty = false and a nil error; its header still needs
// [PageHeader.Validate].
func VerifyCRC(page *[PageSize]byte, pageNo uint64, k FileKind, seed Seed) (empty bool, err error) {
	// The zero test runs first: for some (pageNo, kind) pairs the checksum of
	// an all-zero page is itself 0, and such a page must still be reported as
	// empty rather than as a written page of type 0. Any written page has a
	// non-zero type byte in word 1, so the scan stops within two words.
	if IsZeroPage(page) {
		return true, nil
	}
	if binary.LittleEndian.Uint32(page[offCRC:offCRC+4]) != ComputeCRC(page, pageNo, k, seed) {
		return false, corrupt(k, pageNo, "page checksum mismatch")
	}
	return false, nil
}

// IsZeroPage reports whether every byte of page is zero (§1.8). It scans the
// page as 8-byte words and stops at the first non-zero word.
func IsZeroPage(page *[PageSize]byte) bool {
	for off := 0; off < PageSize; off += 8 {
		if binary.LittleEndian.Uint64(page[off:off+8]) != 0 {
			return false
		}
	}
	return true
}
