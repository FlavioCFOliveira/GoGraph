// Package fixture builds the deterministic graphs benchmarks run against and
// proves, by fingerprint, which data each run measured.
//
// Responsibility: generate a graph from (generator, parameters, seed), keep a
// pristine copy of a durable fixture under the data directory, hand each
// process a private copy, and compute the fingerprint of its logical content
// and physical files. It does not run tasks (bench/perf) or produce workload
// inputs (bench/perf/feed).
//
// Physical layout is a controlled variable (Lucene §11 #21, IndexRearranger,
// LUCENE-9694): runs compared for speed must read identical data in an
// identical layout. A store fixture is built once into
// <data.dir>/fixtures/<key>, published with one atomic rename; every process
// copies it into <data.dir>/proc/<pid>/ before opening it, hashing every file
// while copying and refusing a copy whose files differ from the recorded
// fingerprint; Fixture.Verify then refuses a graph whose logical content
// differs. A benchmark opens a fixture in its measured Do (OpenRun) and
// verifies it in its unmeasured Verify (VerifyRun), so a fixture row times
// the build and open only; on a first build the logical fingerprint is
// computed then too and recorded with the pristine fixture. Nothing is written outside data.dir; the data
// directory belongs on the RAM drive (CLAUDE.md, Tests and validation).
//
// Concurrency: Build, Open and OpenUnverified are safe for concurrent use,
// also across processes sharing one data directory. A Fixture is safe for
// concurrent reads of its graph (lpg.Graph's own contract); Verify, Close and
// Erase must not run concurrently with any other use of it.
package fixture

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/bits"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulkimport"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Sentinel errors.
var (
	// ErrNoDataDir is returned for a store fixture without a data directory.
	ErrNoDataDir = errors.New("fixture: data.dir is not set")
	// ErrMismatch is returned when a copy or a reopened graph does not match
	// the recorded fingerprint.
	ErrMismatch = errors.New("fixture: fingerprint mismatch")
	// ErrSpec is wrapped by every error about an invalid Spec.
	ErrSpec = errors.New("fixture: invalid spec")
)

// Generator names.
const (
	GenErdosRenyi     = "erdos-renyi"
	GenBarabasiAlbert = "barabasi-albert"
	GenRMAT           = "rmat"
	GenLDBC           = "ldbc"
	// GenLDBCSNB is GenLDBC extended with the LDBC SNB entities the
	// Interactive complex reads traverse (snb.go).
	GenLDBCSNB = "ldbc-snb"
)

// Target is where a fixture lives. It is a plain value, safe for concurrent
// use.
type Target uint8

// Targets.
const (
	// Memory builds an in-memory *lpg.Graph[string, float64]; nothing is
	// written to disk.
	Memory Target = iota + 1
	// Store builds a durable store directory under data.dir and opens a
	// private copy with store.OpenCtx.
	Store
)

// Spec names a fixture: generator, size, seed and target.
//
// Nodes is the node count (Person count for ldbc and ldbc-snb; a power of two
// for rmat); Degree is the average out-degree (edges per node for erdos-renyi
// and rmat, m0 for barabasi-albert, KNOWS per Person for ldbc and ldbc-snb).
//
// A Spec is a plain value, safe for concurrent use.
type Spec struct {
	Generator string
	Nodes     int
	Degree    int
	Seed      uint64
	Target    Target
}

// Key returns the fixture's directory name; it encodes every input of the
// generated content, so equal keys mean equal content.
func (s Spec) Key() string {
	return fmt.Sprintf("%s-n%d-d%d-s%d", s.Generator, s.Nodes, s.Degree, s.Seed)
}

