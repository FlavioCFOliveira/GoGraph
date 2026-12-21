package model

import (
	"context"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
)

type (
	engine = paged.Graph[string, int64]
	mgraph = Graph[string, int64]
)

// closeTimeout bounds the Close of a test engine.
const closeTimeout = 60 * time.Second

// openEngine opens an in-memory paged graph with randomised engine options
// (engcfg) and closes it when the test ends.
func openEngine(t *testing.T, env *testfw.Env) *engine {
	t.Helper()
	opts, _ := engcfg.New(t, env).Paged()
	g, err := paged.OpenInMemory[string, int64](t.Context(), paged.Config[string, int64]{
		Codec: codec.String(), WeightCodec: codec.Int64Weight(),
	}, &opts)
	if err != nil {
		t.Fatalf("paged.OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		if err := g.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return g
}

// workload returns a random workload of at least ops operations: the
// shortest prefix of one generated sequence that holds ops operations. A
// prefix keeps every randgen label valid, as each label depends only on the
// steps before it.
func workload(r *rand.Rand, ops int) []randgen.Tx {
	spec := randgen.WorkloadSpec{Txs: max(ops/2, 1), RollbackProb: 0.1, DDLProb: 0.04}
	for {
		w := randgen.Workload(r, spec)
		n := 0
		for i := range w {
			n += len(w[i].Ops)
			if n >= ops {
				return w[:i+1]
			}
		}
		spec.Txs *= 2
	}
}

// committed reports whether step changed the acknowledged version: a
// committed transaction or a schema change that succeeded.
func committed(tx *randgen.Tx) bool {
	if tx.DDL != nil {
		return !tx.DDL.ExpectError
	}
	return !tx.Rollback
}

// assertNow compares the engine's newest state with the model version the
// driver last acknowledged.
func assertNow(t testing.TB, m *mgraph, g *engine, version uint64) bool {
	t.Helper()
	snap := g.BeginRead()
	defer g.EndRead(snap)
	return AssertEqual(t.Context(), t, m, version, g, snap)
}
