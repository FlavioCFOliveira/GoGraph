package portalbase

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// Property names registered by Register.
const (
	// PropCache is the download cache of the real snapshot, outside the
	// repository.
	PropCache = "portalbase.cache"
	// PropYears selects the years of the real snapshot that scales small and
	// large read: "" (the default) is the scale's own selection (small: 2012,
	// large: every year); otherwise a comma-separated list of years
	// 2012–2026, for example "2025" or "2012,2013". The registry is always
	// read. Only the full selection has external volumes to verify against.
	// Scale tiny ignores it: the synthetic sample has its own years.
	PropYears = "portalbase.years"
	// PropDecoders is the number of goroutines that decode the source files
	// (xlsx side and JSON records) ahead of the normaliser in
	// PortalBaseParse and PortalBaseIngest; with a value above 0,
	// PortalBaseIngest also writes the graph on its own goroutine. 0 runs
	// the whole load on one goroutine. The value never changes what is
	// loaded: emissions, counts and digest are those of the sequential load.
	PropDecoders = "portalbase.decoders"
	// PropPageCache is the page-cache arena, in bytes, of the store
	// PortalBaseOpen opens (store.Options.PageCacheBytes): 0 (the default)
	// selects the store-sized default of store.Options.PageCacheBytes
	// (1.2 × the data files, at least 64 MiB, at most half the host
	// memory); otherwise at least paged.MinPageCacheBytes, rounded down to
	// whole pages by the engine. The memory budget stays 0 (tracked, never
	// refused), so no budget ceiling applies.
	PropPageCache = "portalbase.pagecache"
	// DefaultCache is PropCache's default.
	DefaultCache = "/Volumes/DataAUX/datasets/portalbase/raw"
)

// Ingestion paths of PortalBaseIngest.
const (
	PathBulk = "bulk"
	PathTxn  = "txn"
)

// Sentinel errors.
var (
	// ErrNoState is returned by a task whose preceding task has not run:
	// PortalBaseParse and PortalBaseIngest need PortalBaseFetch, PortalBaseOpen
	// needs PortalBaseIngest, PortalBaseSchema needs PortalBaseOpen.
	ErrNoState = errors.New("portalbase: preceding task has not run")
	// ErrMismatch is wrapped by every failed verification: volumes that differ
	// from the expected ones, or a store that does not hold what was ingested.
	ErrMismatch = errors.New("portalbase: verification failed")
)

// Notice is the header annotation of every run that builds a store.
const Notice = "RAM-drive medium: figures measure the code path; no production durability or fsync conclusion may be drawn"

// smallYear is the year scale small loads: the smallest of the snapshot.
const smallYear = 2012

// Store is the run state of the family: the dataset located by
// PortalBaseFetch, the store built by PortalBaseIngest, and the opened store
// and Cypher engine of PortalBaseOpen, which later query tasks read.
//
// Concurrency: the task methods that change it (the family's tasks are all
// Serial) take the mutex; Engine, Graph and Expected are safe for concurrent
// use once PortalBaseOpen has run, and the engine itself is safe for
// concurrent queries.
type Store struct {
	mu       sync.Mutex
	scale    string
	ds       Dataset
	expected *Volumes // nil: no external expectation (scale small)
	privDir  string   // generated synthetic data, under data.dir
	dir      string   // store directory
	ingested *LoadResult
	opened   *store.Opened[string, float64]
	engine   *cypher.Engine
}

// Engine returns the Cypher engine over the opened store, or nil before
// PortalBaseOpen.
func (s *Store) Engine() *cypher.Engine {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.engine
}

// Graph returns the opened graph, or nil before PortalBaseOpen.
func (s *Store) Graph() *lpg.Graph[string, float64] {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opened == nil {
		return nil
	}
	return s.opened.Graph()
}

// Scale returns the scale the dataset was located for.
func (s *Store) Scale() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scale
}

// Expected returns the expected volumes of the dataset, or false when the
// scale has no external expectation.
func (s *Store) Expected() (Volumes, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.expected == nil {
		return Volumes{}, false
	}
	return *s.expected, true
}