func (s Spec) validate() error {
	switch {
	case s.Target != Memory && s.Target != Store:
		return fmt.Errorf("%w: unknown target %d", ErrSpec, s.Target)
	case s.Nodes < 1 || s.Degree < 0:
		return fmt.Errorf("%w: nodes %d, degree %d", ErrSpec, s.Nodes, s.Degree)
	case s.Generator == GenRMAT && (s.Nodes < 2 || bits.OnesCount(uint(s.Nodes)) != 1):
		return fmt.Errorf("%w: rmat needs a power-of-two node count, got %d", ErrSpec, s.Nodes)
	}
	switch s.Generator {
	case GenErdosRenyi, GenBarabasiAlbert, GenRMAT, GenLDBC, GenLDBCSNB:
		return nil
	}
	return fmt.Errorf("%w: unknown generator %q; known: %s, %s, %s, %s, %s", ErrSpec, s.Generator, GenBarabasiAlbert, GenErdosRenyi, GenLDBC, GenLDBCSNB, GenRMAT)
}

// records generates the node and edge records of s, in a deterministic order.
func records(s Spec) ([]bulkimport.Node, []bulkimport.Edge[float64], error) {
	switch s.Generator {
	case GenErdosRenyi:
		return fromShape(shapegen.ErdosRenyiNM(s.Nodes, s.Nodes*s.Degree, s.Seed))
	case GenBarabasiAlbert:
		return fromShape(shapegen.BarabasiAlbert(s.Nodes, s.Degree, s.Seed))
	case GenRMAT:
		nodes, edges := rmatRecords(s)
		return nodes, edges, nil
	case GenLDBCSNB:
		nodes, edges := snbRecords(s)
		return nodes, edges, nil
	default:
		nodes, edges := ldbcRecords(s)
		return nodes, edges, nil
	}
}

// fromShape converts a shapegen graph: node k becomes "n<k>" labelled Node
// with property id = k, each stored edge a LINK edge with its weight.
func fromShape(sh shapegen.Shape[int, int64]) ([]bulkimport.Node, []bulkimport.Edge[float64], error) {
	g, err := sh.Build(adjlist.Config{})
	if err != nil {
		return nil, nil, fmt.Errorf("fixture: build %s: %w", sh.Name(), err)
	}
	adj := g.AdjList()
	type idKey struct {
		id  graph.NodeID
		key int
	}
	var ids []idKey
	adj.Mapper().Walk(func(id graph.NodeID, k int) bool {
		ids = append(ids, idKey{id, k})
		return true
	})
	slices.SortFunc(ids, func(a, b idKey) int { return cmp.Compare(a.key, b.key) })
	keyOf := make(map[graph.NodeID]string, len(ids))
	nodes := make([]bulkimport.Node, 0, len(ids))
	for _, n := range ids {
		k := "n" + strconv.Itoa(n.key)
		keyOf[n.id] = k
		nodes = append(nodes, bulkimport.Node{Key: k, Labels: []string{"Node"},
			Properties: map[string]lpg.PropertyValue{"id": lpg.Int64Value(int64(n.key))}})
	}
	var edges []bulkimport.Edge[float64]
	for _, n := range ids {
		nbrs, ws, _ := adj.LoadEntryH(n.id)
		for j, d := range nbrs {
			w := 0.0
			if ws != nil {
				w = float64(ws[j])
			}
			edges = append(edges, bulkimport.Edge[float64]{Src: keyOf[n.id], Dst: keyOf[d], Type: "LINK", Weight: w})
		}
	}
	return nodes, edges, nil
}

// rmatRecords replays bench/rmat.Generate's edge stream: the same PCG seeding
// and Graph500 quadrant split through shapegen.RMATPick.
func rmatRecords(s Spec) ([]bulkimport.Node, []bulkimport.Edge[float64]) {
	n := uint64(s.Nodes)                                   //nolint:gosec // G115: validated >= 2
	r := rand.New(rand.NewPCG(s.Seed, 0xA5A5A5A5A5A5A5A5)) //nolint:gosec // G404: pinned PRNG for benchmark determinism, as bench/rmat
	nodes := make([]bulkimport.Node, n)
	for i := range n {
		nodes[i] = bulkimport.Node{Key: strconv.FormatUint(i, 10), Labels: []string{"Vertex"}}
	}
	m := n * uint64(s.Degree) //nolint:gosec // G115: validated >= 0
	edges := make([]bulkimport.Edge[float64], 0, m)
	for range m {
		src, dst := shapegen.RMATPick(r, n, 57, 57+19, 57+19+19)
		edges = append(edges, bulkimport.Edge[float64]{Src: strconv.FormatUint(src, 10), Dst: strconv.FormatUint(dst, 10), Type: "EDGE", Weight: 1})
	}
	return nodes, edges
}

