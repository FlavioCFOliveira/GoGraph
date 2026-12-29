package wal_test

import (
	"encoding/binary"
	"hash/crc32"
)

// resealFrame changes the header of the frame at the start of b and makes its checksum
// right again.
func resealFrame(b []byte, change func(h []byte)) {
	change(b)
	binary.LittleEndian.PutUint32(b[44:], crc32.Checksum(b[:44], crc32.MakeTable(crc32.Castagnoli)))
}
