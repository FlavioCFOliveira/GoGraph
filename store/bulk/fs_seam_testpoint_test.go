//go:build gograph_testpoint

package bulk_test

// Host-crash tests of the build through its filesystem seam (sprint 384 task
// 3640): a power loss at each of the build's five test points, on the
// simulated disk, leaves a directory the store open either refuses as an
// uncommitted creation or opens with the complete input; never corruption,
// never a partial graph.
//
// Compiled only under the gograph_testpoint build tag (internal/testfw/tpoint).
//
// Layer: short.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/tpoint"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
)

func TestBuildCrashHostAtTestPoints(t *testing.T) {
	testfw.Begin(t)
	for _, point := range []string{
		bulk.CrashpointNodes, bulk.CrashpointRelationships, bulk.CrashpointAdjacency,
		bulk.CrashpointIndexes, bulk.CrashpointPublished,
	} {
		t.Run(point, func(t *testing.T) {
			env := testfw.Begin(t)
			d, dir := seamDisk(t, env)
			in := randomSeamInput(env)
			fired := false
			tpoint.Install(t, env, tpoint.FailAt(point, 1, func() {
				fired = true
				d.CrashHost()
			}))
			_, err := bulk.Build(t.Context(), dir, in.input(), seamBuildOptions(d.PageFS(), d.WALFS()))
			if !fired {
				t.Fatalf("test point %s never fired (Build: %v)", point, err)
			}
			if point == bulk.CrashpointPublished && err != nil {
				t.Fatalf("Build crashed after its commit point = %v, want success", err)
			}
			o, err := openSeam(t.Context(), dir, d.PageFS(), d.WALFS())
			var uncommitted *store.UncommittedStoreError
			switch {
			case err == nil:
				requireCounts(t, o, in)
			case point == bulk.CrashpointPublished:
				t.Fatalf("open after a crash past the commit point = %v, want the complete store", err)
			case errors.Is(err, store.ErrCorruption):
				t.Fatalf("open after a crash at %s reports corruption: %v", point, err)
			case !errors.As(err, &uncommitted):
				t.Fatalf("open after a crash at %s = %v, want *store.UncommittedStoreError or the complete store", point, err)
			}
			if err != nil {
				return
			}
			// A complete store opens again after another power loss.
			d.CrashHost()
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			o, err = openSeam(ctx, dir, d.PageFS(), d.WALFS())
			if err != nil {
				t.Fatalf("reopen after a second host crash: %v", err)
			}
			requireCounts(t, o, in)
		})
	}
}