// ldbcRecords builds an LDBC-shaped social graph matching the labels and
// properties of bench/cypher_ldbc/queries: Person{name, age, active},
// City{name}, Company{name}; KNOWS{since}, IS_LOCATED_IN, WORK_AT{workFrom}.
func ldbcRecords(s Spec) ([]bulkimport.Node, []bulkimport.Edge[float64]) {
	r := rand.New(rand.NewPCG(s.Seed, 0x4C44424300000000)) //nolint:gosec // G404: pinned PRNG for benchmark determinism
	persons, cities, companies := s.Nodes, max(1, s.Nodes/50), max(1, s.Nodes/20)
	nodes := make([]bulkimport.Node, 0, persons+cities+companies)
	str := lpg.StringValue
	for i := range cities {
		nodes = append(nodes, bulkimport.Node{Key: "city:" + strconv.Itoa(i), Labels: []string{"City"},
			Properties: map[string]lpg.PropertyValue{"name": str("city-" + strconv.Itoa(i))}})
	}
	for i := range companies {
		nodes = append(nodes, bulkimport.Node{Key: "company:" + strconv.Itoa(i), Labels: []string{"Company"},
			Properties: map[string]lpg.PropertyValue{"name": str("company-" + strconv.Itoa(i))}})
	}
	for i := range persons {
		nodes = append(nodes, bulkimport.Node{Key: "person:" + strconv.Itoa(i), Labels: []string{"Person"},
			Properties: map[string]lpg.PropertyValue{
				"name":   str("person-" + strconv.Itoa(i)),
				"age":    lpg.Int64Value(int64(18 + r.IntN(63))),
				"active": lpg.BoolValue(r.IntN(2) == 1),
			}})
	}
	edges := make([]bulkimport.Edge[float64], 0, persons*(s.Degree+2))
	for i := range persons {
		p := "person:" + strconv.Itoa(i)
		for range s.Degree {
			j := r.IntN(persons)
			if j == i && persons > 1 {
				j = (j + 1) % persons
			}
			edges = append(edges, bulkimport.Edge[float64]{Src: p, Dst: "person:" + strconv.Itoa(j), Type: "KNOWS",
				Properties: map[string]lpg.PropertyValue{"since": lpg.Int64Value(int64(2000 + r.IntN(25)))}})
		}
		edges = append(edges,
			bulkimport.Edge[float64]{Src: p, Dst: "city:" + strconv.Itoa(r.IntN(cities)), Type: "IS_LOCATED_IN"},
			bulkimport.Edge[float64]{Src: p, Dst: "company:" + strconv.Itoa(r.IntN(companies)), Type: "WORK_AT",
				Properties: map[string]lpg.PropertyValue{"workFrom": lpg.Int64Value(int64(1990 + r.IntN(35)))}})
	}
	return nodes, edges
}

// buildGraph generates s into a finished bulk-import builder.
func buildGraph(s Spec) (*bulkimport.Builder[float64], error) {
	nodes, edges, err := records(s)
	if err != nil {
		return nil, err
	}
	b := bulkimport.New[float64](bulkimport.Options{ExpectNodes: len(nodes)})
	if err := b.AddNodes(nodes); err != nil {
		return nil, fmt.Errorf("fixture: %s: %w", s.Key(), err)
	}
	if err := b.AddEdges(edges); err != nil {
		return nil, fmt.Errorf("fixture: %s: %w", s.Key(), err)
	}
	if _, err := b.Finish(); err != nil {
		return nil, fmt.Errorf("fixture: %s: %w", s.Key(), err)
	}
	return b, nil
}

