// Package interchange is the benchmark task family of bulk import and the
// graph interchange codecs: store/bulkimport and graph/io/{csv, dot, graphml,
// jsonl}.
//
// Responsibility: measure how fast GoGraph exchanges a graph with the outside
// world, counted in records (the nodes and edges a codec carries), and prove
// every path by a round trip. InterchangeOpen opens a deterministic LDBC-shaped
// memory fixture (bench/perf/fixture), converts it to the codecs' int64-weight
// graph and writes the read inputs under the process's private data directory
// (fixture.ProcDir), outside the timed region of the codec tasks (Lucene §11
// #7, BT/tasks/WriteLineDocTask.java, conf/createLineFile.alg); its own
// unmeasured Verify computes the reference fingerprints. A write task
// encodes into memory; a read task decodes the setup file; Teardown then reads
// the output back and requires the fixture's logical fingerprint, projected to
// what the codec carries (fidelity), to be reproduced (Lucene §11 #19). The
// cmd/gograph-import wrapper is out of scope.
//
// Throughput in bytes: perf.Record has no extra-metric column, so every task
// records its bytes and records per execution as the run annotation
// "interchange/<Task>"; bytes/s is rec/s × bytes / records.
//
// Concurrency: task instances are per worker (perf.Task) and own their
// buffers; the run state is shared through the RunContext and is read-only
// after InterchangeOpen except for the verified-digest set, which a mutex
// guards. The source graph is safe for concurrent reads.
package interchange

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/feed"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/csv"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/dot"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/graphml"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulkimport"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// The engine property perf.PropScale sets the fixture size: tiny (512 persons),
// small (8 192) or large (65 536), each with InterchangeOpen's degree. The
// bulk-import record feeds draw the same node count.

// Sentinel errors.
var (
	// ErrNoState is returned by a task that runs before InterchangeOpen.
	ErrNoState = errors.New("interchange: no fixture: run InterchangeOpen first")
	// ErrVerify is wrapped by every verification failure.
	ErrVerify = errors.New("interchange: verification failed")
)

func scaleNodes(scale string) (int, error) {
	switch scale {
	case perf.ScaleTiny:
		return 1 << 9, nil
	case perf.ScaleSmall:
		return 1 << 13, nil
	case perf.ScaleLarge:
		return 1 << 16, nil
	}
	return 0, fmt.Errorf("interchange: %s %q is not tiny, small or large", perf.PropScale, scale)
}

// mix is the splitmix64 finaliser.
func mix(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	return x ^ x>>31
}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// bufDigest is the digest of an encoded document: its length and CRC-32C.
func bufDigest(b []byte) uint64 {
	return uint64(len(b))<<32 | uint64(crc32.Checksum(b, castagnoli))
}

// fidelity is the part of a graph a codec carries.
//
// A fidelity is a plain value, safe for concurrent use.
type fidelity struct {
	isolated   bool // every node, not only edge endpoints
	nodeLabels bool
	nodeProps  bool
	edgeLabels bool
	edgeProps  bool
}

var (
	fidFull  = fidelity{isolated: true, nodeLabels: true, nodeProps: true, edgeLabels: true, edgeProps: true}
	fidNodes = fidelity{isolated: true, nodeLabels: true, nodeProps: true}
	fidEdges = fidelity{}
)

// idKey is a node id and its key.
type idKey struct {
	id  graph.NodeID
	key string
}

// source is a graph to copy from: an adjacency list and, for a labelled
// property graph, the graph itself.
type source[W int64 | float64] struct {
	adj *adjlist.AdjList[string, W]
	g   *lpg.Graph[string, W]
}

