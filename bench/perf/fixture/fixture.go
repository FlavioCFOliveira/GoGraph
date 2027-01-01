// Package fixture builds the deterministic graphs benchmarks run against and
// proves, by fingerprint, which data each run measured.
//
// Responsibility: generate a graph from (generator, parameters, seed), keep a
// pristine copy of a durable fixture under the data directory, hand each
// process a private copy, and compute the fingerprint of its logical content
// and physical files; and open the empty paged graphs benchmarks seed
// themselves (paged.go). Every graph it returns runs on the paged,
// disk-primary engine (sprint 382, D3a, D16a): a fixture is written by the
// paged bulk builder (store/bulk.Build) and opened with store.OpenPagedCtx. It
// does not run tasks (bench/perf) or produce workload inputs (bench/perf/feed).
//
// Physical layout is a controlled variable (Lucene §11 #21, IndexRearranger,
// LUCENE-9694): runs compared for speed must read identical data in an
// identical layout. Two builds of one spec hold the same logical content but
// not the same bytes (each paged store has its own random store id), so the
// layout is controlled by copying one pristine build. A store fixture is built once into
// <data.dir>/fixtures/<key>, published with one atomic rename; every process
// copies it into <data.dir>/proc/<pid>/ before opening it, hashing every file
// while copying and refusing a copy whose files differ from the recorded
// fingerprint; Fixture.Verify then refuses a graph whose logical content
// differs. A benchmark opens a fixture in its measured Do (OpenRun) and
// verifies it in its unmeasured Verify (VerifyRun), so a fixture row times
// the build and open only; on a first build the logical fingerprint is
// computed then too and recorded with the pristine fixture. A store fixture
// writes nothing outside data.dir; a memory fixture is the paged engine's
// in-memory mode, a store built in a temporary directory (under data.dir when
// set, else under TMPDIR) and opened without fsync, deleted at Close. Both
// belong on the RAM drive (CLAUDE.md, Tests and validation).
//
// Concurrency: Build, Open and OpenUnverified are safe for concurrent use,
// also across processes sharing one data directory. A Fixture is safe for
// concurrent reads of its graph (lpg.Graph's own contract); Verify, Close and
// Erase must not run concurrently with any other use of it.
package fixture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/bits"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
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
	// Memory builds the fixture on the paged engine's in-memory mode: a store
	// in a temporary directory opened without fsync and deleted at Close
	// (D3a).
	Memory Target = iota + 1
	// Store builds a durable paged store directory under data.dir and opens
	// a private copy with store.OpenPagedCtx.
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

// Node is one node record of a fixture: its user key, labels and
// properties. A Node is a plain value. Concurrency: concurrent reads are
// safe; a copy shares Labels and Properties with the original, so neither
// may be mutated while another goroutine reads either.
type Node struct {
	Key        string
	Labels     []string
	Properties map[string]lpg.PropertyValue
}

// Edge is one relationship record of a fixture, between two node keys. An
// Edge is a plain value. Concurrency: concurrent reads are safe; a copy
// shares Properties with the original, so neither may be mutated while
// another goroutine reads either.
type Edge struct {
	Src, Dst   string
	Type       string
	Weight     float64
	Properties map[string]lpg.PropertyValue
}

// Records returns the node and edge records of s, in the deterministic order
// a store fixture of s is built from (node i gets id i+1, relationship j id
// j+1). s.Target is ignored.
func Records(s Spec) ([]Node, []Edge, error) {
	if err := s.validate(); err != nil {
		return nil, nil, err
	}
	return records(s)
}

