// Example 38_larger_than_cache — a paged store several times larger than its
// page cache, read at random after a cold reopen.
//
// GoGraph's storage engine is disk-primary: the graph lives in paged data
// files and RAM holds only a bounded page cache over them. This example makes
// that observable. It loads a seeded citation graph into a durable paged
// store whose page cache is a small fraction of the data, closes it, reopens
// it with a cold cache, and answers a random-access read workload — point
// lookups of papers and of the papers they cite — that cannot be served from
// the cache alone. Every answer is checked against the generator, and the run
// reports the page cache's faults, hits and evictions, the process's resident
// memory, and the store's size on disk.
//
// # Model
//
//	(:Paper {id, title, year, refs, abstract})
//	(:Paper)-[:CITES]->(:Paper)          // always to an older paper
//
// Paper i is published in a year that never decreases with i and cites refs
// distinct earlier papers, chosen by a seeded RNG. The title and abstract are
// derived from i alone, so a reader can recompute what any paper must hold
// without keeping the dataset in memory.
//
// # Phases
//
//  1. Load — papers and citations are committed through store/txn
//     transactions of loadBatch papers each, with a load-time page cache
//     (-load-cache-mib) that is itself smaller than the data: dirty pages are
//     written back and evicted while the load runs.
//  2. Close — the final checkpoint writes the remaining dirty pages back.
//  3. Cold reopen — store.OpenPaged, now with the serving page cache
//     (-cache-mib), recovers nothing but the WAL tail after the checkpoint;
//     no page of the graph is resident.
//  4. Random reads — reads random papers (properties through
//     lpg.Graph.NodePropertiesCtx, citations through one graph.View), and
//     verifies every value, every citation count and the citation-order
//     invariant (a cited paper is never newer).
//
// # Scale
//
// The default loads 20 000 papers and serves them from a 2 MiB page cache;
// the data on disk is many times the cache. -papers, -refs, -cache-mib and
// -load-cache-mib scale it; -dir places the store on a chosen disk (by
// default a temporary directory, removed on exit).
//
//	go run ./examples/38_larger_than_cache -papers 400000 -cache-mib 16
//	go run ./examples/38_larger_than_cache -dir /Volumes/Data/ex38
//
// Bare output lines are deterministic facts for a fixed configuration; lines
// prefixed with "# " are telemetry that varies per run and per machine.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/examples/internal/exprof"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// Model vocabulary.
const (
	labelPaper   = "Paper"
	relCites     = "CITES"
	propID       = "id"
	propTitle    = "title"
	propYear     = "year"
	propRefs     = "refs"
	propAbstract = "abstract"
)

const (
	// loadBatch is the number of papers committed per load transaction.
	loadBatch = 500
	// firstYear is the publication year of paper 0; papersPerYear papers
	// are published each year after it.
	firstYear     = 1970
	papersPerYear = 1000
	// minRatio is the smallest data-to-cache ratio the example accepts as
	// "larger than the cache": the run fails below it rather than report a
	// cache-resident workload as an out-of-cache one.
	minRatio = 4.0
	// closeTimeout bounds a store's close (final checkpoint included).
	closeTimeout = 120 * time.Second
	// checkEvery bounds how often the loops poll ctx for cancellation.
	checkEvery = 1024
)

// config captures every scale knob.
type config struct {
	papers   int    // number of :Paper nodes
	refs     int    // citations per paper (fewer for the first papers)
	reads    int    // random papers read in the read phase
	cacheMiB int    // page-cache arena of the read phase, in MiB
	loadMiB  int    // page-cache arena of the load phase, in MiB
	seed     int64  // RNG seed; fixes the citations and the read sample
	dir      string // store directory; empty: a temporary directory
}

func defaultConfig() config {
	return config{papers: 20_000, refs: 8, reads: 2_000, cacheMiB: 2, loadMiB: 64, seed: 1}
}

func (c config) validate() error {
	minCache := int(paged.MinPageCacheBytes >> 20)
	switch {
	case c.papers < 2:
		return fmt.Errorf("papers must be >= 2, got %d", c.papers)
	case c.refs < 1:
		return fmt.Errorf("refs must be >= 1, got %d", c.refs)
	case c.reads < 1:
		return fmt.Errorf("reads must be >= 1, got %d", c.reads)
	case c.cacheMiB < minCache:
		return fmt.Errorf("cache-mib must be >= %d (the engine's minimum arena), got %d", minCache, c.cacheMiB)
	case c.loadMiB < minCache:
		return fmt.Errorf("load-cache-mib must be >= %d (the engine's minimum arena), got %d", minCache, c.loadMiB)
	}
	return nil
}

