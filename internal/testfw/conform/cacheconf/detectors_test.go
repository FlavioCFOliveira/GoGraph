package cacheconf_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/cacheconf"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// mutantEnv names the mutant a child process runs in TestHelperMutant.
const mutantEnv = "GOGRAPH_CACHECONF_MUTANT"

// build is the standard composition of the page cache; wrap lets a mutant
// replace the frame source.
func build(cfg cacheconf.Config, deps cacheconf.Deps, wrap func(*pagecache.Evictor) pagecache.FrameSource) (*cacheconf.Cache, error) {
	a, err := pagecache.NewArena(int64(cfg.Frames)*pagefile.PageSize, pagefile.PageSize)
	if err != nil {
		return nil, err
	}
	ft, err := pagecache.NewFrameTable(cfg.Frames, nil)
	if err != nil {
		return nil, errors.Join(err, a.Close())
	}
	pt, err := pagecache.NewPageTable(int(pagefile.FileKindUndo)+1, nil)
	if err != nil {
		ft.Close()
		return nil, errors.Join(err, a.Close())
	}
	ev, err := pagecache.NewEvictor(&pagecache.EvictorConfig{Frames: ft, Pages: pt, Reserve: cfg.Reserve, WriteBackWorkers: cfg.WriteBackWorkers})
	if err != nil {
		pt.Close()
		ft.Close()
		return nil, errors.Join(err, a.Close())
	}
	var src pagecache.FrameSource = ev
	if wrap != nil {
		src = wrap(ev)
	}
	p, err := pagecache.NewPager(&pagecache.PagerConfig{Arena: a, Frames: ft, Pages: pt, Files: deps.Files, Source: src, WAL: deps.WAL, MaxConcurrentIO: cfg.MaxConcurrentIO})
	if err != nil {
		ev.Close()
		pt.Close()
		ft.Close()
		return nil, errors.Join(err, a.Close())
	}
	c := &cacheconf.Cache{Arena: a, Frames: ft, Pages: pt, Evictor: ev, Pager: p}
	if cfg.Prefetch {
		c.Prefetcher, err = pagecache.NewPrefetcher(&pagecache.PrefetcherConfig{Pager: p, Workers: cfg.PrefetchWorkers})
		if err != nil {
			ev.Close()
			pt.Close()
			ft.Close()
			return nil, errors.Join(err, p.Close(), a.Close())
		}
	}
	return c, nil
}

// lyingGate acknowledges every EnsureDurable without forcing the WAL.
type lyingGate struct{}

func (lyingGate) EnsureDurable(uint64) error { return nil }

// droppedFile reports page writes as done without writing them.
type droppedFile struct{ pagefile.File }

func (f droppedFile) WriteAt(b []byte, _ int64) (int, error) { return len(b), nil }

// hangingSource turns ErrCacheExhausted into a wait for the context.
type hangingSource struct{ *pagecache.Evictor }

func (s hangingSource) AcquireFree(ctx context.Context) (uint32, error) {
	f, err := s.Evictor.AcquireFree(ctx)
	if errors.Is(err, pagecache.ErrCacheExhausted) {
		<-ctx.Done()
		return pagecache.UnmappedFrame, ctx.Err()
	}
	return f, err
}

// pinningFile leaks one pin during its first page write: it pins a resident
// frame and never releases it.
type pinningFile struct {
	pagefile.File
	frames func() *pagecache.FrameTable
	once   *sync.Once
}

func (f pinningFile) WriteAt(b []byte, off int64) (int, error) {
	f.once.Do(func() {
		ft := f.frames()
		for i := range ft.NumFrames() {
			if ft.State(i).FrameState() == pagecache.FrameBound && ft.Pin(i) {
				return
			}
		}
	})
	return f.File.WriteAt(b, off)
}

// leakPin builds a correct cache of at least 16 frames, so that a row runs to
// its end with one frame lost, over files that leak a pin.
func leakPin(_ *testing.T, cfg cacheconf.Config, deps cacheconf.Deps) (*cacheconf.Cache, error) {
	cfg.Frames = max(cfg.Frames, 16)
	var c *cacheconf.Cache // set before the first write
	once := &sync.Once{}
	files := map[pagefile.FileKind]pagefile.File{}
	for k, f := range deps.Files {
		files[k] = pinningFile{File: f, frames: func() *pagecache.FrameTable { return c.Frames }, once: once}
	}
	deps.Files = files
	var err error
	c, err = build(cfg, deps, nil)
	return c, err
}

