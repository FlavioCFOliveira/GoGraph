package simdisk

import "math/rand/v2"

// sourceMix is XORed with the seed to derive the second PCG stream word, so
// that two disks seeded with adjacent integers do not share a low-order bit
// pattern in their generator state. The value is the one internal/sim's Seed
// used at commit 76f7855d, so a Disk seeded with s draws the stream that
// SimDisk built from NewSeed(s) drew.
const sourceMix uint64 = 0xdeadbeefcafebabe

// source is the deterministic generator a [Disk] draws its fault and
// crash-outcome decisions from: a PCG generator initialised from the seed
// alone, never from the operating system, a global generator or the clock.
//
// It is NOT safe for concurrent use; every draw happens under the owning
// disk's mutex.
type source struct {
	rng *rand.Rand
}

// newSource returns a source whose PCG state is (seed, seed^sourceMix).
func newSource(seed uint64) *source {
	// G404: the fault stream must be a reproducible function of the seed; a
	// cryptographic source would defeat that.
	return &source{rng: rand.New(rand.NewPCG(seed, seed^sourceMix))} //nolint:gosec // G404: deterministic test PRNG by design
}

// Bool returns true with probability p. p <= 0 always returns false and
// p >= 1 always returns true. Each call consumes exactly one float64 draw
// whatever p is, so the stream position never depends on the fault rate.
func (s *source) Bool(p float64) bool {
	v := s.rng.Float64()
	switch {
	case p <= 0:
		return false
	case p >= 1:
		return true
	default:
		return v < p
	}
}

// IntN returns a uniform integer in [0, n); it panics if n <= 0, as
// [rand.Rand.IntN] does.
func (s *source) IntN(n int) int { return s.rng.IntN(n) }
