package fixture

import (
	"math/rand"
	"testing"
)

func BenchmarkSeed(b *testing.B) {
	rand.Seed(1) // want: seed
}