// records generates the node and edge records of s, in a deterministic order.
func records(s Spec) ([]Node, []Edge, error) {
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
// with property id = k, each stored edge a LINK edge with its weight. The
// generator is read through its fallible graph.View; the erdos-renyi and
// barabasi-albert shapes key their nodes 0 .. order-1.
func fromShape(sh shapegen.Shape[int, int64]) ([]Node, []Edge, error) {
	g, err := sh.Build(adjlist.Config{})
	if err != nil {
		return nil, nil, fmt.Errorf("fixture: build %s: %w", sh.Name(), err)
	}
	defer g.Close() //nolint:errcheck // the generator's in-memory graph; nothing to persist
	ctx := context.Background()
	v, err := g.View(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("fixture: read %s: %w", sh.Name(), err)
	}
	defer v.Close()
	order, err := v.Order(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("fixture: read %s: %w", sh.Name(), err)
	}
	n := int(order) //nolint:gosec // G115: a generated fixture's node count fits int
	nodes := make([]Node, 0, n)
	for k := range n {
		nodes = append(nodes, Node{Key: "n" + strconv.Itoa(k), Labels: []string{"Node"},
			Properties: map[string]lpg.PropertyValue{"id": lpg.Int64Value(int64(k))}})
	}
	var edges []Edge
	for k := range n {
		for d, w := range v.Neighbours(ctx, k) {
			if d < 0 || d >= n {
				return nil, nil, fmt.Errorf("fixture: %s: edge %d -> %d leaves the key range [0, %d)", sh.Name(), k, d, n)
			}
			edges = append(edges, Edge{Src: nodes[k].Key, Dst: nodes[d].Key, Type: "LINK", Weight: float64(w)})
		}
	}
	if err := v.Err(); err != nil {
		return nil, nil, fmt.Errorf("fixture: read %s: %w", sh.Name(), err)
	}
	return nodes, edges, nil
}

// rmatRecords replays bench/rmat.Generate's edge stream: the same PCG seeding
// and Graph500 quadrant split through shapegen.RMATPick.
func rmatRecords(s Spec) ([]Node, []Edge) {
	n := uint64(s.Nodes)                                   //nolint:gosec // G115: validated >= 2
	r := rand.New(rand.NewPCG(s.Seed, 0xA5A5A5A5A5A5A5A5)) //nolint:gosec // G404: pinned PRNG for benchmark determinism, as bench/rmat
	nodes := make([]Node, n)
	for i := range n {
		nodes[i] = Node{Key: strconv.FormatUint(i, 10), Labels: []string{"Vertex"}}
	}
	m := n * uint64(s.Degree) //nolint:gosec // G115: validated >= 0
	edges := make([]Edge, 0, m)
	for range m {
		src, dst := shapegen.RMATPick(r, n, 57, 57+19, 57+19+19)
		edges = append(edges, Edge{Src: strconv.FormatUint(src, 10), Dst: strconv.FormatUint(dst, 10), Type: "EDGE", Weight: 1})
	}
	return nodes, edges
}

// ldbcRecords builds an LDBC-shaped social graph matching the labels and
// properties of bench/cypher_ldbc/queries: Person{name, age, active},
// City{name}, Company{name}; KNOWS{since}, IS_LOCATED_IN, WORK_AT{workFrom}.
func ldbcRecords(s Spec) ([]Node, []Edge) {
	r := rand.New(rand.NewPCG(s.Seed, 0x4C44424300000000)) //nolint:gosec // G404: pinned PRNG for benchmark determinism
	persons, cities, companies := s.Nodes, max(1, s.Nodes/50), max(1, s.Nodes/20)
	nodes := make([]Node, 0, persons+cities+companies)
	str := lpg.StringValue
	for i := range cities {
		nodes = append(nodes, Node{Key: "city:" + strconv.Itoa(i), Labels: []string{"City"},
			Properties: map[string]lpg.PropertyValue{"name": str("city-" + strconv.Itoa(i))}})
	}
	for i := range companies {
		nodes = append(nodes, Node{Key: "company:" + strconv.Itoa(i), Labels: []string{"Company"},
			Properties: map[string]lpg.PropertyValue{"name": str("company-" + strconv.Itoa(i))}})
	}
	for i := range persons {
		nodes = append(nodes, Node{Key: "person:" + strconv.Itoa(i), Labels: []string{"Person"},
			Properties: map[string]lpg.PropertyValue{
				"name":   str("person-" + strconv.Itoa(i)),
				"age":    lpg.Int64Value(int64(18 + r.IntN(63))),
				"active": lpg.BoolValue(r.IntN(2) == 1),
			}})
	}
	edges := make([]Edge, 0, persons*(s.Degree+2))
	for i := range persons {
		p := "person:" + strconv.Itoa(i)
		for range s.Degree {
			j := r.IntN(persons)
			if j == i && persons > 1 {
				j = (j + 1) % persons
			}
			edges = append(edges, Edge{Src: p, Dst: "person:" + strconv.Itoa(j), Type: "KNOWS",
				Properties: map[string]lpg.PropertyValue{"since": lpg.Int64Value(int64(2000 + r.IntN(25)))}})
		}
		edges = append(edges,
			Edge{Src: p, Dst: "city:" + strconv.Itoa(r.IntN(cities)), Type: "IS_LOCATED_IN"},
			Edge{Src: p, Dst: "company:" + strconv.Itoa(r.IntN(companies)), Type: "WORK_AT",
				Properties: map[string]lpg.PropertyValue{"workFrom": lpg.Int64Value(int64(1990 + r.IntN(35)))}})
	}
	return nodes, edges
}

// publish writes the generated records into a new paged store at dir with
// the paged bulk builder (store/bulk.Build): string user keys
// (txn.NewStringCodec) and float64 weights (txn.NewFloat64WeightCodec, the
// fixed 8-byte encoding with the D18 adjacency copy). Relationships name
// their endpoints by the position of the node record, from 1; the build chooses
// the node ids and stores the nodes of a frequent first label together;
// properties are handed over in key order, so equal records build equal
// stores.
func publish(ctx context.Context, dir string, nodes []Node, edges []Edge) error {
	keys, weights := txn.NewStringCodec(), txn.NewFloat64WeightCodec()
	enc, err := record.DetectWeightEncoding[float64](weights, record.WeightCopyDefault)
	if err != nil {
		return err
	}
	ids := make(map[string]uint64, len(nodes))
	for i, n := range nodes {
		ids[n.Key] = uint64(i) + 1
	}
	in := &bulk.Input{
		Nodes: func(yield func(*bulk.Node, error) bool) {
			var bn bulk.Node
			var kb []byte
			for _, n := range nodes {
				var err error
				if kb, err = keys.Encode(kb[:0], n.Key); err != nil {
					yield(nil, err)
					return
				}
				bn = bulk.Node{Key: kb, Labels: n.Labels, Props: bulkProps(bn.Props[:0], n.Properties)}
				if !yield(&bn, nil) {
					return
				}
			}
		},
		Rels: func(yield func(*bulk.Rel, error) bool) {
			var br bulk.Rel
			var wb []byte
			for _, e := range edges {
				src, sok := ids[e.Src]
				dst, dok := ids[e.Dst]
				if !sok || !dok {
					yield(nil, fmt.Errorf("fixture: edge %q -> %q names an unknown node", e.Src, e.Dst))
					return
				}
				var err error
				if wb, err = weights.Encode(wb[:0], e.Weight); err != nil {
					yield(nil, err)
					return
				}
				br = bulk.Rel{Type: e.Type, Weight: wb, Props: bulkProps(br.Props[:0], e.Properties), Src: src, Dst: dst}
				if !yield(&br, nil) {
					return
				}
			}
		},
	}
	_, err = bulk.Build(ctx, dir, in, bulk.BuildOptions{Weight: enc, Codecs: pagefile.CodecNames{Key: codec.Name(keys), Weight: codec.Name(weights)}})
	return err
}

// bulkProps appends props to dst in key order.
func bulkProps(dst []bulk.Property, props map[string]lpg.PropertyValue) []bulk.Property {
	for _, k := range slices.Sorted(maps.Keys(props)) {
		dst = append(dst, bulk.Property{Key: k, Value: props[k]})
	}
	return dst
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
// generated records and records it.
func Build(ctx context.Context, dataDir string, s Spec) (Fingerprint, error) {
	fp, err := build(ctx, dataDir, s)
	if err != nil || !fp.Pending {
		return fp, err
	}
	want, err := referenceLogical(s)
	if err != nil {
		return Fingerprint{}, err
	}
	fp.Logical, fp.Pending = want, false
	return fp, recordFingerprint(dataDir, fp)
}

// build makes sure the pristine store fixture of s exists and returns its
// recorded fingerprint. A fixture it publishes records its files but not yet
// its logical fingerprint (Pending): the logical fingerprint is computed
// outside the build, from the generated records, by Fixture.Verify or Build,
// and recorded then (recordFingerprint), so a fixture row's measured build
// does not hash the content.
func build(ctx context.Context, dataDir string, s Spec) (Fingerprint, error) {
	if err := s.validate(); err != nil {
		return Fingerprint{}, err
	}
	if dataDir == "" {
		return Fingerprint{}, ErrNoDataDir
	}
	root := filepath.Join(dataDir, "fixtures")
	final := filepath.Join(root, s.Key())
	if fp, err := readFingerprint(final); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return fp, err
	}
	if err := os.MkdirAll(root, 0o750); err != nil {
		return Fingerprint{}, err
	}
	tmp, err := os.MkdirTemp(root, ".tmp-"+s.Key()+"-")
	if err != nil {
		return Fingerprint{}, err
	}
	defer os.RemoveAll(tmp) //nolint:errcheck // best-effort removal of the assembly directory; a no-op after the rename

	nodes, edges, err := records(s)
	if err != nil {
		return Fingerprint{}, err
	}
	storeDir := filepath.Join(tmp, "store")
	if err := publish(ctx, storeDir, nodes, edges); err != nil {
		return Fingerprint{}, fmt.Errorf("fixture: publish %s: %w", s.Key(), err)
	}
	files, err := copyTree(storeDir, "")
	if err != nil {
		return Fingerprint{}, err
	}
	fp := Fingerprint{Key: s.Key(), Pending: true, Files: files, PageSize: pagefile.PageSize}
	data, err := json.MarshalIndent(fp, "", "  ")
	if err != nil {
		return Fingerprint{}, err
	}
	if err := os.WriteFile(filepath.Join(tmp, fingerprintFile), data, 0o600); err != nil {
		return Fingerprint{}, err
	}
	if err := os.Rename(tmp, final); err != nil {
		// Another process published the same key first: reuse its build.
		won, rerr := readFingerprint(final)
		if rerr != nil {
			return Fingerprint{}, fmt.Errorf("fixture: publish %s: %w", s.Key(), err)
		}
		return won, nil
	}
	return fp, nil
}

// referenceLogical returns the logical fingerprint of the generated content
// of s, computed from its records (logicalOfRecords).
func referenceLogical(s Spec) (uint64, error) {
	nodes, edges, err := records(s)
	if err != nil {
		return 0, err
	}
	return logicalOfRecords(nodes, edges)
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
	// PageCacheBytes is the opened store's page-cache arena
	// (store.Options.PageCacheBytes); zero selects the store-sized default
	// that field documents.
	PageCacheBytes int64
}

// StoreOptions returns the options every store fixture copy is opened, and
// reopened, with: the string node codec and the float64 weight codec the
// fixture was built with (publish), the paged engine's default page cache,
// and the given fsync latency (nil: none).
func StoreOptions(lat *wal.SyncLatency) store.Options[string, float64] {
	return store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(), SyncLatency: lat}
}