func (s *Store) closeOpened() error {
	if s.opened == nil {
		return nil
	}
	err := s.opened.Close()
	s.opened, s.engine = nil, nil
	return err
}

// Close closes the opened store; the files stay until Erase.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeOpened()
}

// Erase removes the store directory and the generated synthetic data.
func (s *Store) Erase() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, d := range []string{s.dir, s.privDir} {
		if d != "" {
			errs = append(errs, os.RemoveAll(d))
		}
	}
	s.dir, s.privDir = "", ""
	return errors.Join(errs...)
}

// Keys holds the family's state keys: the store state, and the question state
// PortalBaseQuestions builds over it (#3300).
//
// Keys is immutable and safe for concurrent use.
type Keys struct {
	Store     perf.StateKey[*Store]
	Questions perf.StateKey[*questionState]
}

// NewKeys returns fresh keys.
func NewKeys() Keys {
	return Keys{Store: perf.NewStateKey[*Store]("PortalBaseStore"), Questions: perf.NewStateKey[*questionState]("PortalBaseQuestions")}
}

// StoreOf returns the run's Store, or ErrNoState.
func (k Keys) StoreOf(rc *perf.RunContext) (*Store, error) {
	s, ok := k.Store.Get(rc)
	if !ok {
		return nil, fmt.Errorf("%w: run PortalBaseFetch first", ErrNoState)
	}
	return s, nil
}

// Register declares the family's properties and task types with fresh keys.
func Register(reg *perf.Registry) error { return RegisterWith(reg, NewKeys()) }

// RegisterWith declares the family's properties and task types with k.
func RegisterWith(reg *perf.Registry, k Keys) error {
	f := &family{k: k}
	types := f.types()
	errs := make([]error, 0, 4+len(types))
	errs = append(errs,
		reg.RegisterProperty(perf.ParamSpec{Name: PropCache, Kind: perf.KindString, Default: DefaultCache, NoSweep: true,
			RequiresTask: "PortalBaseFetch", Doc: "download cache of the real Portal BASE snapshot (outside the repository)"}),
		reg.RegisterProperty(perf.ParamSpec{Name: PropYears, Kind: perf.KindString, NoSweep: true,
			RequiresTask: "PortalBaseFetch", Check: func(s string) error { _, err := parseYears(s); return err },
			Doc: "years of the real snapshot to load: empty for the scale's selection, or a comma-separated list such as 2025"}),
		reg.RegisterProperty(perf.ParamSpec{Name: PropDecoders, Kind: perf.KindInt, Default: strconv.Itoa(DefaultDecoders), NoSweep: true,
			RequiresTask: "PortalBaseFetch", Check: checkDecoders,
			Doc: "goroutines decoding the source files ahead of the normaliser, plus one graph writer (0: the sequential load)"}),
		reg.RegisterProperty(perf.ParamSpec{Name: PropPageCache, Kind: perf.KindInt, Default: "0", NoSweep: true,
			RequiresTask: "PortalBaseOpen", Check: checkPageCache,
			Doc: "page-cache bytes of the store PortalBaseOpen opens (0: the store-sized default of store.Options.PageCacheBytes)"}))
	for _, tt := range types {
		errs = append(errs, reg.Register(tt))
	}
	return errors.Join(errs...)
}

type family struct{ k Keys }

// task adapts closures to perf.Task and perf.Verifier.
type task struct {
	setup  func(context.Context, *perf.RunContext) error
	do     func(context.Context, *perf.RunContext) (perf.Result, error)
	verify func(context.Context, *perf.RunContext, perf.Result) (uint64, error)
}

var _ perf.Verifier = (*task)(nil)

func (t *task) Setup(ctx context.Context, rc *perf.RunContext) error {
	if t.setup == nil {
		return nil
	}
	return t.setup(ctx, rc)
}

func (t *task) Do(ctx context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
	return t.do(ctx, rc)
}

func (t *task) Verify(ctx context.Context, rc *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
	if t.verify == nil {
		return res.Digest, nil
	}
	return t.verify(ctx, rc, res)
}

func (t *task) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }

