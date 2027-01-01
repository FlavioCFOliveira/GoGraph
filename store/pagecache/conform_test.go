package pagecache_test

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/cacheconf"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestConformance runs the cacheconf page-cache suite over the store's
// composition: Arena, FrameTable, PageTable, Evictor (or the random-victim
// source of SetVictimHookForTest), Pager and Prefetcher.
func TestConformance(t *testing.T) {
	testfw.Begin(t)
	cacheconf.Run(t, newConformCache, cacheconf.Caps{RandomVictim: true})
}

// newConformCache builds the page cache of cfg exactly as the paged store
// composes it, with the victim hook when cfg asks for one.
func newConformCache(_ *testing.T, cfg cacheconf.Config, deps cacheconf.Deps) (*cacheconf.Cache, error) {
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
	ev, err := pagecache.NewEvictor(&pagecache.EvictorConfig{Frames: ft, Pages: pt, Reserve: cfg.Reserve, WriteBackWorkers: cfg.WriteBackWorkers, Label: "cacheconf"})
	if err != nil {
		pt.Close()
		ft.Close()
		return nil, errors.Join(err, a.Close())
	}
	var src pagecache.FrameSource = ev
	if cfg.VictimPick != nil {
		src = pagecache.SetVictimHookForTest(ev, cfg.VictimPick)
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
		c.Prefetcher, err = pagecache.NewPrefetcher(&pagecache.PrefetcherConfig{Pager: p, Workers: cfg.PrefetchWorkers, Label: "cacheconf"})
		if err != nil {
			ev.Close()
			pt.Close()
			ft.Close()
			return nil, errors.Join(err, p.Close(), a.Close())
		}
	}
	return c, nil
}