const fingerprintFile = "fingerprint.json"

func readFingerprint(dir string) (Fingerprint, error) {
	var fp Fingerprint
	b, err := os.ReadFile(filepath.Join(dir, fingerprintFile)) //nolint:gosec // G304: path under the caller's data directory
	if err != nil {
		return fp, err
	}
	if err := json.Unmarshal(b, &fp); err != nil {
		return fp, fmt.Errorf("fixture: %s: %w", dir, err)
	}
	return fp, nil
}

// Build makes sure the pristine store fixture of s exists under
// dataDir/fixtures and returns its complete fingerprint. A fixture already
// built, by this or another process, is reused. When the recorded logical
// fingerprint is still pending (see build), Build computes it from the
// generated graph and records it.
func Build(ctx context.Context, dataDir string, s Spec) (Fingerprint, error) {
	fp, b, err := build(ctx, dataDir, s)
	if err != nil || !fp.Pending {
		closeBuilder(b)
		return fp, err
	}
	want, err := referenceLogical(s, b)
	if err != nil {
		return Fingerprint{}, err
	}
	fp.Logical, fp.Pending = want, false
	return fp, recordFingerprint(dataDir, fp)
}

// build makes sure the pristine store fixture of s exists and returns its
// recorded fingerprint, and, when this call generated the content, the
// finished builder (the caller closes its graph). A fixture it publishes
// records its files but not yet its logical fingerprint (Pending): the logical
// fingerprint is computed outside the build, from the builder's graph, by
// Fixture.Verify or Build, and recorded then (recordFingerprint), so a fixture
// row's measured build does not hash the graph.
func build(ctx context.Context, dataDir string, s Spec) (Fingerprint, *bulkimport.Builder[float64], error) {
	if err := s.validate(); err != nil {
		return Fingerprint{}, nil, err
	}
	if dataDir == "" {
		return Fingerprint{}, nil, ErrNoDataDir
	}
	root := filepath.Join(dataDir, "fixtures")
	final := filepath.Join(root, s.Key())
	if fp, err := readFingerprint(final); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return fp, nil, err
	}
	if err := os.MkdirAll(root, 0o750); err != nil {
		return Fingerprint{}, nil, err
	}
	tmp, err := os.MkdirTemp(root, ".tmp-"+s.Key()+"-")
	if err != nil {
		return Fingerprint{}, nil, err
	}
	defer os.RemoveAll(tmp) //nolint:errcheck // best-effort removal of the assembly directory; a no-op after the rename

	b, err := buildGraph(s)
	if err != nil {
		return Fingerprint{}, nil, err
	}
	ok := false
	defer func() {
		if !ok {
			closeBuilder(b)
		}
	}()
	storeDir := filepath.Join(tmp, "store")
	if _, err := bulkimport.Publish(ctx, storeDir, b); err != nil {
		return Fingerprint{}, nil, fmt.Errorf("fixture: publish %s: %w", s.Key(), err)
	}
	files, err := copyTree(storeDir, "")
	if err != nil {
		return Fingerprint{}, nil, err
	}
	fp := Fingerprint{Key: s.Key(), Pending: true, Files: files, Shards: graph.MapperShards}
	data, err := json.MarshalIndent(fp, "", "  ")
	if err != nil {
		return Fingerprint{}, nil, err
	}
	if err := os.WriteFile(filepath.Join(tmp, fingerprintFile), data, 0o600); err != nil {
		return Fingerprint{}, nil, err
	}
	if err := os.Rename(tmp, final); err != nil {
		// Another process published the same key first: reuse its build. The
		// builder holds identical content (same spec), so it still serves as
		// the logical reference.
		won, rerr := readFingerprint(final)
		if rerr != nil {
			return Fingerprint{}, nil, fmt.Errorf("fixture: publish %s: %w", s.Key(), err)
		}
		ok = true
		return won, b, nil
	}
	ok = true
	return fp, b, nil
}