// copyInto copies the part fid selects of src into a new graph, in key order,
// with one versioned transaction per batch of source nodes.
func copyInto[WI, WO int64 | float64](ctx context.Context, src source[WI], fid fidelity) (*lpg.Graph[string, WO], error) {
	var nodes []idKey
	var live func(graph.NodeID) bool
	if src.g != nil {
		live = src.g.LiveNodeFilter()
	}
	src.adj.Mapper().Walk(func(id graph.NodeID, k string) bool {
		if live == nil || live(id) {
			nodes = append(nodes, idKey{id, k})
		}
		return true
	})
	slices.SortFunc(nodes, func(a, b idKey) int { return cmp.Compare(a.key, b.key) })
	keyOf := make(map[graph.NodeID]string, len(nodes))
	for _, n := range nodes {
		keyOf[n.id] = n.key
	}
	out := lpg.New[string, WO](adjlist.Config{})
	const batch = 2048
	for lo := 0; lo < len(nodes); lo += batch {
		part := nodes[lo:min(lo+batch, len(nodes))]
		err := out.ApplyVersionedCtx(ctx, func(tx lpg.WriteTx) error {
			wv := out.Writer(tx)
			err := copyNodes(wv, src, fid, keyOf, part)
			if err == nil {
				err = tx.Err()
			}
			if err != nil {
				tx.Abandon()
			}
			return err
		})
		if err != nil {
			return nil, errors.Join(fmt.Errorf("interchange: copy: %w", err), out.Close())
		}
	}
	return out, nil
}

