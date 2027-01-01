package pagefile

import (
	"encoding/binary"
	"hash/crc32"
)

// Stamp is a checkpoint stamp (§5.5): it says that every change below RedoPos had been
// written to the file when the stamp was. Page 0 of each data file holds two, in blocks
// of their own: checkpoint n writes slot n mod 2, so the stamp of the checkpoint before
// it stays intact. It is a plain value.
//
// Concurrency: a plain value, safe for concurrent reads when no goroutine modifies it.
type Stamp struct {
	Kind      FileKind
	StoreID   uint64
	Lineage   uint64 // the store's, see the WAL control file
	Seq       uint64 // number of the checkpoint, from 1
	RedoPos   uint64 // its redo point
	FilePages uint64 // size of the file in pages
}

// Layout of the stamps in page 0. Each block of [StampBlockBytes] holds one stamp of
// stampBytes, in one sector; the rest of the block is reserved and zero.
const (
	StampBlockBytes = 4096
	stampBytes      = 128
	stampsEnd       = HeaderBlockBytes + 2*StampBlockBytes
	stampMagic      = "GGCS"
	stampVersion    = 1

	csVersion   = 4
	csKind      = 6
	csReserved7 = 7
	csStoreID   = 8
	csLineage   = 16
	csSeq       = 24
	csRedoPos   = 32
	csFilePages = 40
	csReserved  = 48
	csCRC       = 124
)

// StampOffset returns the offset in the file of the block that holds the stamp of
// checkpoint seq.
func StampOffset(seq uint64) int64 {
	return HeaderBlockBytes + int64(seq%2)*StampBlockBytes
}

// EncodeStamp writes s and the zero bytes after it into block.
func EncodeStamp(s Stamp, block *[StampBlockBytes]byte) {
	clear(block[:])
	le := binary.LittleEndian
	copy(block[:], stampMagic)
	le.PutUint16(block[csVersion:], stampVersion)
	block[csKind] = byte(s.Kind)
	le.PutUint64(block[csStoreID:], s.StoreID)
	le.PutUint64(block[csLineage:], s.Lineage)
	le.PutUint64(block[csSeq:], s.Seq)
	le.PutUint64(block[csRedoPos:], s.RedoPos)
	le.PutUint64(block[csFilePages:], s.FilePages)
	le.PutUint32(block[csCRC:], crc32.Checksum(block[:csCRC], castagnoli))
}

// DecodeStamps reads the two stamps of page 0 of a file of kind k, whose header is
// valid. ok tells which slots hold a stamp: a slot that was never written, or whose
// checksum is wrong, holds none; no crash produces the second. A stamp that is intact
// but not one this build knows, or not of this file, is a format error.
func DecodeStamps(page *[PageSize]byte, k FileKind, storeID uint64) (stamps [2]Stamp, ok [2]bool, err error) {
	le := binary.LittleEndian
	for i := range stamps {
		b := page[HeaderBlockBytes+i*StampBlockBytes:][:StampBlockBytes]
		if le.Uint32(b[csCRC:]) != crc32.Checksum(b[:csCRC], castagnoli) || string(b[:4]) != stampMagic {
			continue
		}
		s := Stamp{
			Kind: FileKind(b[csKind]), StoreID: le.Uint64(b[csStoreID:]), Lineage: le.Uint64(b[csLineage:]),
			Seq: le.Uint64(b[csSeq:]), RedoPos: le.Uint64(b[csRedoPos:]), FilePages: le.Uint64(b[csFilePages:]),
		}
		switch {
		case le.Uint16(b[csVersion:]) != stampVersion:
			return stamps, ok, formatMismatch(k, "unknown version of a checkpoint stamp")
		case b[csReserved7] != 0 || !zeroBytes(b[csReserved:csCRC]) || !zeroBytes(b[stampBytes:]):
			return stamps, ok, formatMismatch(k, "reserved bytes of a checkpoint stamp are not zero")
		case s.Kind != k || s.StoreID != storeID:
			return stamps, ok, formatMismatch(k, "checkpoint stamp of another file or store")
		case s.Seq == 0 || int(s.Seq%2) != i:
			return stamps, ok, formatMismatch(k, "checkpoint stamp in the wrong slot")
		}
		stamps[i], ok[i] = s, true
	}
	return stamps, ok, nil
}

// isDevelopmentHeader reports whether page is an intact page 0 of format 1, whose
// checksum covered the whole page.
func isDevelopmentHeader(page *[PageSize]byte, k FileKind) bool {
	if string(page[fhMagic:fhMagic+4]) != FileMagic || binary.LittleEndian.Uint16(page[fhFormatMajor:]) != 1 {
		return false
	}
	crc := crc32.Update(0, castagnoli, page[:offCRC])
	crc = crc32.Update(crc, castagnoli, page[offType:])
	return updateTail(crc, 0, k) == binary.LittleEndian.Uint32(page[offCRC:])
}