// closeBuilder closes the graph of a builder build returned, if any.
func closeBuilder(b *bulkimport.Builder[float64]) {
	if b != nil {
		_ = b.Graph().Close() // an in-memory graph's vacuum stop; nothing is lost
	}
}

// referenceLogical returns the logical fingerprint of the generated content
// of s: of b's graph when b is not nil (b is closed), else of a fresh
// generation (a fixture whose builder did not record it, for example after a
// crash between publication and verification).
func referenceLogical(s Spec, b *bulkimport.Builder[float64]) (uint64, error) {
	if b == nil {
		var err error
		if b, err = buildGraph(s); err != nil {
			return 0, err
		}
	}
	defer closeBuilder(b)
	return Logical(b.Graph())
}

// recordFingerprint replaces the recorded fingerprint of a pristine fixture
// with fp atomically (a temporary file renamed over it); concurrent writers
// write identical bytes.
func recordFingerprint(dataDir string, fp Fingerprint) error {
	dir := filepath.Join(dataDir, "fixtures", fp.Key)
	data, err := json.MarshalIndent(fp, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".fingerprint-")
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if err := errors.Join(werr, f.Close()); err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, fingerprintFile)); err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	return nil
}

// OpenOptions configures Open.
//
// OpenOptions is plain data, safe for concurrent reads.
type OpenOptions struct {
	// SyncLatency, when non-nil, delays every fsync of an opened store
	// (store.Options.SyncLatency).
	SyncLatency *wal.SyncLatency
}

// StoreOptions returns the options every store fixture copy is opened, and
// reopened, with: the string node codec and the float64 weight codec, so
// that edge inserts through the store (Cypher relationship CREATE included)
// persist their weights, and the given fsync latency (nil: none). A float64
// fixture is published byte-identical with or without a weight codec
// (bulkimport.PublishWithWeightCodec), so the pristine builds are unchanged.
func StoreOptions(lat *wal.SyncLatency) store.Options[string, float64] {
	return store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(), SyncLatency: lat}
}

// Fixture is an opened fixture: its graph, for a store fixture the opened
// private copy, and its fingerprint. It is a perf state: Close closes the
// store, Erase deletes the private copy (never the pristine build).
//
// Concurrency: see the package documentation.
type Fixture struct {
	spec   Spec
	fp     Fingerprint
	graph  *lpg.Graph[string, float64]
	opened *store.Opened[string, float64]
	dir    string
	// verified is set by Verify once the logical fingerprint is confirmed.
	verified bool
	dataDir  string
	// builder is the generated content of a first build, the logical
	// reference Verify consumes; nil otherwise.
	builder *bulkimport.Builder[float64]
}

// Open opens a fixture and verifies it: OpenUnverified followed by
// Fixture.Verify. A fixture that fails the verification is closed and its
// private copy erased.
func Open(ctx context.Context, dataDir string, s Spec, opts OpenOptions) (*Fixture, error) {
	f, err := OpenUnverified(ctx, dataDir, s, opts)
	if err != nil {
		return nil, err
	}
	if err := f.Verify(); err != nil {
		return nil, errors.Join(err, f.Close(), f.Erase())
	}
	return f, nil
}