func main() {
	cfg := defaultConfig()
	flag.IntVar(&cfg.papers, "papers", cfg.papers, "number of :Paper nodes")
	flag.IntVar(&cfg.refs, "refs", cfg.refs, "citations per paper")
	flag.IntVar(&cfg.reads, "reads", cfg.reads, "random papers read after the cold reopen")
	flag.IntVar(&cfg.cacheMiB, "cache-mib", cfg.cacheMiB, "page-cache arena of the read phase, in MiB")
	flag.IntVar(&cfg.loadMiB, "load-cache-mib", cfg.loadMiB, "page-cache arena of the load phase, in MiB")
	flag.Int64Var(&cfg.seed, "seed", cfg.seed, "RNG seed (fixes citations and the read sample)")
	flag.StringVar(&cfg.dir, "dir", "", "store directory (must be absent or empty; default: a temporary directory removed on exit)")
	prof := exprof.Bind(flag.CommandLine)
	flag.Parse()
	if err := prof.Run(os.Stdout, func() error {
		return run(context.Background(), os.Stdout, cfg)
	}); err != nil {
		log.Fatal(err)
	}
}

// run loads, closes, reopens and reads the store described by cfg and writes
// the report to w.
func run(ctx context.Context, w io.Writer, cfg config) error {
	if err := cfg.validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	dir := cfg.dir
	if dir == "" {
		tmp, err := os.MkdirTemp("", "gograph-ex38-")
		if err != nil {
			return fmt.Errorf("temp dir: %w", err)
		}
		defer func() { _ = os.RemoveAll(tmp) }() // best-effort removal of a private temporary directory
		dir = filepath.Join(tmp, "store")
	}
	cacheBytes := int64(cfg.cacheMiB) << 20

	fmt.Fprintf(w, "config.papers=%d\n", cfg.papers)
	fmt.Fprintf(w, "config.refs=%d\n", cfg.refs)
	fmt.Fprintf(w, "config.reads=%d\n", cfg.reads)
	fmt.Fprintf(w, "config.cache_mib=%d\n", cfg.cacheMiB)
	fmt.Fprintf(w, "config.load_cache_mib=%d\n", cfg.loadMiB)
	fmt.Fprintf(w, "config.seed=%d\n", cfg.seed)

	ld, err := load(ctx, dir, int64(cfg.loadMiB)<<20, cfg)
	if err != nil {
		return fmt.Errorf("load: %w", err)
	}
	fmt.Fprintf(w, "load.papers=%d\n", cfg.papers)
	fmt.Fprintf(w, "load.citations=%d\n", ld.citations)
	fmt.Fprintf(w, "# load.elapsed=%s\n", ld.elapsed.Round(time.Millisecond))
	fmt.Fprintf(w, "# load.papers_per_s=%.0f\n", float64(cfg.papers)/ld.elapsed.Seconds())
	fmt.Fprintf(w, "# load.cache.faults=%d evictions=%d dirty_evictions=%d writebacks=%d\n",
		ld.cache.faults, ld.cache.evictions, ld.cache.dirtyEvictions, ld.cache.writeBacks)

	disk, err := storeSize(dir)
	if err != nil {
		return fmt.Errorf("store size: %w", err)
	}
	ratio := float64(disk.dataAllocated) / float64(cacheBytes)
	fmt.Fprintf(w, "store.larger_than_cache=%t\n", ratio >= minRatio)
	fmt.Fprintf(w, "# store.data_bytes_on_disk=%s (apparent %s)\n", humanBytes(disk.dataAllocated), humanBytes(disk.dataApparent))
	fmt.Fprintf(w, "# store.wal_bytes_on_disk=%s\n", humanBytes(disk.walAllocated))
	fmt.Fprintf(w, "# store.page_cache_bytes=%s\n", humanBytes(uint64(cacheBytes)))
	fmt.Fprintf(w, "# store.data_to_cache_ratio=%.1f\n", ratio)
	if ratio < minRatio {
		return fmt.Errorf("the data files hold %s on disk, %.1fx the %s page cache: below the %.0fx this example requires; raise -papers or lower -cache-mib",
			humanBytes(disk.dataAllocated), ratio, humanBytes(uint64(cacheBytes)), minRatio)
	}

	rd, err := readBack(ctx, dir, cacheBytes, cfg)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	fmt.Fprintf(w, "read.papers=%d\n", rd.papers)
	fmt.Fprintf(w, "read.citations=%d\n", rd.citations)
	fmt.Fprintf(w, "read.mismatches=%d\n", rd.mismatches)
	fmt.Fprintf(w, "read.cache_faulted=%t\n", rd.cache.faults > 0)
	fmt.Fprintf(w, "read.cache_evicted=%t\n", rd.cache.evictions+rd.cache.cooperative > 0)
	fmt.Fprintf(w, "# reopen.elapsed=%s\n", rd.reopen.Round(time.Microsecond))
	fmt.Fprintf(w, "# read.elapsed=%s\n", rd.elapsed.Round(time.Millisecond))
	fmt.Fprintf(w, "# read.papers_per_s=%.0f\n", float64(rd.papers)/rd.elapsed.Seconds())
	fmt.Fprintf(w, "# read.cache.faults=%d hits=%d hit_ratio=%.3f\n",
		rd.cache.faults, rd.cache.hits, safeRatio(rd.cache.hits, rd.cache.hits+rd.cache.faults))
	fmt.Fprintf(w, "# read.cache.evictions=%d cooperative=%d pages_read=%d\n",
		rd.cache.evictions, rd.cache.cooperative, rd.cache.pagesRead)
	fmt.Fprintf(w, "# read.bytes_read=%s\n", humanBytes(rd.cache.pagesRead*pagefile.PageSize))
	fmt.Fprintf(w, "# read.pages_per_record=%.2f (pages read per paper or citation read)\n",
		safeRatio(rd.cache.pagesRead, uint64(rd.papers+rd.citations))) //nolint:gosec // G115: counts are non-negative.

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	fmt.Fprintf(w, "# mem.heap_alloc=%s\n", humanBytes(ms.HeapAlloc))
	fmt.Fprintf(w, "# mem.sys=%s\n", humanBytes(ms.Sys))
	if rss, ok := maxRSS(); ok {
		fmt.Fprintf(w, "# rss.max=%s\n", humanBytes(rss))
	}
	if rd.mismatches != 0 {
		return fmt.Errorf("%d read value(s) disagreed with the generator: the store returned data it was not given", rd.mismatches)
	}
	return nil
}

