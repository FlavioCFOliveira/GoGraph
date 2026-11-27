package csrorder

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// cache_test.go — the fixture memo's own contract, in the short layer.
//
// HubFixture, PowerLawFixture and RMATFixture reach cachedGraph only with
// benchmark-sized builds, which run in the soak layer and the benchmarks. The memo
// itself is size-independent, so it is checked here with a trivial build: a memo
// that rebuilt on every call would multiply every benchmark's setup, and one that
// cached a failed build would hand a nil graph to every later caller.

// forgetCached removes name from the package memo so a test leaves no entry behind.
func forgetCached(t *testing.T, name string) {
	t.Helper()
	t.Cleanup(func() {
		graphMu.Lock()
		delete(graphCache, name)
		graphMu.Unlock()
	})
}

func TestCachedGraph_BuildsOnceAndMemoises(t *testing.T) {
	const name = "test-cachedGraph-memo"
	forgetCached(t, name)

	builds := 0
	built := lpg.New[string, float64](adjlist.Config{})
	build := func() (*lpg.Graph[string, float64], error) {
		builds++
		return built, nil
	}
	for i := range 3 {
		g, err := cachedGraph(name, build)
		if err != nil {
			t.Fatalf("call %d: cachedGraph: %v", i, err)
		}
		if g != built {
			t.Fatalf("call %d: cachedGraph returned %p, want the built graph %p", i, g, built)
		}
	}
	if builds != 1 {
		t.Fatalf("build ran %d times over 3 calls, want 1", builds)
	}
}

func TestCachedGraph_DoesNotCacheAFailedBuild(t *testing.T) {
	const name = "test-cachedGraph-error"
	forgetCached(t, name)

	errBuild := errors.New("build failed")
	g, err := cachedGraph(name, func() (*lpg.Graph[string, float64], error) {
		return nil, errBuild
	})
	if !errors.Is(err, errBuild) || g != nil {
		t.Fatalf("failing build: cachedGraph = (%v, %v), want (nil, %v)", g, err, errBuild)
	}

	built := lpg.New[string, float64](adjlist.Config{})
	g, err = cachedGraph(name, func() (*lpg.Graph[string, float64], error) {
		return built, nil
	})
	if err != nil || g != built {
		t.Fatalf("build after a failure: cachedGraph = (%p, %v), want (%p, nil): the failure was cached", g, err, built)
	}
}