// Packages exercised by the task types.
var (
	fetchPackages  = []string{"bench/perf/tasks/portalbase"}
	ingestPackages = []string{"store/bulk", "store", "store/txn", "store/checkpoint", "graph/lpg/paged"}
	openPackages   = []string{"store", "store/recovery", "graph/lpg/paged", "cypher"}
	schemaPackages = []string{"cypher", "cypher/exec", "graph/index", "graph/index/relprop"}
)

func (f *family) types() []*perf.TaskType {
	return append([]*perf.TaskType{
		{Name: "PortalBaseFetch", Unit: "byte", Serial: true, Fixture: true, Packages: fetchPackages, New: f.newFetch},
		{Name: "PortalBaseParse", Unit: "record", Serial: true, Packages: fetchPackages, New: f.newParse},
		{Name: "PortalBaseIngest", Unit: "element", Serial: true, Fixture: true, Packages: ingestPackages,
			Params: []perf.ParamSpec{
				{Name: "path", Kind: perf.KindString, Default: PathBulk, Doc: "ingestion path: bulk (store/bulk paged build) or txn (batched durable transactions)"},
				{Name: "batch", Kind: perf.KindInt, Default: "200000", Doc: "operations per transaction of the txn path"},
			},
			Check: func(p perf.Params) error {
				path, err := p.Str("path")
				if err != nil {
					return err
				}
				if path != PathBulk && path != PathTxn {
					return fmt.Errorf("%w: path %q is not %s or %s", perf.ErrInvalidValue, path, PathBulk, PathTxn)
				}
				b, err := p.Int("batch")
				if err != nil {
					return err
				}
				if b < 1 || b > txn.DefaultMaxTxnOps {
					return fmt.Errorf("%w: batch %d outside 1..%d", perf.ErrInvalidValue, b, txn.DefaultMaxTxnOps)
				}
				return nil
			},
			New: f.newIngest},
		{Name: "PortalBaseOpen", Unit: "element", Serial: true, Fixture: true, Packages: openPackages, New: f.newOpen},
		{Name: "PortalBaseSchema", Unit: "object", Serial: true, Packages: schemaPackages, New: f.newSchema},
	}, f.questionTypes()...)
}

// ---- PortalBaseFetch ---------------------------------------------------------

// newFetch locates the dataset of the run's scale. Scale tiny generates the
// synthetic sample under data.dir (no network); small and large make the
// cache hold the manifest files of their years (verifying, downloading the
// missing or corrupted ones). The count is the bytes generated or verified.
func (f *family) newFetch(perf.Params) (perf.Task, error) {
	var (
		scale, cache, dataDir string
		seed                  uint64
		files                 []FileEntry
		years                 []int
	)
	t := &task{}
	t.setup = func(_ context.Context, rc *perf.RunContext) error {
		var err error
		if scale, err = rc.PropStr(perf.PropScale); err != nil {
			return err
		}
		if cache, err = rc.PropStr(PropCache); err != nil {
			return err
		}
		if dataDir, err = rc.PropStr(fixture.PropDataDir); err != nil {
			return err
		}
		switch scale {
		case perf.ScaleTiny:
			if dataDir == "" {
				return fixture.ErrNoDataDir
			}
			seed, err = rc.Seed()
			return err
		case perf.ScaleSmall, perf.ScaleLarge:
			sel, err := rc.PropStr(PropYears)
			if err != nil {
				return err
			}
			if years, err = parseYears(sel); err != nil {
				return err
			}
			if years == nil {
				years = []int{smallYear}
				if scale == perf.ScaleLarge {
					years = allYears()
				}
			}
			files, err = manifestFiles(years)
			return err
		default:
			return fmt.Errorf("%w: scale %q", perf.ErrInvalidValue, scale)
		}
	}
	t.do = func(ctx context.Context, rc *perf.RunContext) (perf.Result, error) {
		st, err := f.state(rc)
		if err != nil {
			return perf.Result{}, err
		}
		st.mu.Lock()
		defer st.mu.Unlock()
		if err := st.closeOpened(); err != nil {
			return perf.Result{}, err
		}
		if scale == perf.ScaleTiny {
			if st.privDir == "" {
				if err := os.MkdirAll(fixture.ProcDir(dataDir), 0o750); err != nil {
					return perf.Result{}, err
				}
				if st.privDir, err = os.MkdirTemp(fixture.ProcDir(dataDir), "portalbase-synth-"); err != nil {
					return perf.Result{}, err
				}
			}
			truth, err := GenerateSynthetic(st.privDir, DefaultSyntheticSpec(seed))
			if err != nil {
				return perf.Result{}, err
			}
			n, err := dirBytes(st.privDir)
			if err != nil {
				return perf.Result{}, err
			}
			st.scale, st.ds, st.expected = scale, truth.Dataset, &truth.Volumes
			return perf.Result{Count: n, Digest: datasetDigest(truth.Dataset)}, nil
		}
		fs, err := Fetch(ctx, http.DefaultClient, cache, files)
		if err != nil {
			return perf.Result{}, err
		}
		ds := Dataset{Dir: cache, Rows: make(map[string]int64, len(files))}
		for _, e := range files {
			ds.Rows[e.Name] = e.Rows
		}
		ds.Years = years
		st.expected = nil
		if slices.Equal(years, allYears()) {
			v := DocVolumes()
			st.expected = &v
		}
		st.scale, st.ds = scale, ds
		if err := rc.Annotate("portalbase/fetch", fs); err != nil {
			return perf.Result{}, err
		}
		return perf.Result{Count: fs.Bytes, Digest: datasetDigest(ds)}, nil
	}
	return t, nil
}