// cacheCounters are page-cache counter deltas over one phase.
type cacheCounters struct {
	faults, hits, pagesRead                            uint64
	evictions, dirtyEvictions, cooperative, writeBacks uint64
}

// sampleCache reads the page cache's cumulative counters.
func sampleCache(c *paged.Components) (pagecache.PagerStats, pagecache.EvictorStats) {
	return c.Pager.Stats(), c.Evictor.Stats()
}

// delta returns the counters accumulated between two samples.
func delta(p0 pagecache.PagerStats, e0 pagecache.EvictorStats, p1 pagecache.PagerStats, e1 pagecache.EvictorStats) cacheCounters {
	return cacheCounters{
		faults:         p1.Faults - p0.Faults,
		hits:           p1.Hits - p0.Hits,
		pagesRead:      p1.PagesRead - p0.PagesRead,
		evictions:      e1.Evictions - e0.Evictions,
		dirtyEvictions: e1.DirtyEvictions - e0.DirtyEvictions,
		cooperative:    e1.CooperativeEvictions - e0.CooperativeEvictions,
		writeBacks:     e1.WriteBacks - e0.WriteBacks,
	}
}

// openStore opens, or creates, the paged store in dir with a page cache of
// cacheBytes.
func openStore(ctx context.Context, dir string, cacheBytes int64) (*store.Opened[string, float64], error) {
	return store.OpenPagedCtx(ctx, dir, store.Options[string, float64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
	}, &paged.Options{PageCacheBytes: cacheBytes})
}

// closeStore closes o (final checkpoint, then the WAL), bounded by
// closeTimeout.
func closeStore(ctx context.Context, o *store.Opened[string, float64]) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	return o.CloseCtx(cctx)
}

// loadStats is what the load phase measured.
type loadStats struct {
	citations int
	elapsed   time.Duration
	cache     cacheCounters
}

