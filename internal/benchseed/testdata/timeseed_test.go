package fixture

import (
	"math/rand"
	randv2 "math/rand/v2"
	"testing"
	"time"
)

func BenchmarkTimeSeed(b *testing.B) {
	_ = rand.New(rand.NewSource(time.Now().UnixNano()))        // want: time-seed
	_ = randv2.NewPCG(uint64(time.Now().Unix()), 1)            // want: time-seed
	_ = randv2.NewChaCha8([32]byte{byte(time.Now().Second())}) // want: time-seed
}
