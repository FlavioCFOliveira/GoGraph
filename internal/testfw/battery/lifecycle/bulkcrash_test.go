//go:build gograph_testpoint

package lifecycle_test

// A crash during bulk.Build at each of its test points (sprint 384 task
// 3663): a process kill or a power loss on the simulated disk leaves a
// directory the store open refuses as an uncommitted creation
// (*store.UncommittedStoreError) or opens complete — equal to the reference
// model of the input and clean at storecheck level 3 — never corrupt and never
// partial. A crash after the commit point (bulk.build.published) must leave
// the complete store.
//
// Compiled only under the gograph_testpoint build tag (internal/testfw/tpoint);
// the rows run one at a time (the test-point hook is process-wide).
//
// Layer: short (one random graph per point); soak (five per point).

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/tpoint"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
)

// TestBuildCrashAtTestPoints runs, per bulk test point, the rows of the layer.
func TestBuildCrashAtTestPoints(t *testing.T) {
	testfw.Begin(t)
	reps := 1
	if testfw.Layer() >= testfw.Soak {
		reps = 5
	}
	points := []string{
		bulk.CrashpointNodes, bulk.CrashpointRelationships, bulk.CrashpointAdjacency,
		bulk.CrashpointIndexes, bulk.CrashpointPublished,
	}
	for _, point := range points {
		for rep := range reps {
			t.Run(fmt.Sprintf("%s/rep=%d", point, rep), func(t *testing.T) {
				env := testfw.Begin(t)
				buildCrashRow(t, env, point)
			})
		}
	}
}

// buildCrashRow is one row.
func buildCrashRow(t *testing.T, env *testfw.Env, point string) {
	t.Helper()
	ctx := ctxFor(t)
	r := env.Rand()
	gd := drawGraph(env)
	host := r.IntN(2) == 0
	env.AddNote(fmt.Sprintf("bulkcrash{point=%s host=%t nodes=%d rels=%d}", point, host, len(gd.Nodes), len(gd.Rels)))
	d := simdisk.NewDisk(r.Uint64(), 0)
	dir := simDir(t, env, d)
	var fired atomic.Bool
	tpoint.Install(t, env, tpoint.FailAt(point, 1, func() {
		fired.Store(true)
		if host {
			d.CrashHost()
		} else {
			d.CrashProcess()
		}
	}))
	_, berr := bulk.Build(ctx, dir, bulkInput(t, gd), buildOptions(t, d))
	if !fired.Load() {
		t.Fatalf("test point %s never fired (Build: %v)", point, berr)
	}
	o, err := openSim(ctx, d, dir)
	var uncommitted *store.UncommittedStoreError
	switch {
	case err == nil:
	case point == bulk.CrashpointPublished:
		t.Fatalf("open after a crash past the commit point = %v, want the complete store", err)
	case errors.As(err, &uncommitted):
		return
	default:
		t.Fatalf("open after a crash at %s = %v, want *store.UncommittedStoreError or the complete store", point, err)
	}
	m, v := bulkModel(ctx, t, gd, o.Paged())
	requireModel(ctx, t, "store opened after the crash at "+point, m, v, o.Paged())
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	requireClean(ctx, t, "store opened after the crash at "+point, simInput(d, dir))
}
