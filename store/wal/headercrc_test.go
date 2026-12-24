package wal

import (
	"hash/crc32"
	"math/rand/v2"
	"testing"
)

// TestHeaderCRCMatchesStdlib pins headerCRC (task 3527) to the function it
// replaces: crc32.Update(crc, castagnoli, header[0:32]) for any seed CRC and
// header bytes, so the frame format is unchanged.
func TestHeaderCRCMatchesStdlib(t *testing.T) {
	r := rand.New(rand.NewPCG(3527, 1)) //nolint:gosec // G404: deterministic test data, not security
	var h [HeaderSizeV2]byte
	for range 1000 {
		for i := range h {
			h[i] = byte(r.Uint32())
		}
		seed := r.Uint32()
		if got, want := headerCRC(seed, &h), crc32.Update(seed, castagnoli, h[:32]); got != want {
			t.Fatalf("headerCRC(%#x) = %#x, want %#x", seed, got, want)
		}
	}
}

// TestPutHeaderV2NoAlloc guards the reason headerCRC exists: a stack header
// passed to putHeaderV2 must stay on the stack (it escaped through
// crc32.Update, one allocation per WAL frame).
func TestPutHeaderV2NoAlloc(t *testing.T) {
	if n := testing.AllocsPerRun(100, func() {
		var h [HeaderSizeV2]byte
		putHeaderV2(&h, CurrentVersion, 64, 4096, 40, 7, 0xdeadbeef)
		sinkCRC = h[32]
	}); n != 0 {
		t.Fatalf("putHeaderV2 on a stack header: %v allocs, want 0", n)
	}
}

var sinkCRC byte