func allYears() []int {
	out := make([]int, 0, 15)
	for y := 2012; y <= 2026; y++ {
		out = append(out, y)
	}
	return out
}

// parseYears parses a PropYears value: nil for "", else the sorted distinct
// years.
func parseYears(s string) ([]int, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []int
	for _, f := range strings.Split(s, ",") {
		y, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil || y < 2012 || y > 2026 {
			return nil, fmt.Errorf("%w: %s: %q is not a year 2012–2026", perf.ErrInvalidValue, PropYears, f)
		}
		if !slices.Contains(out, y) {
			out = append(out, y)
		}
	}
	slices.Sort(out)
	return out, nil
}

// manifestFiles returns the manifest entries of the years' files and the
// registry.
func manifestFiles(years []int) ([]FileEntry, error) {
	m, err := PinnedManifest()
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, n := range (Dataset{Years: years}).Files() {
		want[n] = true
	}
	var out []FileEntry
	for _, e := range m.Files {
		if want[e.Name] {
			out = append(out, e)
		}
	}
	if len(out) != len(want) {
		return nil, fmt.Errorf("%w: the manifest lacks files of years %v", ErrManifest, years)
	}
	return out, nil
}

// datasetDigest identifies a dataset by its files and record counts.
func datasetDigest(ds Dataset) uint64 {
	d := newDigest()
	for _, n := range ds.Files() {
		d.str(n)
		d.u64(uint64(ds.Rows[n])) //nolint:gosec // G115: a count
	}
	return uint64(d)
}

func dirBytes(dir string) (int64, error) {
	var n int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		n += fi.Size()
		return nil
	})
	return n, err
}

// state returns the run's Store, creating it on first use.
func (f *family) state(rc *perf.RunContext) (*Store, error) {
	if s, ok := f.k.Store.Get(rc); ok {
		return s, nil
	}
	s := &Store{}
	if err := f.k.Store.Put(rc, s); err != nil {
		return nil, err
	}
	return s, nil
}

// located returns the Store after PortalBaseFetch, or ErrNoState.
func (f *family) located(rc *perf.RunContext) (*Store, error) {
	s, err := f.k.StoreOf(rc)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ds.Dir == "" {
		return nil, fmt.Errorf("%w: run PortalBaseFetch first", ErrNoState)
	}
	return s, nil
}

// checkVolumes compares got with want, naming every differing label and type.
func checkVolumes(what string, got, want Volumes) error {
	var diffs []string
	for _, l := range slices.Sorted(maps.Keys(union(got.Nodes, want.Nodes))) {
		if got.Nodes[l] != want.Nodes[l] {
			diffs = append(diffs, fmt.Sprintf("%s nodes %d, want %d", l, got.Nodes[l], want.Nodes[l]))
		}
	}
	for _, r := range slices.Sorted(maps.Keys(union(got.Rels, want.Rels))) {
		if got.Rels[r] != want.Rels[r] {
			diffs = append(diffs, fmt.Sprintf("%s relationships %d, want %d", r, got.Rels[r], want.Rels[r]))
		}
	}
	if len(diffs) > 0 {
		return fmt.Errorf("%w: %s: %s", ErrMismatch, what, strings.Join(diffs, "; "))
	}
	return nil
}

