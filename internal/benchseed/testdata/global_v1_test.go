package fixture

import (
	"math/rand"
	"testing"
)

func BenchmarkGlobal(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = rand.Intn(10) // want: global-call
	}
}
