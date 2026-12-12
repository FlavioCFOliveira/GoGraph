package stats_test

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// Durable planner statistics (task 3502, proving task 3443 and sprint
// DECISION 545): the persisted set is replaced by a generation swap — a
// refresh that fails or crashes before its publication leaves the previous
// complete set, one that completes leaves the new one — and it is loaded
// lazily, once, on the first EnsureLoaded, never at open. Store directories
// follow TMPDIR (the RAM drive in targeted runs).

type pOpened = store.Opened[int, float64]

func openStore(t *testing.T, dir string) *pOpened {
	t.Helper()
	o, err := store.OpenPagedCtx(context.Background(), dir, store.Options[int, float64]{Codec: txn.NewIntCodec()},
		&paged.Options{PageCacheBytes: 16 << 20, CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40, Streams: 16})
	if err != nil {
		t.Fatalf("open %s: %v", dir, err)
	}
	return o
}

func closeStore(t *testing.T, o *pOpened) {
	t.Helper()
	if err := o.CloseCtx(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// newStore returns a durable statistics store over o's persisted set.
func newStore(t *testing.T, o *pOpened) *stats.Store[lpg.PropertyValue] {
	t.Helper()
	g := o.Paged()
	acct, err := g.PlannerStatsAccount()
	if err != nil {
		t.Fatal(err)
	}
	s, err := stats.NewStore(stats.StoreConfig[lpg.PropertyValue]{Persisted: g.Components().Stats, Converter: pvConv{}, Account: acct})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// keys of the test sets: three (label, property) pairs.
var setKeys = []stats.Key{{Label: 1, Prop: 1}, {Label: 1, Prop: 2}, {Label: 2, Prop: 1}}

// makeSet returns a set whose bundles all carry labelCount gen; the first is
// dense (chained), the others sparse (inline).
func makeSet(gen int64) map[stats.Key]*stats.Stats[lpg.PropertyValue] {
	set := make(map[stats.Key]*stats.Stats[lpg.PropertyValue], len(setKeys))
	for i, k := range setKeys {
		ndv := 10
		if i == 0 {
			ndv = 3000
		}
		set[k] = makeStats(ndv, gen, false)
	}
	return set
}

// generationOf returns the common labelCount of a loaded set, failing when
// the set is not exactly setKeys or mixes generations.
func generationOf(t testing.TB, set map[stats.Key]*stats.Stats[lpg.PropertyValue]) int64 {
	t.Helper()
	gen, ok := oneGeneration(set)
	if !ok {
		t.Fatalf("loaded set is not one complete generation: %d bundles", len(set))
	}
	return gen
}

// oneGeneration returns the common labelCount of set and true when set is
// exactly setKeys, all of one generation.
func oneGeneration(set map[stats.Key]*stats.Stats[lpg.PropertyValue]) (int64, bool) {
	if len(set) != len(setKeys) {
		return 0, false
	}
	gen := set[setKeys[0]].LabelCount()
	for _, k := range setKeys {
		if s, ok := set[k]; !ok || s.LabelCount() != gen {
			return 0, false
		}
	}
	return gen, true
}

// TestStatsLazyLoad proves the load side (task 3443 DECISION 4780): a new
// Store publishes nothing until its first EnsureLoaded, which publishes the
// persisted set exactly once (a later persisted set is not re-read by it);
// a collector that already tracks a refresh is not overwritten; the set
// survives a clean restart.
func TestStatsLazyLoad(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "db")
	o := openStore(t, dir)
	writer := newStore(t, o)
	if err := writer.ReplaceStats(ctx, stats.NewCollector[lpg.PropertyValue](), makeSet(1)); err != nil {
		t.Fatal(err)
	}

	reader := newStore(t, o)
	c := stats.NewCollector[lpg.PropertyValue]()
	if _, ok := c.Lookup(1, 1); ok || c.Tracking() {
		t.Fatal("statistics published before EnsureLoaded")
	}
	if err := reader.EnsureLoaded(ctx, c); err != nil {
		t.Fatal(err)
	}
	got, ok := c.Lookup(1, 1)
	if !ok || got.LabelCount() != 1 || !bytes.Equal(encode(t, got), encode(t, makeSet(1)[setKeys[0]])) {
		t.Fatalf("loaded bundle differs from the persisted one (found %v)", ok)
	}
	if err := writer.ReplaceStats(ctx, stats.NewCollector[lpg.PropertyValue](), makeSet(2)); err != nil {
		t.Fatal(err)
	}
	if err := reader.EnsureLoaded(ctx, c); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.Lookup(1, 1); got.LabelCount() != 1 {
		t.Fatalf("second EnsureLoaded re-read the persisted set (labelCount %d)", got.LabelCount())
	}

	fresh := stats.NewCollector[lpg.PropertyValue]()
	refreshed := map[stats.Key]*stats.Stats[lpg.PropertyValue]{{Label: 9, Prop: 9}: makeStats(5, 99, false)}
	reader2 := newStore(t, o)
	reader2.Publish(fresh, refreshed)
	if err := reader2.EnsureLoaded(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if _, ok := fresh.Lookup(1, 1); ok {
		t.Fatal("EnsureLoaded overwrote a refresh already published")
	}
	closeStore(t, o)

	o = openStore(t, dir)
	defer closeStore(t, o)
	set, err := newStore(t, o).Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if gen := generationOf(t, set); gen != 2 {
		t.Fatalf("after restart: generation %d, want 2", gen)
	}
}

// bundlesOf encodes set in setKeys order as record bundles, calling hook
// after each yield returns (the previous bundle is then written).
func bundlesOf(t *testing.T, set map[stats.Key]*stats.Stats[lpg.PropertyValue], hook func(i int) error) iter.Seq2[record.StatsBundle, error] {
	return func(yield func(record.StatsBundle, error) bool) {
		for i, k := range setKeys {
			b := record.StatsBundle{Label: k.Label, Prop: k.Prop, Data: encode(t, set[k])}
			if !yield(b, nil) {
				return
			}
			if err := hook(i); err != nil {
				yield(record.StatsBundle{}, err)
				return
			}
		}
	}
}

// TestStatsReplaceAtomic proves the generation swap (DECISION 545, task 3443
// DECISION 4829): a crash image taken in the middle of a replacement — some
// bundles of the new generation written, its publication not — reopens with
// the previous complete set; a replacement that fails mid-way leaves the
// previous set current and the next one succeeds; an image taken after the
// replacement reopens with the new set.
func TestStatsReplaceAtomic(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	dir := filepath.Join(base, "db")
	o := openStore(t, dir)
	defer closeStore(t, o)
	s := newStore(t, o)
	if err := s.ReplaceStats(ctx, stats.NewCollector[lpg.PropertyValue](), makeSet(1)); err != nil {
		t.Fatal(err)
	}
	persisted := o.Paged().Components().Stats
	// Replace appends redo-only SYS records and does not force them (task
	// 3502 FINDING: a successful refresh is not durable until a later WAL
	// force), so each image is taken after an explicit WAL sync: the image
	// then holds every record appended so far, the worst case for atomicity.
	wal := o.Paged().Components().WAL
	syncedCopy := func(dst string) {
		t.Helper()
		if err := wal.Sync(); err != nil {
			t.Fatal(err)
		}
		crashCopy(t, dir, dst)
	}

	mid := filepath.Join(base, "mid")
	err := persisted.Replace(ctx, bundlesOf(t, makeSet(2), func(i int) error {
		if i == 1 { // two bundles of generation 2 written, the third not
			syncedCopy(mid)
		}
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	after := filepath.Join(base, "after")
	syncedCopy(after)

	errRefresh := errors.New("refresh failed")
	err = persisted.Replace(ctx, bundlesOf(t, makeSet(3), func(i int) error {
		if i == 1 {
			return errRefresh
		}
		return nil
	}))
	if !errors.Is(err, errRefresh) {
		t.Fatalf("failed Replace: %v", err)
	}
	if set, err := s.Load(ctx); err != nil || generationOf(t, set) != 2 {
		t.Fatalf("after a failed refresh: %v (want generation 2)", err)
	}
	if err := s.ReplaceStats(ctx, stats.NewCollector[lpg.PropertyValue](), makeSet(4)); err != nil {
		t.Fatal(err)
	}
	if set, err := s.Load(ctx); err != nil || generationOf(t, set) != 4 {
		t.Fatalf("after the next refresh: %v (want generation 4)", err)
	}

	for _, tc := range []struct {
		name string
		dir  string
		want int64
	}{
		{"crash in the middle", mid, 1},
		{"crash after the publication", after, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := openStore(t, tc.dir)
			defer closeStore(t, r)
			set, err := newStore(t, r).Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if gen := generationOf(t, set); gen != tc.want {
				t.Fatalf("generation %d, want %d", gen, tc.want)
			}
			// The recovered store accepts the next replacement.
			if err := newStore(t, r).ReplaceStats(ctx, stats.NewCollector[lpg.PropertyValue](), makeSet(5)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestStatsConcurrentLoadReplace runs loaders against a replacer: every
// load returns one complete generation (never a mix), or ErrStatsBusy when
// replacements superseded each of its attempts; generations seen by one
// loader never go backwards. Run under -race.
func TestStatsConcurrentLoadReplace(t *testing.T) {
	ctx := context.Background()
	o := openStore(t, filepath.Join(t.TempDir(), "db"))
	defer closeStore(t, o)
	s := newStore(t, o)
	if err := s.ReplaceStats(ctx, stats.NewCollector[lpg.PropertyValue](), makeSet(1)); err != nil {
		t.Fatal(err)
	}
	const replacements = 12
	var wg sync.WaitGroup
	done := make(chan struct{})
	wg.Go(func() {
		defer close(done)
		for gen := int64(2); gen <= replacements; gen++ {
			if err := s.ReplaceStats(ctx, stats.NewCollector[lpg.PropertyValue](), makeSet(gen)); err != nil {
				t.Error(err)
				return
			}
		}
	})
	for range 4 {
		wg.Go(func() {
			r := newStore(t, o)
			last := int64(0)
			for {
				set, err := r.Load(ctx)
				switch {
				case errors.Is(err, stats.ErrStatsBusy):
				case err != nil:
					t.Error(err)
					return
				default:
					gen, ok := oneGeneration(set)
					if !ok {
						t.Errorf("load returned a mixed or partial set of %d bundles", len(set))
						return
					}
					if gen < last {
						t.Errorf("generation went back from %d to %d", last, gen)
						return
					}
					last = gen
				}
				select {
				case <-done:
					return
				default:
				}
			}
		})
	}
	wg.Wait()
	set, err := s.Load(ctx)
	if err != nil || generationOf(t, set) != replacements {
		t.Fatalf("final load: %v", err)
	}
}

// crashCopy copies the open, quiescent store directory src to dst as a
// kill -9 image (store/recovery's crash model): the data files under pages/
// first, then the WAL and control files.
func crashCopy(t *testing.T, src, dst string) {
	t.Helper()
	var data, rest []string
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if strings.HasPrefix(rel, pagefile.PagesDir+string(filepath.Separator)) {
			data = append(data, rel)
		} else {
			rest = append(rest, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range append(data, rest...) {
		b, err := os.ReadFile(filepath.Join(src, rel)) //nolint:gosec // G304: a file of the test's own t.TempDir store
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dst, rel)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, rel), b, 0o600); err != nil { //nolint:gosec // G703: rel is relative to the test's own t.TempDir store
			t.Fatal(err)
		}
	}
}