// mutants are deliberately broken compositions; each must make the named row
// of the suite fail in a child process.
var mutants = map[string]struct {
	row     string
	factory cacheconf.Factory
	want    []string
}{
	"lying-gate": {
		row: "write-ahead",
		factory: func(_ *testing.T, cfg cacheconf.Config, deps cacheconf.Deps) (*cacheconf.Cache, error) {
			deps.WAL = lyingGate{}
			return build(cfg, deps, nil)
		},
		want: []string{"before the WAL was durable at it", "storage format §15.1 violated"},
	},
	"drops-writes": {
		row: "write-back-on-eviction",
		factory: func(_ *testing.T, cfg cacheconf.Config, deps cacheconf.Deps) (*cacheconf.Cache, error) {
			files := map[pagefile.FileKind]pagefile.File{}
			for k, f := range deps.Files {
				files[k] = droppedFile{f}
			}
			deps.Files = files
			return build(cfg, deps, nil)
		},
		want: []string{"after eviction pressure", "want"},
	},
	// The two checks of a leaked pin: at the end of a script, and at the close
	// of a row that counts none itself.
	"leaks-a-pin":            {row: "model", factory: leakPin, want: []string{"1 frames pinned after every pin was released"}},
	"leaks-a-pin-to-the-end": {row: "concurrent", factory: leakPin, want: []string{"1 frames still pinned when the cache closes"}},
	"hangs-on-exhaustion": {
		row: "exhaustion",
		factory: func(_ *testing.T, cfg cacheconf.Config, deps cacheconf.Deps) (*cacheconf.Cache, error) {
			return build(cfg, deps, func(e *pagecache.Evictor) pagecache.FrameSource { return hangingSource{e} })
		},
		want: []string{"want pagecache.ErrCacheExhausted", "context deadline exceeded"},
	},
}

// TestHelperMutant is not a test: it runs the mutant named by
// GOGRAPH_CACHECONF_MUTANT when TestDetectorsFire re-executes the binary.
func TestHelperMutant(t *testing.T) {
	name := os.Getenv(mutantEnv)
	if name == "" {
		t.Skip("helper process for TestDetectorsFire; runs only in a child process")
	}
	testfw.Begin(t)
	m, ok := mutants[name]
	if !ok {
		t.Fatalf("unknown mutant %q", name)
	}
	cacheconf.Run(t, m.factory, cacheconf.Caps{})
}

// TestDetectorsFire runs each mutant's row in a child process and requires
// the child to fail with the detector's message and the reproduce line.
func TestDetectorsFire(t *testing.T) {
	testfw.Begin(t)
	for name, m := range mutants {
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			//nolint:gosec // G204: re-executes this test binary with fixed arguments.
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperMutant$/^"+m.row+"$", "-test.count=1", "-test.v")
			cmd.Env = childEnv(mutantEnv + "=" + name)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() == 0 {
				t.Fatalf("child for mutant %q did not fail (err %v):\n%s", name, err, out)
			}
			for _, w := range append(m.want, "--- FAIL: TestHelperMutant/"+m.row, "REPRODUCE: GOGRAPH_TEST_SEED=") {
				if !strings.Contains(string(out), w) {
					t.Errorf("child output lacks %q:\n%s", w, out)
				}
			}
		})
	}
}

// childEnv is the parent's environment plus extra, with atexit_sleep_ms=0
// appended to GORACE so that a -race child does not sleep at exit.
func childEnv(extra ...string) []string {
	goRace := "atexit_sleep_ms=0"
	var env []string
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if k == "GORACE" {
			if v = strings.TrimSpace(v); v != "" {
				goRace = v + " " + goRace
			}
			continue
		}
		if k == mutantEnv {
			continue
		}
		env = append(env, kv)
	}
	return append(append(env, "GORACE="+goRace), extra...)
}