// OpenUnverified builds or opens a fixture and nothing else: a memory fixture
// is generated in place; a store fixture is built if needed, copied into a
// private directory under dataDir/proc/<pid> and opened there. The copy's
// files are hashed while they are copied and checked against the recorded
// fingerprint (the hash is part of the copy); the logical content is not
// checked: call Fixture.Verify before trusting it. It is the measured body of
// a fixture task, whose unmeasured Verify calls VerifyRun.
//
// Until Verify runs, Fingerprint().Logical is 0 for a memory fixture and the
// recorded, not yet confirmed, value for a store fixture; a store fixture this
// call built (first build) records none yet (Pending) and keeps the builder's
// graph, the logical reference, until Verify or Close.
func OpenUnverified(ctx context.Context, dataDir string, s Spec, opts OpenOptions) (*Fixture, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	if s.Target == Memory {
		b, err := buildGraph(s)
		if err != nil {
			return nil, err
		}
		return &Fixture{spec: s, graph: b.Graph(), fp: Fingerprint{Key: s.Key(), Shards: graph.MapperShards}}, nil
	}
	fp, b, err := build(ctx, dataDir, s)
	if err != nil {
		return nil, err
	}
	if !fp.Pending {
		closeBuilder(b)
		b = nil
	}
	proc := ProcDir(dataDir)
	if err := os.MkdirAll(proc, 0o750); err != nil {
		closeBuilder(b)
		return nil, err
	}
	dir, err := os.MkdirTemp(proc, s.Key()+"-")
	if err != nil {
		closeBuilder(b)
		return nil, err
	}
	f := &Fixture{spec: s, fp: fp, dir: dir, dataDir: dataDir, builder: b}
	ok := false
	defer func() {
		if !ok {
			_ = f.Close() // the open failed; the first error is the one returned
			_ = f.Erase() // see above
		}
	}()
	files, err := copyTree(filepath.Join(dataDir, "fixtures", s.Key(), "store"), dir)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(files, fp.Files) {
		return nil, fmt.Errorf("%w: %s: the private copy's files differ from the pristine build", ErrMismatch, s.Key())
	}
	f.opened, err = store.OpenCtx(ctx, dir, StoreOptions(opts.SyncLatency))
	if err != nil {
		return nil, fmt.Errorf("fixture: open %s: %w", s.Key(), err)
	}
	f.graph = f.opened.Graph()
	ok = true
	return f, nil
}

// Verify computes the logical fingerprint of the opened graph (Logical): a
// memory fixture records it in Fingerprint().Logical; a store fixture
// requires it to equal the recorded one and fails with ErrMismatch
// otherwise. When the recorded one is still pending (a first build), the
// reference is the generated graph's fingerprint (referenceLogical), which is
// then recorded with the pristine fixture. A verified fixture is not hashed
// again. Call it before any write to the graph, and never concurrently with a
// write (Logical's contract).
func (f *Fixture) Verify() error {
	if f.verified {
		return nil
	}
	logical, err := Logical(f.graph)
	if err != nil {
		return err
	}
	if f.spec.Target == Store {
		if f.fp.Pending {
			b := f.builder
			f.builder = nil
			want, err := referenceLogical(f.spec, b)
			if err != nil {
				return err
			}
			if logical != want {
				return fmt.Errorf("%w: %s: reopened logical %016x, generated %016x", ErrMismatch, f.spec.Key(), logical, want)
			}
			f.fp.Logical, f.fp.Pending = want, false
			if err := recordFingerprint(f.dataDir, f.fp); err != nil {
				return err
			}
		} else if logical != f.fp.Logical {
			return fmt.Errorf("%w: %s: reopened logical %016x, recorded %016x", ErrMismatch, f.spec.Key(), logical, f.fp.Logical)
		}
	}
	f.fp.Logical = logical
	f.verified = true
	return nil
}

// ProcDir is this process's private directory under dataDir.
func ProcDir(dataDir string) string {
	return filepath.Join(dataDir, "proc", strconv.Itoa(os.Getpid()))
}

// Cleanup removes this process's private directory under dataDir; the
// pristine builds stay.
func Cleanup(dataDir string) error { return os.RemoveAll(ProcDir(dataDir)) }

// Graph returns the fixture's graph.
func (f *Fixture) Graph() *lpg.Graph[string, float64] { return f.graph }

// Opened returns the opened store of a store fixture, or nil.
func (f *Fixture) Opened() *store.Opened[string, float64] { return f.opened }

// Dir returns the private directory of a store fixture, or "".
func (f *Fixture) Dir() string { return f.dir }

// Spec returns the fixture's spec.
func (f *Fixture) Spec() Spec { return f.spec }

// Fingerprint returns the fixture's fingerprint.
func (f *Fixture) Fingerprint() Fingerprint { return f.fp }

