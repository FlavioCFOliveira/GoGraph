package portalbase_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/cli"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/portalbase"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
)

// openScript ingests the synthetic sample and opens it; PortalBaseSchema,
// which runs on the opened store, is where the probe reads the cache.
const openScript = `seed = 1
scale = tiny
fsync.latency = false
---
PortalBaseFetch
PortalBaseIngest(path: "bulk")
PortalBaseOpen
PortalBaseSchema
`

// cacheProbe records the page-cache arena of the opened store before
// PortalBaseSchema runs. perftest.Forward is a perf.WorkerSetup, so the
// engine calls SetupWorker, never Setup.
type cacheProbe struct {
	perftest.Forward
	keys portalbase.Keys
	got  *atomic.Int64
}

func (p cacheProbe) SetupWorker(ctx context.Context, rc *perf.RunContext, w perf.Worker) error {
	st, err := p.keys.StoreOf(rc)
	if err != nil {
		return err
	}
	p.got.Store(portalbase.OpenedPageCacheBytes(st))
	return p.Forward.SetupWorker(ctx, rc, w)
}

func probedRegistry(t *testing.T, got *atomic.Int64) *perf.Registry {
	t.Helper()
	keys := portalbase.NewKeys()
	reg := perf.NewRegistry()
	for _, r := range []func(*perf.Registry) error{fixture.Register, func(r *perf.Registry) error { return portalbase.RegisterWith(r, keys) }} {
		if err := r(reg); err != nil {
			t.Fatal(err)
		}
	}
	wrapped, err := perftest.Wrap(reg, func(tt *perf.TaskType, task perf.Task) perf.Task {
		if tt.Name == "PortalBaseSchema" {
			return cacheProbe{Forward: perftest.Forward{Inner: task}, keys: keys, got: got}
		}
		return task
	})
	if err != nil {
		t.Fatal(err)
	}
	return wrapped
}

// TestPageCacheProperty: portalbase.pagecache sets the page-cache arena of
// the store PortalBaseOpen opens, read back from the opened store (the value
// differs from the engine default, so an ignored property fails), and a value
// below the engine minimum is refused at bind time. One run: each ingests
// the synthetic sample.
func TestPageCacheProperty(t *testing.T) {
	t.Parallel()
	script := filepath.Join(testbin.TempDir(t), "open.bench")
	if err := os.WriteFile(script, []byte(openScript), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Run("set", func(t *testing.T) {
		t.Parallel()
		const want = 2 * paged.MinPageCacheBytes // 2 MiB, not the 64 MiB default
		var got atomic.Int64
		perftest.RunRegistry(t, probedRegistry(t, &got), script, portalbase.PropPageCache+"="+strconv.FormatInt(want, 10))
		if g := got.Load(); g != want {
			t.Errorf("opened page cache %d bytes, want %d", g, want)
		}
	})
	t.Run("below minimum", func(t *testing.T) {
		t.Parallel()
		var got atomic.Int64
		_, _, _, err := cli.Load(probedRegistry(t, &got), script,
			[]string{portalbase.PropPageCache + "=" + strconv.FormatInt(paged.MinPageCacheBytes-1, 10)})
		if !errors.Is(err, cli.ErrUsage) || !errors.Is(err, perf.ErrInvalidValue) {
			t.Errorf("below-minimum page cache: %v, want a usage error wrapping perf.ErrInvalidValue", err)
		}
	})
}
