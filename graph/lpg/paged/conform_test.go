package paged_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/fsconf"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/graphconf"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// conformCloseTimeout bounds the Close of a conformance engine.
const conformCloseTimeout = 60 * time.Second

// TestPagedReadViewConformance runs the graph.View conformance suite over the
// views of paged.Graph, which are *paged.ReadView values documented safe for
// concurrent use except Close.
func TestPagedReadViewConformance(t *testing.T) {
	testfw.Begin(t)
	graphconf.RunView(t, func(t *testing.T, env *testfw.Env) graph.GraphV2[int64, float64] {
		return readViewGraph{openConformPaged(t, env)}
	}, graphconf.ViewCaps{Concurrent: true})
}

// openConformPaged opens an in-memory paged graph with engcfg options and
// closes it when the test ends.
func openConformPaged(t *testing.T, env *testfw.Env) *paged.Graph[int64, float64] {
	t.Helper()
	opts, _ := engcfg.New(t, env).Paged()
	g, err := paged.OpenInMemory[int64, float64](t.Context(), paged.Config[int64, float64]{
		Codec: codec.Int64(), WeightCodec: codec.Float64Weight(),
	}, &opts)
	if err != nil {
		t.Fatalf("paged.OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), conformCloseTimeout)
		defer cancel()
		if err := g.Close(ctx); err != nil {
			t.Errorf("paged.Graph.Close: %v", err)
		}
	})
	return g
}

// readViewGraph is a paged.Graph whose View additionally asserts that the
// view is a *paged.ReadView, the implementation under test.
type readViewGraph struct{ *paged.Graph[int64, float64] }

// View opens a view and fails it when the view is not a *paged.ReadView.
func (g readViewGraph) View(ctx context.Context) (graph.View[int64, float64], error) {
	v, err := g.Graph.View(ctx)
	if err != nil {
		return nil, err
	}
	if _, ok := v.(*paged.ReadView[int64, float64]); !ok {
		v.Close()
		return nil, errNotReadView
	}
	return v, nil
}

// errNotReadView reports a paged view of an unexpected type.
var errNotReadView = errors.New("paged.Graph.View did not return a *paged.ReadView")

// TestNoSyncFSConformance runs the seam conformance suites over the
// in-memory mode's filesystems: the operating system with every fsync
// elided. The data-file one does not implement pagefile.DirFS (index builds
// of the in-memory mode spill to the operating system, indexsort.go), and
// the WAL one opens without O_NOFOLLOW.
func TestNoSyncFSConformance(t *testing.T) {
	testfw.Begin(t)
	t.Run("data", func(t *testing.T) {
		testfw.Begin(t)
		fsconf.RunPageFS(t, func(_ *testing.T, env *testfw.Env) (pagefile.FS, string) {
			return paged.NoSyncDataFSForTest(), env.TempDir()
		}, fsconf.Caps{Symlinks: true, PermissionBits: true})
	})
	t.Run("wal", func(t *testing.T) {
		testfw.Begin(t)
		fsconf.RunWALFS(t, func(_ *testing.T, env *testfw.Env) (faultfs.WALBackend, string) {
			return paged.NoSyncWALFSForTest(), env.TempDir()
		}, fsconf.Caps{PermissionBits: true})
	})
}
