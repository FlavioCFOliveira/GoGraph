package fixture

import (
	crand "crypto/rand"
	"testing"
)

func BenchmarkCrypto(b *testing.B) {
	buf := make([]byte, 8)
	_, _ = crand.Read(buf) // want: crypto-read
}

// Outside a Benchmark body a crypto/rand read is not flagged.
func helper(buf []byte) { _, _ = crand.Read(buf) }
