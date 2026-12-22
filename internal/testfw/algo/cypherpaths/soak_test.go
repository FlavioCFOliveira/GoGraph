//go:build soak || nightly

package cypherpaths

import (
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/datasets"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
)

// TestDatasetSNB runs the statements of the short layer on a subsample of the
// SNB-like fixture, large enough for levels of hundreds of nodes and small
// enough to enumerate trails of three arcs.
func TestDatasetSNB(t *testing.T) {
	env := testfw.Begin(t)
	const name, nodes = "snb-default", 1000
	datasets.Require(t, env, name)
	arcs, err := datasets.Arcs(t.Context(), env, name)
	if err != nil {
		t.Fatal(err)
	}
	if arcs, err = datasets.Subsample(env, arcs, nodes); err != nil {
		t.Fatal(err)
	}
	g := &oracle.Graph[float64]{N: arcs.N, Target: graph.NodeID(arcs.N - 1)}
	for i := range arcs.Src {
		g.Arcs = append(g.Arcs, oracle.Arc[float64]{From: arcs.Src[i], To: arcs.Dst[i], W: arcs.W[i]})
	}
	f := load(t, env, g)
	e := f.engine(t, env, nil)
	pruned := f.engine(t, env, func(o *cypher.EngineOptions) { o.DisableVarLengthPruning = false })
	plain := f.engine(t, env, func(o *cypher.EngineOptions) { o.DisableVarLengthPruning = true })
	start := time.Now()
	compared := checkStatements(t, env.Rand(), f, e, 4) + checkVarLength(t, env.Rand(), f, pruned, plain, 10)
	t.Logf("dataset=%s: %d nodes, %d relationships, %d answers compared in %.1fs", name, g.N, len(g.Arcs), compared, time.Since(start).Seconds())
}
