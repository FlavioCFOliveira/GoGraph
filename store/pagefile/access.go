package pagefile

import "encoding/binary"

// Bounds-checked little-endian field accessors for page-body decoders and
// encoders. Every check is overflow-safe (off > len(b)−n, never off+n >
// len(b), §1.4 rule 2) and a failure returns [ErrOutOfBounds] instead of
// relying on the runtime bounds check. None allocates.

// U8 returns the byte at b[off].
func U8(b []byte, off int) (uint8, error) {
	if off < 0 || off >= len(b) {
		return 0, ErrOutOfBounds
	}
	return b[off], nil
}

// U16 returns the little-endian u16 at b[off:off+2].
func U16(b []byte, off int) (uint16, error) {
	if off < 0 || off > len(b)-2 {
		return 0, ErrOutOfBounds
	}
	return binary.LittleEndian.Uint16(b[off:]), nil
}

// U32 returns the little-endian u32 at b[off:off+4].
func U32(b []byte, off int) (uint32, error) {
	if off < 0 || off > len(b)-4 {
		return 0, ErrOutOfBounds
	}
	return binary.LittleEndian.Uint32(b[off:]), nil
}

// U64 returns the little-endian u64 at b[off:off+8].
func U64(b []byte, off int) (uint64, error) {
	if off < 0 || off > len(b)-8 {
		return 0, ErrOutOfBounds
	}
	return binary.LittleEndian.Uint64(b[off:]), nil
}

// Bytes returns the n bytes at b[off:off+n] as a subslice of b whose capacity
// is capped at its length, so an append can never overwrite the bytes that
// follow. It does not copy.
func Bytes(b []byte, off, n int) ([]byte, error) {
	if off < 0 || n < 0 || off > len(b) || n > len(b)-off {
		return nil, ErrOutOfBounds
	}
	return b[off : off+n : off+n], nil
}

// PutU8 stores v at b[off].
func PutU8(b []byte, off int, v uint8) error {
	if off < 0 || off >= len(b) {
		return ErrOutOfBounds
	}
	b[off] = v
	return nil
}

// PutU16 stores v little-endian at b[off:off+2].
func PutU16(b []byte, off int, v uint16) error {
	if off < 0 || off > len(b)-2 {
		return ErrOutOfBounds
	}
	binary.LittleEndian.PutUint16(b[off:], v)
	return nil
}

// PutU32 stores v little-endian at b[off:off+4].
func PutU32(b []byte, off int, v uint32) error {
	if off < 0 || off > len(b)-4 {
		return ErrOutOfBounds
	}
	binary.LittleEndian.PutUint32(b[off:], v)
	return nil
}

// PutU64 stores v little-endian at b[off:off+8].
func PutU64(b []byte, off int, v uint64) error {
	if off < 0 || off > len(b)-8 {
		return ErrOutOfBounds
	}
	binary.LittleEndian.PutUint64(b[off:], v)
	return nil
}