func copyNodes[WI, WO int64 | float64](wv lpg.WriteView[string, WO], src source[WI], fid fidelity, keyOf map[graph.NodeID]string, part []idKey) error {
	for _, n := range part {
		if !fid.isolated {
			continue
		}
		if err := wv.AddNode(n.key); err != nil {
			return err
		}
		if src.g == nil {
			continue
		}
		if fid.nodeLabels {
			for _, l := range src.g.NodeLabelsByID(n.id) {
				if err := wv.SetNodeLabel(n.key, l); err != nil {
					return err
				}
			}
		}
		if fid.nodeProps {
			for k, v := range src.g.NodePropertiesByID(n.id) {
				if err := wv.SetNodeProperty(n.key, k, v); err != nil {
					return err
				}
			}
		}
	}
	for _, n := range part {
		nbrs, ws, hs := src.adj.LoadEntryH(n.id)
		for j, d := range nbrs {
			dk, ok := keyOf[d]
			if !ok {
				continue
			}
			if !fid.isolated {
				if err := errors.Join(wv.AddNode(n.key), wv.AddNode(dk)); err != nil {
					return err
				}
			}
			var w WO
			if ws != nil {
				w = WO(ws[j])
			}
			h, err := wv.AddEdgeH(n.key, dk, w)
			if err != nil {
				return err
			}
			if src.g == nil || (!fid.edgeLabels && !fid.edgeProps) {
				continue
			}
			var labels []string
			var props map[string]lpg.PropertyValue
			if j < len(hs) && hs[j] != 0 {
				labels, props = src.g.EdgeLabelsByHandleID(n.id, d, hs[j]), src.g.EdgePropertiesByHandleID(n.id, d, hs[j])
			} else {
				labels, props = src.g.EdgeLabelsByID(n.id, d), src.g.EdgePropertiesByID(n.id, d)
			}
			if fid.edgeLabels {
				for _, l := range labels {
					if err := wv.SetEdgeLabelByHandle(n.key, dk, h, l); err != nil {
						return err
					}
				}
			}
			if fid.edgeProps {
				for k, v := range props {
					if err := wv.SetEdgePropertyByHandle(n.key, dk, h, k, v); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// fingerprint returns fixture.Logical of the part fid selects of src.
func fingerprint[W int64 | float64](ctx context.Context, src source[W], fid fidelity) (uint64, error) {
	g, err := copyInto[W, float64](ctx, src, fid)
	if err != nil {
		return 0, err
	}
	fp, err := fixture.Logical(g)
	return fp, errors.Join(err, g.Close())
}

func lpgSource[W int64 | float64](g *lpg.Graph[string, W]) source[W] {
	return source[W]{adj: g.AdjList(), g: g}
}

// codec names a format: its file, fidelity and records per document.
type codec struct {
	file string
	fid  fidelity
}

var (
	codecCSV     = codec{"graph.csv", fidEdges}
	codecGraphML = codec{"graph.graphml", fidNodes}
	codecJSONL   = codec{"graph.jsonl", fidNodes}
)

// state is the run state. Safe for concurrent use (see the package
// documentation).
type state struct {
	fx      *fixture.Fixture // the memory fixture until verify closes it
	src     *lpg.Graph[string, int64]
	dir     string
	nodes   int64
	edges   int64
	fpNodes uint64
	fpEdges uint64

	bulkNodes []bulkimport.Node
	bulkEdges []bulkimport.Edge[float64]
	bulkFP    uint64
	bulkSeq   atomic.Int64

	mu       sync.Mutex
	verified map[string]uint64
}

// Close closes the source graph and, when verify has not, the fixture graph,
// and removes the input files.
func (s *state) Close() error {
	var ferr error
	if s.fx != nil {
		ferr = s.fx.Graph().Close()
		s.fx = nil
	}
	return errors.Join(ferr, s.src.Close(), os.RemoveAll(s.dir))
}

// records returns the records a codec carries of the source graph.
func (s *state) records(c codec) int64 {
	if c.fid.isolated {
		return s.nodes + s.edges
	}
	return s.edges
}

func (s *state) expected(c codec) uint64 {
	if c.fid.isolated {
		return s.fpNodes
	}
	return s.fpEdges
}

// once reports whether name's output with digest d still needs verifying, and
// fails when a task produced two different outputs within one run.
func (s *state) once(name string, d uint64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, seen := s.verified[name]
	switch {
	case !seen:
		s.verified[name] = d
		return true, nil
	case prev != d:
		return false, fmt.Errorf("%w: %s produced digest %016x, earlier %016x", ErrVerify, name, d, prev)
	}
	return false, nil
}

// openPlan is what InterchangeOpen's unmeasured Setup reads and prepares: the
// fixture opener and spec, the seed and size of the bulk-import feeds, and the
// private input directory.
type openPlan struct {
	op     fixture.Opener
	spec   fixture.Spec
	seed   uint64
	n      int
	degree int
	dir    string
}

// planOpen reads the run properties of an InterchangeOpen of n persons and
// creates its private input directory under the process's data directory.
func planOpen(rc *perf.RunContext, n, degree int) (openPlan, error) {
	seed, err := rc.Seed()
	if err != nil {
		return openPlan{}, err
	}
	op, err := fixture.NewOpener(rc)
	if err != nil {
		return openPlan{}, err
	}
	if op.DataDir() == "" {
		return openPlan{}, fixture.ErrNoDataDir
	}
	proc := fixture.ProcDir(op.DataDir())
	if err := os.MkdirAll(proc, 0o750); err != nil {
		return openPlan{}, err
	}
	dir, err := os.MkdirTemp(proc, "interchange-")
	if err != nil {
		return openPlan{}, err
	}
	return openPlan{op: op, spec: fixture.Spec{Generator: fixture.GenLDBC, Nodes: n, Degree: degree, Seed: seed, Target: fixture.Memory},
		seed: seed, n: n, degree: degree, dir: dir}, nil
}

// open opens the fixture and prepares every input: the int64-weight copy of
// the fixture graph, the codec input files and the bulk-import records. It is
// InterchangeOpen's measured body; the reference fingerprints are computed by
// (*state).verify after the clock stops, and the fixture graph is kept open
// until then. A failed open removes the plan's directory.
func open(ctx context.Context, p *openPlan) (*state, error) {
	fx, err := p.op.Open(ctx, p.spec)
	if err != nil {
		return nil, errors.Join(err, os.RemoveAll(p.dir))
	}
	g64, err := copyInto[float64, int64](ctx, lpgSource(fx.Graph()), fidFull)
	if err != nil {
		return nil, errors.Join(err, fx.Graph().Close(), os.RemoveAll(p.dir))
	}
	s := &state{fx: fx, src: g64, dir: p.dir, verified: make(map[string]uint64), nodes: int64(g64.AdjList().Order()), edges: int64(g64.AdjList().Size())} //nolint:gosec // G115: counts
	ok := false
	defer func() {
		if !ok {
			_ = s.Close() // the open failed; its error is the one returned
		}
	}()
	for _, c := range []codec{codecCSV, codecGraphML, codecJSONL} {
		var buf bytes.Buffer
		if err := encode(&buf, c, g64); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(s.dir, c.file), buf.Bytes(), 0o600); err != nil {
			return nil, err
		}
	}
	if err := s.bulkRecords(p.seed, p.n, p.degree); err != nil {
		return nil, err
	}
	ok = true
	return s, nil
}

// verify computes the reference fingerprints every later check compares
// against, outside the timed region: it verifies the fixture and annotates its
// fingerprint (fixture.VerifyRun), requires the full-fidelity copy of the
// fixture graph to reproduce it, fingerprints the node and edge fidelities,
// builds the bulk-import reference graph through the lpg write API and
// fingerprints it. It then closes the fixture graph and returns
// InterchangeOpen's digest.
func (s *state) verify(ctx context.Context, rc *perf.RunContext) (uint64, error) {
	fx := s.fx
	if fx == nil {
		return 0, fmt.Errorf("%w: the fixture graph is already closed", ErrVerify)
	}
	err := func() error {
		if err := fixture.VerifyRun(rc, fx); err != nil {
			return err
		}
		srcF := lpgSource(fx.Graph())
		full, err := fingerprint(ctx, srcF, fidFull)
		if err != nil {
			return err
		}
		if full != fx.Fingerprint().Logical {
			return fmt.Errorf("%w: the full-fidelity copy reads %016x, the fixture %016x", ErrVerify, full, fx.Fingerprint().Logical)
		}
		if s.fpNodes, err = fingerprint(ctx, srcF, fidNodes); err != nil {
			return err
		}
		if s.fpEdges, err = fingerprint(ctx, srcF, fidEdges); err != nil {
			return err
		}
		ref, err := s.reference(ctx)
		if err != nil {
			return err
		}
		s.bulkFP, err = fixture.Logical(ref)
		return errors.Join(err, ref.Close())
	}()
	s.fx = nil
	if err := errors.Join(err, fx.Graph().Close()); err != nil {
		return 0, err
	}
	return s.fpNodes ^ mix(s.fpEdges) ^ mix(mix(s.bulkFP)), nil
}

// encode writes g in codec c.
func encode(w io.Writer, c codec, g *lpg.Graph[string, int64]) error {
	var err error
	switch c {
	case codecCSV:
		_, err = csv.Write(w, g.AdjList(), csv.DefaultOptions())
	case codecGraphML:
		err = graphml.WriteWithProps(w, g)
	case codecJSONL:
		_, err = jsonl.WriteWithProps(w, g)
	default:
		err = dot.Write(w, g.AdjList())
	}
	return err
}

// decoded is what a reader produced: an adjacency list and, for a labelled
// property graph, the graph that owns it.
type decoded struct {
	src source[int64]
	n   int
}

func (d decoded) close() error {
	if d.src.g != nil {
		return d.src.g.Close()
	}
	return nil
}

// decode reads a document of codec c.
func decode(ctx context.Context, r io.Reader, c codec) (decoded, error) {
	switch c {
	case codecCSV:
		a, n, err := csv.ReadIntoCtx(ctx, r, csv.DefaultOptions())
		return decoded{src: source[int64]{adj: a}, n: n}, err
	case codecGraphML:
		g, n, err := graphml.ReadWithPropsCtx(ctx, r)
		if err != nil {
			return decoded{}, err
		}
		return decoded{src: lpgSource(g), n: n}, nil
	default:
		g, n, err := jsonl.ReadWithPropsCtx(ctx, r, adjlist.Config{})
		if err != nil {
			return decoded{}, err
		}
		return decoded{src: lpgSource(g), n: n}, nil
	}
}

// check requires a decoded graph to reproduce the source fingerprint of its
// codec's fidelity.
func (s *state) check(ctx context.Context, name string, d decoded, c codec) error {
	fp, err := fingerprint(ctx, d.src, c.fid)
	if err != nil {
		return err
	}
	if want := s.expected(c); fp != want {
		return fmt.Errorf("%w: %s round trip reads %016x, source %016x", ErrVerify, name, fp, want)
	}
	return nil
}

// bulkRecords draws the bulk-import records from the node and edge feeds;
// (*state).verify fingerprints the reference graph built from them.
func (s *state) bulkRecords(seed uint64, n, degree int) error {
	nf, err := feed.NewNodes(seed, &feed.NodeSpec{KeyPrefix: "p", Labels: []string{"Person", "City"}, Props: []string{"age", "score"}, PropMax: 1000, Count: int64(n)})
	if err != nil {
		return err
	}
	ef, err := feed.NewEdges(seed, bits.Len(uint(n))-1, int64(n*degree))
	if err != nil {
		return err
	}
	s.bulkNodes = make([]bulkimport.Node, 0, n)
	for {
		item, err := nf.Next(0)
		if errors.Is(err, perf.ErrExhausted) {
			break
		}
		if err != nil {
			return err
		}
		props := make(map[string]lpg.PropertyValue, len(item.Props))
		for _, p := range item.Props {
			props[p.Name] = lpg.Int64Value(p.Value)
		}
		s.bulkNodes = append(s.bulkNodes, bulkimport.Node{Key: item.Key, Labels: []string{item.Label}, Properties: props})
	}
	s.bulkEdges = make([]bulkimport.Edge[float64], 0, n*degree)
	for {
		e, err := ef.Next(0)
		if errors.Is(err, perf.ErrExhausted) {
			break
		}
		if err != nil {
			return err
		}
		s.bulkEdges = append(s.bulkEdges, bulkimport.Edge[float64]{
			Src: "p" + strconv.FormatUint(e.Src, 10), Dst: "p" + strconv.FormatUint(e.Dst, 10), Type: "LINK", Weight: 1,
			Properties: map[string]lpg.PropertyValue{"rank": lpg.Int64Value(int64(e.Src ^ e.Dst))}, //nolint:gosec // G115: bit pattern
		})
	}
	return nil
}

// reference builds the bulk records through the lpg write API.
func (s *state) reference(ctx context.Context) (*lpg.Graph[string, float64], error) {
	g := lpg.New[string, float64](adjlist.Config{})
	err := g.ApplyVersionedCtx(ctx, func(tx lpg.WriteTx) error {
		wv := g.Writer(tx)
		err := func() error {
			for _, nd := range s.bulkNodes {
				if err := wv.AddNode(nd.Key); err != nil {
					return err
				}
				for _, l := range nd.Labels {
					if err := wv.SetNodeLabel(nd.Key, l); err != nil {
						return err
					}
				}
				for k, v := range nd.Properties {
					if err := wv.SetNodeProperty(nd.Key, k, v); err != nil {
						return err
					}
				}
			}
			for _, e := range s.bulkEdges {
				h, err := wv.AddEdgeH(e.Src, e.Dst, e.Weight)
				if err != nil {
					return err
				}
				if err := wv.SetEdgeLabelByHandle(e.Src, e.Dst, h, e.Type); err != nil {
					return err
				}
				for k, v := range e.Properties {
					if err := wv.SetEdgePropertyByHandle(e.Src, e.Dst, h, k, v); err != nil {
						return err
					}
				}
			}
			return tx.Err()
		}()
		if err != nil {
			tx.Abandon()
		}
		return err
	})
	if err != nil {
		return nil, errors.Join(err, g.Close())
	}
	return g, nil
}

// task adapts closures to perf.Task; nil setup and teardown do nothing.
type task struct {
	setup func(context.Context, *perf.RunContext) error
	do    func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error)
	// verify, when non-nil, digests the output after the clock stops
	// (perf.Verifier); nil keeps Do's digest.
	verify   func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error)
	teardown func(context.Context, *perf.RunContext, perf.Result) error
}

var _ perf.Verifier = (*task)(nil)

func (t *task) Verify(ctx context.Context, rc *perf.RunContext, w perf.Worker, res perf.Result) (uint64, error) {
	if t.verify == nil {
		return res.Digest, nil
	}
	return t.verify(ctx, rc, w, res)
}

func (t *task) Setup(ctx context.Context, rc *perf.RunContext) error {
	if t.setup == nil {
		return nil
	}
	return t.setup(ctx, rc)
}

func (t *task) Do(ctx context.Context, rc *perf.RunContext, w perf.Worker) (perf.Result, error) {
	return t.do(ctx, rc, w)
}

func (t *task) Teardown(ctx context.Context, rc *perf.RunContext, res perf.Result) error {
	if t.teardown == nil {
		return nil
	}
	return t.teardown(ctx, rc, res)
}

// family holds the state key of one registry.
type family struct {
	key perf.StateKey[*state]
}

func (f *family) get(rc *perf.RunContext) (*state, error) {
	s, ok := f.key.Get(rc)
	if !ok {
		return nil, ErrNoState
	}
	return s, nil
}

// annotate records bytes and records per execution of a task.
func annotate(rc *perf.RunContext, name string, size int, records int64) error {
	return rc.Annotate("interchange/"+name, map[string]int64{"bytes": int64(size), "records": records})
}

// Register declares the family's property and task types.
func Register(reg *perf.Registry) error {
	f := &family{key: perf.NewStateKey[*state]("interchange.fixture")}
	errs := make([]error, 0, 10)
	errs = append(errs,
		reg.Register(&perf.TaskType{
			Name: "InterchangeOpen", Unit: "record", Fixture: true, Packages: []string{"bench/perf/fixture", "graph/io/csv", "graph/io/graphml", "graph/io/jsonl"},
			Params: []perf.ParamSpec{{Name: "degree", Kind: perf.KindInt, Default: "4", Doc: "KNOWS per Person"}},
			New:    f.newOpen,
		}),
		reg.Register(&perf.TaskType{Name: "BulkImport", Unit: "record", Packages: []string{"store/bulkimport"}, New: f.newBulkImport}),
		reg.Register(&perf.TaskType{Name: "DOTWrite", Unit: "record", Packages: []string{"graph/io/dot"}, New: f.newDOTWrite}),
	)
	for _, c := range []struct {
		name string
		pkg  string
		c    codec
	}{
		{"CSV", "graph/io/csv", codecCSV},
		{"GraphML", "graph/io/graphml", codecGraphML},
		{"JSONL", "graph/io/jsonl", codecJSONL},
	} {
		errs = append(errs,
			reg.Register(&perf.TaskType{Name: c.name + "Write", Unit: "record", Packages: []string{c.pkg}, New: f.newWrite(c.name+"Write", c.c)}),
			reg.Register(&perf.TaskType{Name: c.name + "Read", Unit: "record", Packages: []string{c.pkg}, New: f.newRead(c.name+"Read", c.c)}),
		)
	}
	return errors.Join(errs...)
}

func (f *family) newOpen(p perf.Params) (perf.Task, error) {
	degree, err := p.Int("degree")
	if err != nil {
		return nil, err
	}
	if degree < 1 {
		return nil, fmt.Errorf("interchange: degree must be >= 1, got %d", degree)
	}
	// Setup reads the properties and creates the input directory; Do opens
	// the fixture and writes the inputs; verify computes the references.
	var plan openPlan
	return &task{setup: func(_ context.Context, rc *perf.RunContext) error {
		scale, err := rc.PropStr(perf.PropScale)
		if err != nil {
			return err
		}
		n, err := scaleNodes(scale)
		if err != nil {
			return err
		}
		plan, err = planOpen(rc, n, int(degree))
		return err
	}, do: func(ctx context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
		s, err := open(ctx, &plan)
		if err != nil {
			return perf.Result{}, err
		}
		if err := f.key.Put(rc, s); err != nil {
			return perf.Result{}, errors.Join(err, s.Close())
		}
		return perf.Result{Count: s.nodes + s.edges}, nil
	}, verify: func(ctx context.Context, rc *perf.RunContext, _ perf.Worker, _ perf.Result) (uint64, error) {
		s, err := f.get(rc)
		if err != nil {
			return 0, err
		}
		return s.verify(ctx, rc)
	}}, nil
}

// newWrite encodes the source graph into a reused memory buffer; Teardown
// reads each distinct output back once and checks the fingerprint.
func (f *family) newWrite(name string, c codec) func(perf.Params) (perf.Task, error) {
	return func(perf.Params) (perf.Task, error) {
		var s *state
		var buf bytes.Buffer
		var n int64
		return &task{
			// Setup empties the buffer and counts the records; Do is the
			// encode alone.
			setup: func(_ context.Context, rc *perf.RunContext) (err error) {
				if s, err = f.get(rc); err != nil {
					return err
				}
				buf.Reset()
				n = s.records(c)
				return nil
			},
			do: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
				if err := encode(&buf, c, s.src); err != nil {
					return perf.Result{}, err
				}
				return perf.Result{Count: n}, nil
			},
			verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
				return bufDigest(buf.Bytes()), nil
			},
			teardown: func(ctx context.Context, rc *perf.RunContext, res perf.Result) error {
				first, err := s.once(name, res.Digest)
				if err != nil || !first {
					return err
				}
				d, err := decode(ctx, bytes.NewReader(buf.Bytes()), c)
				if err != nil {
					return fmt.Errorf("%w: %s output does not decode: %w", ErrVerify, name, err)
				}
				return errors.Join(s.check(ctx, name, d, c), d.close(), annotate(rc, name, buf.Len(), s.records(c)))
			},
		}, nil
	}
}