// Fixture is an opened fixture: its graph, the opened paged store, and its
// fingerprint. It is a perf state: Close closes the store (and deletes a
// memory fixture's temporary store), Erase deletes a store fixture's private
// copy (never the pristine build).
//
// Concurrency: see the package documentation.
type Fixture struct {
	spec   Spec
	fp     Fingerprint
	graph  *lpg.Graph[string, float64]
	opened *store.Opened[string, float64]
	dir    string
	// memDir is a memory fixture's temporary directory, removed by Close.
	memDir string
	// verified is set by Verify once the logical fingerprint is confirmed.
	verified bool
	dataDir  string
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
// is generated into a temporary paged store and opened without fsync (the
// in-memory mode, D3a); a store fixture is built if needed, copied into a
// private directory under dataDir/proc/<pid> and opened there. The copy's
// files are hashed while they are copied and checked against the recorded
// fingerprint (the hash is part of the copy); the logical content is not
// checked: call Fixture.Verify before trusting it. It is the measured body of
// a fixture task, whose unmeasured Verify calls VerifyRun.
//
// Until Verify runs, Fingerprint().Logical is 0 for a memory fixture and the
// recorded, not yet confirmed, value for a store fixture; a store fixture this
// call built (first build) records none yet (Pending).
func OpenUnverified(ctx context.Context, dataDir string, s Spec, opts OpenOptions) (*Fixture, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	if s.Target == Memory {
		return openMemory(ctx, dataDir, s)
	}
	fp, err := build(ctx, dataDir, s)
	if err != nil {
		return nil, err
	}
	proc := ProcDir(dataDir)
	if err := os.MkdirAll(proc, 0o750); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(proc, s.Key()+"-")
	if err != nil {
		return nil, err
	}
	f := &Fixture{spec: s, fp: fp, dir: dir, dataDir: dataDir}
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
	sopts := StoreOptions(opts.SyncLatency)
	sopts.PageCacheBytes = opts.PageCacheBytes
	f.opened, err = store.OpenPagedCtx(ctx, dir, sopts, nil)
	if err != nil {
		return nil, fmt.Errorf("fixture: open %s: %w", s.Key(), err)
	}
	f.graph = f.opened.Graph()
	ok = true
	return f, nil
}

// openMemory builds s into a temporary paged store (under dataDir when set,
// else under TMPDIR) and opens it without fsync.
func openMemory(ctx context.Context, dataDir string, s Spec) (*Fixture, error) {
	nodes, edges, err := records(s)
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(dataDir, "fixture-mem-"+s.Key()+"-")
	if err != nil {
		return nil, err
	}
	f := &Fixture{spec: s, fp: Fingerprint{Key: s.Key(), PageSize: pagefile.PageSize}, memDir: tmp}
	dir := filepath.Join(tmp, "store")
	if err := publish(ctx, dir, nodes, edges); err != nil {
		return nil, errors.Join(fmt.Errorf("fixture: build %s: %w", s.Key(), err), f.Close())
	}
	f.opened, err = store.OpenPagedCtx(ctx, dir, StoreOptions(nil), &paged.Options{NoSync: true})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("fixture: open %s: %w", s.Key(), err), f.Close())
	}
	f.graph = f.opened.Graph()
	return f, nil
}

