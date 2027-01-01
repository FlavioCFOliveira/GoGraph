package largerthanram

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// Store geometry. The serving cache is the smallest the acceptance criterion
// admits (32 MiB); the paper count and the abstract size (gen_test.go) give
// data files at least minRatio times it on disk: about 19 KiB per paper, most
// of it the abstract's packed chain in props.bin (one whole page and a head
// run, task 3524). The run fails below that ratio rather than pass a
// cache-resident workload as an out-of-cache one.
const (
	cacheBytes = 32 << 20
	// budgetBytes is the store's one memory budget B (D17a): the page cache
	// plus 48 MiB for the WAL buffer (16 MiB), query memory and RAM
	// metadata (page table, frame metadata, projections, algorithm state).
	budgetBytes = cacheBytes + 48<<20
	minRatio    = 16
	papers      = 34_000
	// loadCacheBytes is the page cache of the load only, large enough to
	// hold the whole store, so the load is not the I/O-bound part of the
	// run: through a 32 MiB cache it is about 15 times slower (FINDING
	// 5586). Every later open serves with cacheBytes and budgetBytes, and
	// the memory bound is asserted over those phases only.
	loadCacheBytes = 1 << 30
	loadBatch      = 500
	closeWait      = 5 * time.Minute
)

// openOpts are the store options of every serving open: the workload, the
// reopen after the crash and the crash child.
func openOpts() store.Options[string, float64] {
	return store.Options[string, float64]{
		Codec:             txn.NewStringCodec(),
		WeightCodec:       txn.NewFloat64WeightCodec(),
		PageCacheBytes:    cacheBytes,
		MemoryBudgetBytes: budgetBytes,
	}
}

func openStore(ctx context.Context, dir string) (*store.Opened[string, float64], error) {
	return store.OpenPagedCtx(ctx, dir, openOpts(), nil)
}

// openLoad creates the store in dir with the load-time cache and no budget
// bound (tracking only).
func openLoad(ctx context.Context, dir string) (*store.Opened[string, float64], error) {
	opts := openOpts()
	opts.PageCacheBytes, opts.MemoryBudgetBytes = loadCacheBytes, 0
	return store.OpenPagedCtx(ctx, dir, opts, nil)
}

func closeStore(o *store.Opened[string, float64]) error {
	ctx, cancel := context.WithTimeout(context.Background(), closeWait)
	defer cancel()
	return o.CloseCtx(ctx)
}

// cacheCounters are cumulative page-cache counters.
type cacheCounters struct {
	faults, hits, pagesRead, evictions, cooperative, exhausted uint64
}

func sampleCache(o *store.Opened[string, float64]) cacheCounters {
	c := o.Paged().Components()
	p, e := c.Pager.Stats(), c.Evictor.Stats()
	return counters(&p, &e)
}

func counters(p *pagecache.PagerStats, e *pagecache.EvictorStats) cacheCounters {
	return cacheCounters{
		faults: p.Faults, hits: p.Hits, pagesRead: p.PagesRead,
		evictions: e.Evictions, cooperative: e.CooperativeEvictions, exhausted: e.Exhausted,
	}
}

func (c cacheCounters) sub(d cacheCounters) cacheCounters {
	return cacheCounters{
		faults: c.faults - d.faults, hits: c.hits - d.hits, pagesRead: c.pagesRead - d.pagesRead,
		evictions: c.evictions - d.evictions, cooperative: c.cooperative - d.cooperative,
		exhausted: c.exhausted - d.exhausted,
	}
}

