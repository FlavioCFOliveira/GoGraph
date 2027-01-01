//go:build !race

package cypher

// memtrack_3378_calibration_test.go — rmp #3378 S1: calibration of the Q073
// shape's tracked bytes against the live heap.
//
// Layer: short, uninstrumented build only (`//go:build !race`). The subject is
// the ratio of tracked bytes to live heap, and the race detector changes the
// heap's object sizes (it disables the tiny allocator); its 100 000-entity
// setup also took 115 s under -race against 1.9 s without it (rmp #3597). The
// Makefile's test-uninstrumented phase runs this package without the race
// detector on every `make ci`. It reads the live heap of a process of
// its own.

import (
	"context"
	"fmt"
	"runtime"
	"runtime/metrics"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

func liveHeap3378() int64 {
	runtime.GC()
	runtime.GC()
	s := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(s)
	return int64(s[0].Value.Uint64())
}

// TestMemtrackCalibrationQ073 measures the statement's tracked bytes against the
// live heap while the Q073 shape holds its whole aggregation: one group per
// name variant, each with a DISTINCT collect of tax numbers (DECISION 3942 S1,
// target band [0.5, 1.5]).
func TestMemtrackCalibrationQ073(t *testing.T) {
	t.Parallel()
	if !InOwnProcess(t) {
		return
	}
	const entities = 100_000
	eng := mem3378Engine(t, &EngineOptions{},
		fmt.Sprintf(`UNWIND range(1, %d) AS i CREATE (:Entity {nif: 'PT' + toString(500000000 + i),
		   names: ['Name ' + toString(i %% 40000), ' NAME ' + toString((i * 7) %% 40000), 'name ' + toString((i * 13) %% 40000) + ' ']})`, entities))
	const q = `MATCH (e:Entity)
WHERE e.nif IS NOT NULL
UNWIND e.names AS variant
WITH toLower(trim(variant)) AS name, collect(DISTINCT e.nif) AS nifs
WHERE size(nifs) >= 2
RETURN name, nifs, size(nifs) AS holders
ORDER BY holders DESC, name
LIMIT $limit`
	params := map[string]expr.Value{"limit": expr.IntegerValue(200)}
	entry, autoParams, err := eng.parseAndAnalyse(q)
	if err != nil {
		t.Fatal(err)
	}
	params = mergeAutoParams(params, autoParams)
	if !entry.memRetains {
		t.Fatal("the Q073 shape is not recognised as retaining memory")
	}
	// Warm every cache the statement builds, so none moves the live heap while
	// it is measured.
	if _, err := mem3378Drain(eng.Run(context.Background(), q, params)); err != nil {
		t.Fatal(err)
	}

	ctx, st, err := eng.memPool.Begin(context.Background(), 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	snap := eng.g.BeginRead()
	defer eng.g.EndRead(snap)
	op, _, err := eng.buildReadPhysical(ctx, entry, entry.plan, params, newNowAwareRegistry(eng.reg, time.Now()), nil, snap, nil)
	if err != nil {
		t.Fatal(err)
	}
	base := liveHeap3378()
	if err := op.Init(ctx); err != nil {
		t.Fatal(err)
	}
	var row exec.Row
	if ok, err := op.Next(&row); !ok || err != nil {
		t.Fatalf("first row: %v, %v", ok, err)
	}
	live := liveHeap3378() - base
	tracked := st.Used()
	runtime.KeepAlive(op)
	ratio := float64(tracked) / float64(live)
	t.Logf("Q073 shape over %d entities: tracked %d B (grants, chunk-rounded), live %d B, ratio %.3f", entities, tracked, live, ratio)
	if ratio < 0.5 || ratio > 1.5 {
		t.Errorf("Q073 tracked/live = %.3f, outside [0.5, 1.5]", ratio)
	}
	if err := op.Close(); err != nil {
		t.Fatal(err)
	}
}
