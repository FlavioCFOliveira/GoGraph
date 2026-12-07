package fixture

import (
	"math/rand"
	randv2 "math/rand/v2"
	"testing"
)

func BenchmarkConstant(b *testing.B) {
	r := rand.New(rand.NewSource(42))
	p := randv2.New(randv2.NewPCG(1, 2))
	for i := 0; i < b.N; i++ {
		_ = r.Intn(10)
		_ = p.IntN(10)
	}
}
