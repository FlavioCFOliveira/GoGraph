package wal

import (
	"encoding/binary"
	"math/bits"
)

// Every sector that a frame touches holds at least two set bits of that frame. The end of
// the log rests on it (tail.go): a sector of zeros there was never written, and a frame
// that has none was written whole, so it was changed afterwards when it does not verify.
// Two bits, so that one flipped bit cannot leave a sector of zeros.
//
// The writer does not know where the sectors of a frame lie while it builds it, because
// the segment is chosen later. So it makes the property hold for every position: it picks
// a pattern of two bytes, XORs the payload with it, and stores it in the header. The
// pattern is 0, which changes nothing, for a payload that is right as it is. Most are not:
// the main data of a record lies last, and it ends with the high byte of a pointer, of a
// timestamp or of a count, which is 0.

// maskWord returns eight bytes of pattern m, as they lie from offset off of a payload on.
func maskWord(m uint16, off int) uint64 {
	return bits.RotateLeft64(uint64(m)*0x0001_0001_0001_0001, -8*(off&1))
}

// maskPayload XORs b, which lies at offset off of a payload, with pattern m. It is its own
// inverse.
func maskPayload(b []byte, m uint16, off int) { maskCopy(b, b, m, off) }

// maskCopy copies src, which lies at offset off of a payload, to dst, XORed with pattern m, in
// one pass by words. dst holds at least len(src) bytes, and is src itself or does not overlap it.
func maskCopy(dst, src []byte, m uint16, off int) {
	dst = dst[:len(src)]
	if m == 0 {
		copy(dst, src)
		return
	}
	w := maskWord(m, off)
	for len(src) >= 32 && len(dst) >= 32 {
		binary.LittleEndian.PutUint64(dst, binary.LittleEndian.Uint64(src)^w)
		binary.LittleEndian.PutUint64(dst[8:], binary.LittleEndian.Uint64(src[8:])^w)
		binary.LittleEndian.PutUint64(dst[16:], binary.LittleEndian.Uint64(src[16:])^w)
		binary.LittleEndian.PutUint64(dst[24:], binary.LittleEndian.Uint64(src[24:])^w)
		src, dst = src[32:], dst[32:]
	}
	for len(src) >= 8 && len(dst) >= 8 {
		binary.LittleEndian.PutUint64(dst, binary.LittleEndian.Uint64(src)^w)
		src, dst = src[8:], dst[8:]
	}
	for i := range src {
		dst[i] = src[i] ^ byte(w>>(8*(i&7))) //nolint:gosec // G115: selects a byte
	}
}

// maskOf returns the first pattern that fits payload p. ok is false when none does, which
// takes a payload of more than 16 MiB made for it: ruling out a pattern takes about
// sectorSize bytes, but for the few that its ends rule out.
func maskOf(p []byte) (m uint16, ok bool) {
	for i := range uint32(1 << 16) {
		m = uint16(i * 0x9E37) //nolint:gosec // G115: an odd factor, so this visits every value once, from 0
		if maskFits(p, m) {
			return m, true
		}
	}
	return 0, false
}

// maskFits reports whether every sector of a frame with payload p under pattern m has two
// set bits, wherever the frame lies. A sector holds the last byte of the payload, or
// sectorSize bytes of it, or the end of the header and what follows of the payload; the
// first sector of a frame begins with the magic.
func maskFits(p []byte, m uint16) bool {
	n := len(p)
	if n == 0 {
		return true
	}
	// diff returns the set bits of byte i under m.
	diff := func(i int) int { return bits.OnesCount8(p[i] ^ byte(m>>(8*(i&1)))) } //nolint:gosec // G115: selects a byte
	if diff(n-1) < 2 {
		return false
	}
	first := 0
	for i := 0; i < min(n, sectorSize-PagedHeaderSize) && first < 2; i++ {
		first += diff(i)
	}
	if first < 2 {
		return false
	}
	// sectorSize bytes with one set bit at most cover eight bytes without any, at a
	// multiple of a quarter of it.
	w := maskWord(m, 0)
	for i := 0; i+8 <= n; i += sectorSize / 4 {
		if binary.LittleEndian.Uint64(p[i:]) != w {
			continue
		}
		// reach counts the bytes from at on, in steps of by: those without a set bit, and
		// those with one bit in all.
		reach := func(at, by int) (none, one int) {
			for ; at >= 0 && at < n && none < sectorSize && diff(at) == 0; at += by {
				none++
			}
			if at < 0 || at >= n || diff(at) != 1 {
				return none, none
			}
			one = none + 1
			for at += by; at >= 0 && at < n && one < sectorSize && diff(at) == 0; at += by {
				one++
			}
			return none, one
		}
		l0, l1 := reach(i-1, -1)
		r0, r1 := reach(i+8, 1)
		if 8+max(l1+r0, l0+r1) >= sectorSize {
			return false
		}
	}
	return true
}