func union(a, b map[string]int64) map[string]int64 {
	out := maps.Clone(a)
	for k := range b {
		out[k] += 0
	}
	return out
}

// ---- PortalBaseParse ---------------------------------------------------------

// newParse measures the source reading and the normalisation alone: every
// record of every file is decoded, normalised and mapped to the model, and
// the result is counted and digested but not written. Count: source records.
func (f *family) newParse(perf.Params) (perf.Task, error) {
	var (
		st       *Store
		ds       Dataset
		res      LoadResult
		decoders int
	)
	t := &task{}
	t.setup = func(_ context.Context, rc *perf.RunContext) error {
		var err error
		if st, err = f.located(rc); err != nil {
			return err
		}
		if decoders, err = propDecoders(rc); err != nil {
			return err
		}
		st.mu.Lock()
		ds = st.ds
		st.mu.Unlock()
		return nil
	}
	t.do = func(ctx context.Context, _ *perf.RunContext) (perf.Result, error) {
		var err error
		if res, err = load(ctx, ds, discardSink{}, decoders); err != nil {
			return perf.Result{}, err
		}
		return perf.Result{Count: res.Records, Digest: res.Digest}, nil
	}
	t.verify = func(_ context.Context, rc *perf.RunContext, r perf.Result) (uint64, error) {
		if want, ok := st.Expected(); ok {
			if err := checkVolumes("parse", res.Volumes, want); err != nil {
				return 0, err
			}
		}
		return r.Digest, rc.Annotate("portalbase/fidelity", res.Fidelity)
	}
	return t, nil
}

// ---- PortalBaseIngest --------------------------------------------------------

// newIngest builds the graph into a new durable store under data.dir.
//
// Path bulk collects the load as records and builds the paged store with the
// paged bulk builder (fixture.Publish, store/bulk.Build), which leaves the
// store either absent or complete. Path txn opens an empty paged store and
// commits the load in durable transactions of batch operations, then runs a
// checkpoint so the store opens with an empty redo tail, as the bulk store
// does. Either way the store directory is private to the run
// and is published to later tasks only when Do succeeds; a failed ingestion
// removes it, so no partial graph is ever visible. Count: nodes plus
// relationships.
func (f *family) newIngest(p perf.Params) (perf.Task, error) {
	path, err := p.Str("path")
	if err != nil {
		return nil, err
	}
	batch, err := p.Int("batch")
	if err != nil {
		return nil, err
	}
	var (
		st       *Store
		ds       Dataset
		dataDir  string
		dir      string
		res      LoadResult
		decoders int
	)
	t := &task{}
	t.setup = func(_ context.Context, rc *perf.RunContext) error {
		var err error
		if st, err = f.located(rc); err != nil {
			return err
		}
		if dataDir, err = rc.PropStr(fixture.PropDataDir); err != nil {
			return err
		}
		if dataDir == "" {
			return fixture.ErrNoDataDir
		}
		if decoders, err = propDecoders(rc); err != nil {
			return err
		}
		st.mu.Lock()
		defer st.mu.Unlock()
		ds = st.ds
		// A new ingestion replaces the previous store.
		if err := st.closeOpened(); err != nil {
			return err
		}
		if st.dir != "" {
			if err := os.RemoveAll(st.dir); err != nil {
				return err
			}
			st.dir, st.ingested = "", nil
		}
		if err := os.MkdirAll(fixture.ProcDir(dataDir), 0o750); err != nil {
			return err
		}
		parent, err := os.MkdirTemp(fixture.ProcDir(dataDir), "portalbase-store-")
		if err != nil {
			return err
		}
		dir = filepath.Join(parent, "store")
		return rc.Annotate("durability/medium", Notice)
	}
	t.do = func(ctx context.Context, _ *perf.RunContext) (perf.Result, error) {
		var err error
		if path == PathBulk {
			res, err = ingestBulk(ctx, ds, dir, decoders)
		} else {
			res, err = ingestTxn(ctx, ds, dir, int(batch), decoders)
		}
		if err != nil {
			return perf.Result{}, errors.Join(err, os.RemoveAll(filepath.Dir(dir)))
		}
		st.mu.Lock()
		st.dir, st.ingested = filepath.Dir(dir), &res
		st.mu.Unlock()
		return perf.Result{Count: res.Volumes.TotalNodes() + res.Volumes.TotalRels(), Digest: res.Digest}, nil
	}
	t.verify = func(_ context.Context, rc *perf.RunContext, r perf.Result) (uint64, error) {
		if want, ok := st.Expected(); ok {
			if err := checkVolumes("ingest", res.Volumes, want); err != nil {
				return 0, err
			}
		}
		size, err := dirBytes(dir)
		if err != nil {
			return 0, err
		}
		return r.Digest, errors.Join(rc.Annotate("portalbase/fidelity", res.Fidelity),
			rc.Annotate("portalbase/store_bytes/"+path, size),
			rc.Annotate("portalbase/volumes", res.Volumes))
	}
	return t, nil
}