// newRead decodes the setup file; Teardown checks the first decoded graph of
// each instance against the fingerprint and closes every one.
func (f *family) newRead(name string, c codec) func(perf.Params) (perf.Task, error) {
	return func(perf.Params) (perf.Task, error) {
		var s *state
		var last decoded
		var size, n int64
		var fh *os.File
		checked := false
		return &task{
			// Setup opens the file and reads its size and the record count;
			// Do is the decode alone; Verify digests the decoded graph and
			// Teardown closes the file, after the clock stops.
			setup: func(_ context.Context, rc *perf.RunContext) (err error) {
				if s, err = f.get(rc); err != nil {
					return err
				}
				if fh, err = os.Open(filepath.Join(s.dir, c.file)); err != nil {
					return err
				}
				fi, err := fh.Stat()
				if err != nil {
					return errors.Join(err, fh.Close())
				}
				size, n = fi.Size(), s.records(c)
				return nil
			},
			do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
				var err error
				if last, err = decode(ctx, fh, c); err != nil {
					return perf.Result{}, err
				}
				return perf.Result{Count: n}, nil
			},
			verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
				return mix(uint64(last.n)<<32 ^ last.src.adj.Order() ^ uint64(size)<<20), nil //nolint:gosec // G115: counts
			},
			teardown: func(ctx context.Context, rc *perf.RunContext, res perf.Result) error {
				cerr := fh.Close()
				fh = nil
				d := last
				last = decoded{}
				if d.src.adj == nil {
					return errors.Join(cerr, d.close())
				}
				var errs []error
				if first, err := s.once(name, res.Digest); err != nil {
					errs = append(errs, err)
				} else if first || !checked {
					checked = true
					errs = append(errs, s.check(ctx, name, d, c), annotate(rc, name, int(size), s.records(c)))
				}
				return errors.Join(append(errs, cerr, d.close())...)
			},
		}, nil
	}
}

