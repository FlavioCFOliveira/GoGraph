package fixture

import (
	"math/rand/v2"
	"testing"
)

func BenchmarkGlobalV2(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = rand.IntN(10) // want: global-call
	}
}