// checkPageCache accepts a PropPageCache value: 0, or at least
// paged.MinPageCacheBytes.
func checkPageCache(text string) error {
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return fmt.Errorf("%w: %s: %q is not an integer", perf.ErrInvalidValue, PropPageCache, text)
	}
	if n != 0 && n < paged.MinPageCacheBytes {
		return fmt.Errorf("%w: %s: %d bytes; 0 (the engine default) or at least %d", perf.ErrInvalidValue, PropPageCache, n, paged.MinPageCacheBytes)
	}
	return nil
}

// propDecoders reads PropDecoders.
func propDecoders(rc *perf.RunContext) (int, error) {
	n, err := rc.PropInt(PropDecoders)
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// ingestBulk loads ds into records with the given number of decoders (see
// load) and builds the paged store at dir from them (fixture.Publish).
func ingestBulk(ctx context.Context, ds Dataset, dir string, decoders int) (LoadResult, error) {
	s := newBulkSink(expectNodes(ds))
	res, err := load(ctx, ds, s, decoders)
	if err != nil {
		return LoadResult{}, err
	}
	// The sink merges a repeated node key; the model never repeats one.
	if n := res.Volumes.TotalNodes(); int64(len(s.nodes)) != n {
		return LoadResult{}, fmt.Errorf("%w: %d nodes emitted, %d distinct node keys", ErrMismatch, n, len(s.nodes))
	}
	if err := fixture.Publish(ctx, dir, s.nodes, s.edges); err != nil {
		return LoadResult{}, err
	}
	return res, nil
}

// expectNodes is the node-count hint of the bulk builder.
func expectNodes(ds Dataset) int {
	if slices.Equal(ds.Years, allYears()) {
		return int(DocVolumes().TotalNodes())
	}
	return 1 << 16
}

// ingestTxn loads ds with the given number of decoders (see load) through
// durable transactions of batch operations into a new paged store at dir,
// then checkpoints and closes it.
func ingestTxn(ctx context.Context, ds Dataset, dir string, batch, decoders int) (LoadResult, error) {
	o, err := store.OpenPagedCtx(ctx, dir, fixture.StoreOptions(nil), nil)
	if err != nil {
		return LoadResult{}, err
	}
	s, err := newTxnSink(ctx, o.Store(), batch)
	if err != nil {
		return LoadResult{}, errors.Join(err, o.Close())
	}
	res, err := load(ctx, ds, s, decoders)
	if err == nil {
		err = s.commit(false)
	}
	if err != nil {
		s.rollback()
		return LoadResult{}, errors.Join(err, o.Close())
	}
	if err := o.Paged().Components().Checkpoint.RunOnce(ctx); err != nil {
		return LoadResult{}, errors.Join(err, o.Close())
	}
	return res, o.Close()
}

// ---- PortalBaseOpen ----------------------------------------------------------

// newOpen opens the ingested paged store (recovery of its WAL tail) and builds the
// Cypher engine over it; the state then serves queries. Count: nodes plus
// relationships loaded. Verify counts every label and relationship type through
// Cypher and requires exactly the ingested volumes.
func (f *family) newOpen(perf.Params) (perf.Task, error) {
	var (
		st    *Store
		dir   string
		res   LoadResult
		cache int64
	)
	t := &task{}
	t.setup = func(_ context.Context, rc *perf.RunContext) error {
		var err error
		if st, err = f.located(rc); err != nil {
			return err
		}
		if cache, err = rc.PropInt(PropPageCache); err != nil {
			return err
		}
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.ingested == nil {
			return fmt.Errorf("%w: run PortalBaseIngest first", ErrNoState)
		}
		dir, res = filepath.Join(st.dir, "store"), *st.ingested
		return st.closeOpened()
	}
	t.do = func(ctx context.Context, _ *perf.RunContext) (perf.Result, error) {
		opts := fixture.StoreOptions(nil)
		opts.PageCacheBytes = cache
		o, err := store.OpenCtx(ctx, dir, opts)
		if err != nil {
			return perf.Result{}, err
		}
		e := cypher.NewEngineWithOpened(o)
		st.mu.Lock()
		st.opened, st.engine = o, e
		st.mu.Unlock()
		return perf.Result{Count: res.Volumes.TotalNodes() + res.Volumes.TotalRels(), Digest: res.Digest}, nil
	}
	t.verify = func(ctx context.Context, rc *perf.RunContext, r perf.Result) (uint64, error) {
		start := time.Now()
		got, err := graphVolumes(ctx, st.Engine())
		if err != nil {
			return 0, err
		}
		if err := checkVolumes("opened store", got, res.Volumes); err != nil {
			return 0, err
		}
		return r.Digest, rc.Annotate("portalbase/verify_count_seconds", time.Since(start).Seconds())
	}
	return t, nil
}

// graphVolumes counts every label and relationship type of the model through
// Cypher.
func graphVolumes(ctx context.Context, e *cypher.Engine) (Volumes, error) {
	v := newVolumes()
	for _, l := range Labels() {
		n, err := scalarInt(ctx, e, "MATCH (n:`"+l+"`) RETURN count(n)")
		if err != nil {
			return Volumes{}, err
		}
		if n != 0 {
			v.Nodes[l] = n
		}
	}
	for _, r := range RelTypes() {
		n, err := scalarInt(ctx, e, "MATCH ()-[r:`"+r+"`]->() RETURN count(r)")
		if err != nil {
			return Volumes{}, err
		}
		if n != 0 {
			v.Rels[r] = n
		}
	}
	return v, nil
}

func scalarInt(ctx context.Context, e *cypher.Engine, text string) (int64, error) {
	res, err := e.Run(ctx, text, nil)
	if err != nil {
		return 0, fmt.Errorf("portalbase: %s: %w", text, err)
	}
	var v int64
	if res.Next() {
		x, ok := res.ValueAt(0).(expr.IntegerValue)
		if !ok {
			err = fmt.Errorf("portalbase: %s returned %v", text, res.ValueAt(0))
		}
		v = int64(x)
	} else {
		err = fmt.Errorf("portalbase: %s returned no row", text)
	}
	return v, errors.Join(err, res.Err(), res.Close())
}

// ---- PortalBaseSchema --------------------------------------------------------

// SchemaStatements returns the DDL of docs/benchmarks/portalbase-dataset.md
// § 5.4, in order: a UNIQUE constraint on the key of every label (each
// backed by an index), the NOT NULL constraints, the btree and hash node
// indexes, and the relationship-property index on CLASSIFIED_AS.value.
func SchemaStatements() []string {
	var out []string
	labels := Labels()
	sort.Strings(labels)
	for _, l := range labels {
		out = append(out, fmt.Sprintf("CREATE CONSTRAINT pb_%s_key FOR (n:%s) REQUIRE n.%s IS UNIQUE", strings.ToLower(l), l, keyProps[l]))
	}
	for _, c := range [][2]string{{LContract, "publicationDate"}, {LContract, "price"}, {LContract, "year"},
		{LAnnouncement, "publicationDate"}, {LModification, "publicationDate"}} {
		out = append(out, fmt.Sprintf("CREATE CONSTRAINT pb_%s_%s_nn FOR (n:%s) REQUIRE n.%s IS NOT NULL", strings.ToLower(c[0]), strings.ToLower(c[1]), c[0], c[1]))
	}
	for _, c := range [][2]string{{LContract, "signingDate"}, {LContract, "publicationDate"}, {LContract, "price"}, {LContract, "year"},
		{LAnnouncement, "publicationDate"}, {LModification, "date"}, {LCPV, "level"}, {LNutsRegion, "level"}} {
		out = append(out, fmt.Sprintf("CREATE INDEX pb_%s_%s FOR (n:%s) ON (n.%s) OPTIONS {indexType: 'btree'}", strings.ToLower(c[0]), strings.ToLower(c[1]), c[0], c[1]))
	}
	for _, c := range [][2]string{{LEntity, "nif"}, {LEntity, "name"}} {
		out = append(out, fmt.Sprintf("CREATE INDEX pb_%s_%s FOR (n:%s) ON (n.%s) OPTIONS {indexType: 'hash'}", strings.ToLower(c[0]), strings.ToLower(c[1]), c[0], c[1]))
	}
	return append(out, "CREATE INDEX pb_classified_as_value FOR ()-[r:CLASSIFIED_AS]-() ON (r.value) OPTIONS {indexType: 'btree'}")
}

// newSchema creates every constraint and index of the model on the opened
// store through Cypher DDL: each statement validates or backfills over the
// whole graph. Count: schema objects created. Verify reads them back with
// SHOW CONSTRAINTS and SHOW INDEXES.
func (f *family) newSchema(perf.Params) (perf.Task, error) {
	stmts := SchemaStatements()
	var e *cypher.Engine
	t := &task{}
	t.setup = func(_ context.Context, rc *perf.RunContext) error {
		st, err := f.located(rc)
		if err != nil {
			return err
		}
		if e = st.Engine(); e == nil {
			return fmt.Errorf("%w: run PortalBaseOpen first", ErrNoState)
		}
		return nil
	}
	t.do = func(ctx context.Context, _ *perf.RunContext) (perf.Result, error) {
		d := newDigest()
		for _, s := range stmts {
			res, err := e.Run(ctx, s, nil)
			if err != nil {
				return perf.Result{}, fmt.Errorf("portalbase: %s: %w", s, err)
			}
			if err := errors.Join(res.Err(), res.Close()); err != nil {
				return perf.Result{}, fmt.Errorf("portalbase: %s: %w", s, err)
			}
			d.str(s)
		}
		return perf.Result{Count: int64(len(stmts)), Digest: uint64(d)}, nil
	}
	t.verify = func(ctx context.Context, _ *perf.RunContext, r perf.Result) (uint64, error) {
		names, err := schemaNames(ctx, e)
		if err != nil {
			return 0, err
		}
		var missing []string
		for _, s := range stmts {
			name := strings.Fields(s)[2]
			if !names[name] {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			return 0, fmt.Errorf("%w: schema objects not reported by SHOW: %s", ErrMismatch, strings.Join(missing, ", "))
		}
		return r.Digest, nil
	}
	return t, nil
}

// schemaNames returns the names SHOW CONSTRAINTS and SHOW INDEXES report.
func schemaNames(ctx context.Context, e *cypher.Engine) (map[string]bool, error) {
	out := map[string]bool{}
	for _, q := range []string{"SHOW CONSTRAINTS", "SHOW INDEXES"} {
		res, err := e.Run(ctx, q, nil)
		if err != nil {
			return nil, err
		}
		col := slices.Index(res.Columns(), "name")
		for res.Next() {
			if col >= 0 {
				if s, ok := res.ValueAt(col).(expr.StringValue); ok {
					out[string(s)] = true
				}
			}
		}
		if err := errors.Join(res.Err(), res.Close()); err != nil {
			return nil, err
		}
		if col < 0 {
			return nil, fmt.Errorf("portalbase: %s has no name column", q)
		}
	}
	return out, nil
}