// newDOTWrite encodes the source adjacency as DOT; its output must be
// byte-identical in every execution (DOT has no reader to round-trip through).
func (f *family) newDOTWrite(perf.Params) (perf.Task, error) {
	var s *state
	var buf bytes.Buffer
	return &task{
		setup: func(_ context.Context, rc *perf.RunContext) (err error) {
			s, err = f.get(rc)
			return err
		},
		do: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
			buf.Reset()
			if err := dot.Write(&buf, s.src.AdjList()); err != nil {
				return perf.Result{}, err
			}
			return perf.Result{Count: s.edges}, nil
		},
		verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
			return bufDigest(buf.Bytes()), nil
		},
		teardown: func(_ context.Context, rc *perf.RunContext, res perf.Result) error {
			first, err := s.once("DOTWrite", res.Digest)
			if err != nil || !first {
				return err
			}
			if !bytes.HasPrefix(buf.Bytes(), []byte("digraph")) {
				return fmt.Errorf("%w: DOTWrite output does not start with \"digraph\"", ErrVerify)
			}
			return annotate(rc, "DOTWrite", buf.Len(), s.edges)
		},
	}, nil
}

// newBulkImport imports the feed records into a fresh store under the data
// directory: build, finish and publish are timed. Teardown reopens the store,
// requires the reference fingerprint, and erases it.
func (f *family) newBulkImport(perf.Params) (perf.Task, error) {
	var s *state
	var dir string
	var bst bulkimport.Stats
	return &task{
		setup: func(_ context.Context, rc *perf.RunContext) (err error) {
			if s, err = f.get(rc); err != nil {
				return err
			}
			dir = filepath.Join(s.dir, "bulk-"+strconv.FormatInt(s.bulkSeq.Add(1), 10))
			return nil
		},
		do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
			b := bulkimport.New[float64](bulkimport.Options{ExpectNodes: len(s.bulkNodes)})
			if err := errors.Join(b.AddNodes(s.bulkNodes), b.AddEdges(s.bulkEdges)); err != nil {
				return perf.Result{}, errors.Join(err, b.Graph().Close())
			}
			st, err := b.Finish()
			if err != nil {
				return perf.Result{}, errors.Join(err, b.Graph().Close())
			}
			_, err = bulkimport.Publish(ctx, dir, b)
			if err := errors.Join(err, b.Graph().Close()); err != nil {
				return perf.Result{}, err
			}
			bst = st
			return perf.Result{Count: int64(len(s.bulkNodes) + len(s.bulkEdges))}, nil
		},
		verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
			return mix(uint64(bst.Nodes)<<32^uint64(bst.Edges)) ^ mix(uint64(bst.NodeRecords)), nil //nolint:gosec // G115: counts
		},
		teardown: func(ctx context.Context, rc *perf.RunContext, _ perf.Result) error {
			defer os.RemoveAll(dir) //nolint:errcheck // best-effort removal of a verified store; the proc dir is removed at run end
			o, err := store.OpenCtx(ctx, dir, store.Options[string, float64]{Codec: txn.NewStringCodec()})
			if err != nil {
				return fmt.Errorf("%w: reopen bulk import: %w", ErrVerify, err)
			}
			fp, err := fixture.Logical(o.Graph())
			if err := errors.Join(err, o.Close()); err != nil {
				return err
			}
			if fp != s.bulkFP {
				return fmt.Errorf("%w: bulk import reopened %016x, reference %016x", ErrVerify, fp, s.bulkFP)
			}
			if first, err := s.once("BulkImport", fp); err != nil || !first {
				return err
			}
			return annotate(rc, "BulkImport", dirSize(dir), int64(len(s.bulkNodes)+len(s.bulkEdges)))
		},
	}, nil
}

// dirSize returns the bytes of the regular files under dir (0 on error).
func dirSize(dir string) int {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error { // a size for an annotation: a walk error leaves a partial sum
		if err != nil || d.IsDir() {
			return err
		}
		if fi, err := d.Info(); err == nil {
			n += fi.Size()
		}
		return nil
	})
	return int(n)
}