// Close closes the opened store and releases a first build's reference
// graph; it is a no-op for a memory fixture.
func (f *Fixture) Close() error {
	closeBuilder(f.builder)
	f.builder = nil
	if f.opened == nil {
		return nil
	}
	err := f.opened.Close()
	f.opened = nil
	return err
}

// Erase deletes the private copy; call it after Close.
func (f *Fixture) Erase() error {
	if f.dir == "" {
		return nil
	}
	return os.RemoveAll(f.dir)
}

// Property names registered by Register.
const (
	// PropDataDir is the directory that holds graph data files (fixtures and
	// private copies). The gograph-bench CLI sets it from -data.
	PropDataDir = "data.dir"
	// PropFsyncLatency switches the seeded fsync latency of store fixtures on
	// (bounds synclatency.Floor to synclatency.Max). Default off.
	PropFsyncLatency = "fsync.latency"
	// PropFsyncSeed seeds the fsync latency.
	PropFsyncSeed = "fsync.seed"
)

// Register declares the fixture properties in reg.
func Register(reg *perf.Registry) error {
	return errors.Join(
		reg.RegisterProperty(perf.ParamSpec{Name: PropDataDir, Kind: perf.KindString, Doc: "directory for graph data files (the RAM drive)"}),
		reg.RegisterProperty(perf.ParamSpec{Name: PropFsyncLatency, Kind: perf.KindBool, Default: "false", Doc: "seeded fsync latency on store fixtures"}),
		reg.RegisterProperty(perf.ParamSpec{Name: PropFsyncSeed, Kind: perf.KindInt, Default: "0", Doc: "seed of the fsync latency"}),
	)
}

// Opener opens fixtures with one run's data.dir and fsync properties. A
// fixture task builds it in its unmeasured Setup (NewOpener), so the measured
// Do reads no property: Do calls Open.
//
// An Opener is a plain value, safe for concurrent use.
type Opener struct {
	dataDir string
	opts    OpenOptions
}

// NewOpener reads the run's data.dir, fsync.latency and fsync.seed.
func NewOpener(rc *perf.RunContext) (Opener, error) {
	dataDir, err := rc.PropStr(PropDataDir)
	if err != nil {
		return Opener{}, err
	}
	o := Opener{dataDir: dataDir}
	on, err := rc.PropBool(PropFsyncLatency)
	if err != nil {
		return Opener{}, err
	}
	if on {
		seed, err := rc.PropInt(PropFsyncSeed)
		if err != nil {
			return Opener{}, err
		}
		o.opts.SyncLatency = wal.NewSyncLatency(uint64(seed), synclatency.Floor, synclatency.Max) //nolint:gosec // G115: a seed is a bit pattern
	}
	return o, nil
}

// DataDir returns the run's data directory.
func (o Opener) DataDir() string { return o.dataDir }

// Open builds or opens s (OpenUnverified): the measured body of a fixture
// task, whose unmeasured Verify must call VerifyRun.
func (o Opener) Open(ctx context.Context, s Spec) (*Fixture, error) {
	return OpenUnverified(ctx, o.dataDir, s, o.opts)
}

// OpenRun is NewOpener followed by Opener.Open, for unmeasured callers; a
// fixture task reads the properties in Setup instead.
func OpenRun(ctx context.Context, rc *perf.RunContext, s Spec) (*Fixture, error) {
	o, err := NewOpener(rc)
	if err != nil {
		return nil, err
	}
	return o.Open(ctx, s)
}

// VerifyRun verifies a fixture opened by OpenRun (Fixture.Verify) and records
// its fingerprint in the run header (annotation "fixture/<key>"). It is
// unmeasured work: call it from a task's Verify, or from an unmeasured Setup.
func VerifyRun(rc *perf.RunContext, f *Fixture) error {
	if err := f.Verify(); err != nil {
		return err
	}
	return rc.Annotate("fixture/"+f.spec.Key(), f.Fingerprint())
}