// load creates the store in dir and commits every paper and citation, then
// closes it.
func load(ctx context.Context, t *testing.T, dir string) {
	t.Helper()
	o, err := openLoad(ctx, dir)
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	var buf []int
	for lo := 0; lo < papers; lo += loadBatch {
		tx := o.Store().Begin()
		for i := lo; i < min(lo+loadBatch, papers); i++ {
			if err := addPaper(tx, i, &buf); err != nil {
				t.Fatalf("paper %d: %v", i, errors.Join(err, tx.Rollback(), closeStore(o)))
			}
		}
		if err := tx.CommitCtx(ctx); err != nil {
			t.Fatalf("commit papers from %d: %v", lo, errors.Join(err, closeStore(o)))
		}
	}
	// The index is created after the load so that its population reads the
	// store through a cache sixteen times smaller than the data.
	eng := cypher.NewEngineWithOpened(o)
	err = drainTx(ctx, eng, "CREATE INDEX paper_id FOR (p:Paper) ON (p.id)", nil)
	if err := errors.Join(err, eng.Close(), closeStore(o)); err != nil {
		t.Fatalf("index and close: %v", err)
	}
}

// addPaper buffers paper i and its citations in tx.
func addPaper(tx *txn.Tx[string, float64], i int, buf *[]int) error {
	key := paperKey(i)
	err := errors.Join(
		tx.SetNodeLabel(key, labelPaper),
		tx.SetNodeProperty(key, propID, lpg.Int64Value(int64(i))),
		tx.SetNodeProperty(key, propTitle, lpg.StringValue(title(i))),
		tx.SetNodeProperty(key, propYear, lpg.Int64Value(year(i))),
		tx.SetNodeProperty(key, propAbstract, lpg.StringValue(abstract(i))),
	)
	if highlighted(i) {
		err = errors.Join(err, tx.SetNodeLabel(key, labelHighlight))
	}
	*buf = citations(i, *buf)
	for _, j := range *buf {
		err = errors.Join(err, tx.AddEdge(key, paperKey(j), 1), tx.SetEdgeLabel(key, paperKey(j), relCites))
	}
	return err
}

// drain runs q and hands every row to row (nil: rows discarded).
func drain(ctx context.Context, eng *cypher.Engine, q string, params map[string]expr.Value, row func([]expr.Value) error) error {
	res, err := eng.Run(ctx, q, params)
	if err != nil {
		return fmt.Errorf("%s: %w", q, err)
	}
	for res.Next() {
		if row != nil {
			vals := make([]expr.Value, len(res.Columns()))
			for i := range vals {
				vals[i] = res.ValueAt(i)
			}
			if err := row(vals); err != nil {
				return errors.Join(fmt.Errorf("%s: %w", q, err), res.Close())
			}
		}
	}
	if err := res.Err(); err != nil {
		return errors.Join(fmt.Errorf("%s: %w", q, err), res.Close())
	}
	return res.Close()
}

// drainTx runs the write statement q in its own transaction.
func drainTx(ctx context.Context, eng *cypher.Engine, q string, params map[string]expr.Value) error {
	res, err := eng.RunInTx(ctx, q, params)
	if err != nil {
		return fmt.Errorf("%s: %w", q, err)
	}
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		return errors.Join(fmt.Errorf("%s: %w", q, err), res.Close())
	}
	return res.Close()
}

// diskUsage is the store directory's allocated bytes: data files and the rest
// (WAL and control files).
type diskUsage struct{ data, wal uint64 }

func storeSize(dir string) (diskUsage, error) {
	var u diskUsage
	pages := filepath.Join(dir, pagefile.PagesDir)
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		var alloc uint64
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Blocks > 0 {
			alloc = uint64(st.Blocks) * 512
		}
		if rel, rerr := filepath.Rel(pages, path); rerr == nil && filepath.IsLocal(rel) {
			u.data += alloc
		} else {
			u.wal += alloc
		}
		return nil
	})
	return u, err
}

// pagedView pins a snapshot of o and returns its read view and its release.
func pagedView(o *store.Opened[string, float64]) (*paged.ReadView[string, float64], func()) {
	pg := o.Paged()
	s := pg.BeginRead()
	v, ok := pg.PagedView(s).(*paged.ReadView[string, float64])
	if !ok {
		pg.EndRead(s)
		return nil, func() {}
	}
	return v, func() { pg.EndRead(s) }
}