// load creates the store in dir and commits every paper and citation through
// transactions of loadBatch papers, then closes the store.
func load(ctx context.Context, dir string, cacheBytes int64, cfg config) (_ loadStats, err error) {
	o, err := openStore(ctx, dir, cacheBytes)
	if err != nil {
		return loadStats{}, fmt.Errorf("store.OpenPaged: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			err = errors.Join(err, closeStore(ctx, o))
		}
	}()
	//nolint:gosec // G404: a seeded math/rand is intentional — the example must
	// reproduce a fixed citation graph for a given -seed.
	rng := rand.New(rand.NewSource(cfg.seed))
	comps := o.Paged().Components()
	p0, e0 := sampleCache(comps)
	start := time.Now()
	st := loadStats{}
	cited := make(map[int]struct{}, cfg.refs)
	for lo := 0; lo < cfg.papers; lo += loadBatch {
		if err := ctx.Err(); err != nil {
			return loadStats{}, err
		}
		tx := o.Store().Begin()
		for i := lo; i < min(lo+loadBatch, cfg.papers); i++ {
			n, err := addPaper(tx, rng, i, cfg.refs, cited)
			if err != nil {
				return loadStats{}, errors.Join(fmt.Errorf("paper %d: %w", i, err), tx.Rollback())
			}
			st.citations += n
		}
		if err := tx.Commit(); err != nil {
			return loadStats{}, fmt.Errorf("commit papers %d..%d: %w", lo, min(lo+loadBatch, cfg.papers)-1, err)
		}
	}
	st.elapsed = time.Since(start)
	p1, e1 := sampleCache(comps)
	st.cache = delta(p0, e0, p1, e1)
	closed = true
	if err := closeStore(ctx, o); err != nil {
		return loadStats{}, fmt.Errorf("close: %w", err)
	}
	return st, nil
}

