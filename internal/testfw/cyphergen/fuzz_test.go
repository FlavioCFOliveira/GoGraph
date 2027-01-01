package cyphergen

import (
	"context"
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// pcgMix decorrelates the two PCG words derived from one fuzzed seed.
const pcgMix = 0x9E3779B97F4A7C15

// fixtureSeed draws FuzzCypherGen's engine graph.
const fixtureSeed = 3668

// FuzzCypherGen generates a Full statement from a fuzzed seed and runs it,
// in a rolled-back transaction with a 10 s deadline, on a small in-memory
// engine shared by the inputs: the statement must succeed or fail with a
// Cypher error, never panic (a recovered cypher.ErrInternalPanic included)
// nor run into its deadline.
//
// The engine's graph is drawn from the constant fixtureSeed, not from the
// test seed: every fuzz worker process draws its own master seed, so a graph
// drawn from it would differ per worker and a failing corpus entry would
// regenerate a different statement elsewhere. With a constant graph the
// fuzzed seed alone determines the statement. The seed corpus is drawn from
// the test seed.
func FuzzCypherGen(f *testing.F) {
	env := testfw.Begin(f)
	r := env.Rand()
	eng, s := newEngine(f, rand.New(rand.NewPCG(fixtureSeed, fixtureSeed^pcgMix))) //nolint:gosec // G404: a constant fixture graph, see above
	f.Add(uint64(0))
	f.Add(uint64(math.MaxUint64))
	for range 30 {
		f.Add(r.Uint64())
	}
	f.Fuzz(func(t *testing.T, seed uint64) {
		q, params := Gen(rand.New(rand.NewPCG(seed, seed^pcgMix)), s, Full) //nolint:gosec // G404: a seeded, reproducible generator is the point
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err, rbErr := runRolledBack(ctx, eng, q, params)
		if !acceptable(err) {
			t.Fatalf("statement failed with %v\n%s\nparams %v", err, q, params)
		}
		if rbErr != nil {
			t.Fatalf("rollback: %v\n%s", rbErr, q)
		}
	})
}