// Verify computes the logical fingerprint of the opened graph (Logical): a
// memory fixture records it in Fingerprint().Logical; a store fixture
// requires it to equal the recorded one and fails with ErrMismatch
// otherwise. When the recorded one is still pending (a first build), the
// reference is the generated records' fingerprint (referenceLogical), which
// is then recorded with the pristine fixture. A verified fixture is not
// hashed again. Call it before any write to the graph, and never concurrently
// with a write (Logical's contract).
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
			want, err := referenceLogical(f.spec)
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

// Opened returns the opened store of a store fixture, or nil for a memory
// fixture (whose store is a temporary, non-durable one).
func (f *Fixture) Opened() *store.Opened[string, float64] {
	if f.spec.Target == Memory {
		return nil
	}
	return f.opened
}

// Dir returns the private directory of a store fixture, or "".
func (f *Fixture) Dir() string { return f.dir }

// Spec returns the fixture's spec.
func (f *Fixture) Spec() Spec { return f.spec }

// Fingerprint returns the fixture's fingerprint.
func (f *Fixture) Fingerprint() Fingerprint { return f.fp }

// Close closes the opened store; for a memory fixture it also deletes the
// temporary store. It is idempotent.
func (f *Fixture) Close() error {
	var err error
	if f.opened != nil {
		err = f.opened.Close()
		f.opened = nil
	}
	if f.memDir != "" {
		err = errors.Join(err, os.RemoveAll(f.memDir))
		f.memDir = ""
	}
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