// addPaper buffers paper i and its citations in tx and returns the number of
// citations. Citations go to distinct earlier papers; a paper cites
// min(refs, i) of them.
func addPaper(tx *txn.Tx[string, float64], rng *rand.Rand, i, refs int, cited map[int]struct{}) (int, error) {
	key := paperKey(i)
	n := min(refs, i)
	if err := errors.Join(
		tx.SetNodeLabel(key, labelPaper),
		tx.SetNodeProperty(key, propID, lpg.Int64Value(int64(i))),
		tx.SetNodeProperty(key, propTitle, lpg.StringValue(title(i))),
		tx.SetNodeProperty(key, propYear, lpg.Int64Value(year(i))),
		tx.SetNodeProperty(key, propRefs, lpg.Int64Value(int64(n))),
		tx.SetNodeProperty(key, propAbstract, lpg.StringValue(abstract(i))),
	); err != nil {
		return 0, err
	}
	clear(cited)
	for len(cited) < n {
		cited[rng.Intn(i)] = struct{}{}
	}
	// Citations in ascending target order, so the write order is fixed by
	// the seed and not by map iteration.
	for j := 0; j < i && len(cited) > 0; j++ {
		if _, ok := cited[j]; !ok {
			continue
		}
		delete(cited, j)
		if err := errors.Join(
			tx.AddEdge(key, paperKey(j), 1),
			tx.SetEdgeLabel(key, paperKey(j), relCites),
		); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// readStats is what the read phase measured and verified.
type readStats struct {
	papers, citations, mismatches int
	reopen, elapsed               time.Duration
	cache                         cacheCounters
}

// readBack reopens the store with a cold cache and reads cfg.reads random
// papers: each paper's properties, and each paper it cites. Every value is
// checked against the generator.
func readBack(ctx context.Context, dir string, cacheBytes int64, cfg config) (_ readStats, err error) {
	start := time.Now()
	o, err := openStore(ctx, dir, cacheBytes)
	if err != nil {
		return readStats{}, fmt.Errorf("reopen: %w", err)
	}
	defer func() { err = errors.Join(err, closeStore(ctx, o)) }()
	st := readStats{reopen: time.Since(start)}
	if out := o.PagedRecovery(); out == nil || !out.IsClean() {
		return readStats{}, fmt.Errorf("reopen: unclean recovery: %v", out)
	}

	g := o.Graph()
	comps := o.Paged().Components()
	//nolint:gosec // G404: a seeded math/rand fixes the read sample for a given -seed.
	rng := rand.New(rand.NewSource(cfg.seed ^ 0x5eed))
	p0, e0 := sampleCache(comps)
	start = time.Now()
	v, err := g.View(ctx)
	if err != nil {
		return readStats{}, fmt.Errorf("view: %w", err)
	}
	defer v.Close()
	for r := 0; r < cfg.reads; r++ {
		if r%checkEvery == 0 {
			if err := ctx.Err(); err != nil {
				return readStats{}, err
			}
		}
		i := rng.Intn(cfg.papers)
		props, err := g.NodePropertiesCtx(ctx, paperKey(i))
		if err != nil {
			return readStats{}, fmt.Errorf("properties of paper %d: %w", i, err)
		}
		st.papers++
		if !paperMatches(props, i) {
			st.mismatches++
		}
		// Every citation of i: as many as i records, each to an older
		// paper whose own properties are what the generator wrote.
		n := 0
		for cited := range v.Neighbours(ctx, paperKey(i)) {
			n++
			j, ok := paperIndex(cited)
			if !ok || j >= i || year(j) > year(i) {
				st.mismatches++
				continue
			}
			cp, err := g.NodePropertiesCtx(ctx, cited)
			if err != nil {
				return readStats{}, fmt.Errorf("properties of cited paper %d: %w", j, err)
			}
			if !paperMatches(cp, j) {
				st.mismatches++
			}
		}
		if err := v.Err(); err != nil {
			return readStats{}, fmt.Errorf("citations of paper %d: %w", i, err)
		}
		if n != min(cfg.refs, i) {
			st.mismatches++
		}
		st.citations += n
	}
	st.elapsed = time.Since(start)
	p1, e1 := sampleCache(comps)
	st.cache = delta(p0, e0, p1, e1)
	return st, nil
}

// paperMatches reports whether props are exactly what the generator wrote for
// paper i.
func paperMatches(props map[string]lpg.PropertyValue, i int) bool {
	if len(props) != 5 {
		return false
	}
	id, ok1 := props[propID].Int64()
	t, ok2 := props[propTitle].String()
	y, ok3 := props[propYear].Int64()
	refs, ok4 := props[propRefs].Int64()
	a, ok5 := props[propAbstract].String()
	return ok1 && ok2 && ok3 && ok4 && ok5 &&
		id == int64(i) && t == title(i) && y == year(i) && refs >= 0 && a == abstract(i)
}

// ─────────────────────────────────────────────────────────────────────────────
// Deterministic data: derived from the paper index alone
// ─────────────────────────────────────────────────────────────────────────────

// paperKey is the node key of paper i.
func paperKey(i int) string { return fmt.Sprintf("p%08d", i) }

// paperIndex parses a paper key back to its index.
func paperIndex(key string) (int, bool) {
	var i int
	if _, err := fmt.Sscanf(key, "p%08d", &i); err != nil {
		return 0, false
	}
	return i, true
}

// year is the publication year of paper i; it never decreases with i.
func year(i int) int64 { return int64(firstYear + i/papersPerYear) }

// title is the title of paper i.
func title(i int) string {
	return fmt.Sprintf("%s %s of %s (#%d)", adjectives[i%len(adjectives)],
		topics[(i/7)%len(topics)], objects[(i/31)%len(objects)], i)
}

// abstract is the abstract of paper i: four sentences assembled from fixed
// word lists, a few hundred bytes, so a paper's record carries the bulk of a
// real one.
func abstract(i int) string {
	return fmt.Sprintf("We study %s %s under %s. Our method improves on prior %s by %d%%. "+
		"Experiments on %d %s confirm the %s. The results generalise to %s %s.",
		adjectives[(i/3)%len(adjectives)], topics[i%len(topics)], objects[(i/5)%len(objects)],
		topics[(i/11)%len(topics)], 5+i%45, 10+i%990, objects[(i/13)%len(objects)],
		adjectives[(i/17)%len(adjectives)], adjectives[(i/19)%len(adjectives)], objects[(i/23)%len(objects)])
}

var adjectives = []string{
	"scalable", "robust", "incremental", "distributed", "approximate", "adaptive",
	"probabilistic", "concurrent", "succinct", "provable", "online", "streaming",
}

var topics = []string{
	"indexing", "graph traversal", "query optimisation", "transaction processing",
	"crash recovery", "page replacement", "join processing", "compression",
	"replication", "concurrency control", "cardinality estimation", "storage layout",
}

var objects = []string{
	"skewed workloads", "large graphs", "flash storage", "multicore servers",
	"sparse matrices", "road networks", "social networks", "citation networks",
	"time series", "knowledge bases", "web crawls", "sensor streams",
}

// ─────────────────────────────────────────────────────────────────────────────
// Telemetry helpers
// ─────────────────────────────────────────────────────────────────────────────

// diskUsage is the store directory's size: apparent file sizes and the bytes
// the file system actually allocated for them.
type diskUsage struct {
	dataApparent, dataAllocated uint64
	walAllocated                uint64
}

// storeSize measures the store's data files (pagefile.PagesDir) and the rest
// (the WAL and its control file).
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
		alloc := allocatedBytes(info)
		if rel, rerr := filepath.Rel(pages, path); rerr == nil && filepath.IsLocal(rel) {
			u.dataApparent += uint64(info.Size()) //nolint:gosec // G115: a regular file's size is never negative.
			u.dataAllocated += alloc
		} else {
			u.walAllocated += alloc
		}
		return nil
	})
	return u, err
}

// safeRatio returns a/b, or 0 when b is 0.
func safeRatio(a, b uint64) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

// humanBytes formats a byte count with a binary (KiB/MiB/GiB) suffix.
func humanBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
