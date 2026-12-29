// Package interchange is the benchmark task family of bulk import and the
// graph interchange codecs on the paged engine (sprint 382, D571): the paged
// bulk builder (store/bulk) and graph/io/{csv, dot, graphml, jsonl}, whose
// writers read a paged store through kernel cursors at one snapshot and whose
// readers build a new paged store through the bulk builder.
//
// Responsibility: measure how fast GoGraph exchanges a graph with the outside
// world, counted in records (the nodes and edges a codec carries), and prove
// every path by a round trip. InterchangeOpen bulk-loads the records of a
// deterministic LDBC-shaped fixture (bench/perf/fixture.Records) into a paged
// store with int64 weights, the codecs' weight type, and writes the read
// inputs under the process's private data directory (fixture.ProcDir),
// outside the timed region of the codec tasks (Lucene §11 #7,
// BT/tasks/WriteLineDocTask.java, conf/createLineFile.alg); its own unmeasured
// Verify computes the reference fingerprints from the records. A write task
// encodes into memory; a read task builds a store from the setup file;
// Teardown then reads the output back and requires the records' fingerprint,
// projected to what the codec carries (fidelity), to be reproduced (Lucene §11
// #19). The cmd/gograph-import wrapper is out of scope.
//
// Throughput in bytes: perf.Record has no extra-metric column, so every task
// records its bytes and records per execution as the run annotation
// "interchange/<Task>"; bytes/s is rec/s × bytes / records.
//
// Concurrency: task instances are per worker (perf.Task) and own their
// buffers and store directories; the run state is shared through the
// RunContext and is read-only after InterchangeOpen except for the
// verified-digest set, which a mutex guards. The source store is safe for
// concurrent reads.
package interchange

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"math"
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
	gcodec "github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/csv"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/dot"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/graphml"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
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

// ---- content and fingerprints ------------------------------------------------

// cNode and cEdge are the logical content a fingerprint hashes: a node by its
// key, a relationship by its endpoint keys.
type cNode struct {
	key    string
	labels []string
	props  map[string]lpg.PropertyValue
}

type cEdge struct {
	src, dst, typ string
	w             int64
	props         map[string]lpg.PropertyValue
}

// content is a graph's logical content.
type content struct {
	nodes []cNode
	edges []cEdge
}

// fromRecords is the content of fixture records with int64 weights (the
// int64 copy InterchangeOpen builds).
func fromRecords(nodes []fixture.Node, edges []fixture.Edge) content {
	c := content{nodes: make([]cNode, len(nodes)), edges: make([]cEdge, len(edges))}
	for i, n := range nodes {
		labels := slices.Clone(n.Labels)
		slices.Sort(labels)
		c.nodes[i] = cNode{key: n.Key, labels: slices.Compact(labels), props: n.Properties}
	}
	for i, e := range edges {
		c.edges[i] = cEdge{src: e.Src, dst: e.Dst, typ: e.Type, w: int64(e.Weight), props: e.Properties}
	}
	return c
}

// fingerprint hashes the part fid selects of c, independent of order: with
// isolated, every node with its labels and properties as nodeLabels and
// nodeProps select; without, the endpoint keys of the relationships only;
// then every relationship (endpoints, weight, and its type and properties as
// edgeLabels and edgeProps select). The digest is the sum of a SHA-256 prefix
// per element plus the element counts.
func fingerprint(c content, fid fidelity) (uint64, error) {
	var sum uint64
	var buf []byte
	add := func(b []byte) {
		h := sha256.Sum256(b)
		sum += binary.BigEndian.Uint64(h[:8])
	}
	var nodes uint64
	if fid.isolated {
		for _, n := range c.nodes {
			buf = appendStr(buf[:0], "N")
			buf = appendStr(buf, n.key)
			if fid.nodeLabels {
				for _, l := range n.labels {
					buf = appendStr(buf, l)
				}
			}
			if fid.nodeProps {
				var err error
				if buf, err = appendProps(buf, n.props); err != nil {
					return 0, err
				}
			}
			add(buf)
			nodes++
		}
	} else {
		seen := make(map[string]struct{}, 2*len(c.edges))
		for _, e := range c.edges {
			for _, k := range []string{e.src, e.dst} {
				if _, ok := seen[k]; !ok {
					seen[k] = struct{}{}
					add(appendStr(appendStr(buf[:0], "N"), k))
					nodes++
				}
			}
		}
	}
	for _, e := range c.edges {
		buf = appendStr(buf[:0], "E")
		buf = appendStr(buf, e.src)
		buf = appendStr(buf, e.dst)
		buf = binary.BigEndian.AppendUint64(buf, uint64(e.w)) //nolint:gosec // G115: bit pattern
		if fid.edgeLabels {
			buf = appendStr(buf, e.typ)
		}
		if fid.edgeProps {
			var err error
			if buf, err = appendProps(buf, e.props); err != nil {
				return 0, err
			}
		}
		add(buf)
	}
	return mix(sum ^ nodes<<40 ^ uint64(len(c.edges))), nil
}

func appendStr(b []byte, s string) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(len(s))) //nolint:gosec // G115: fixture strings are short
	return append(b, s...)
}

func appendProps(b []byte, props map[string]lpg.PropertyValue) ([]byte, error) {
	for _, k := range slices.Sorted(maps.Keys(props)) {
		v := props[k]
		b = appendStr(b, k)
		b = append(b, byte(v.Kind()))
		switch v.Kind() {
		case lpg.PropString:
			x, _ := v.String()
			b = appendStr(b, x)
		case lpg.PropInt64:
			x, _ := v.Int64()
			b = binary.BigEndian.AppendUint64(b, uint64(x)) //nolint:gosec // G115: bit pattern
		case lpg.PropFloat64:
			x, _ := v.Float64()
			b = binary.BigEndian.AppendUint64(b, math.Float64bits(x))
		case lpg.PropBool:
			x, _ := v.Bool()
			if x {
				b = append(b, 1)
			} else {
				b = append(b, 0)
			}
		default:
			return nil, fmt.Errorf("interchange: property %q has kind %d, which the fixtures do not generate", k, v.Kind())
		}
	}
	return b, nil
}

// scan reads the content of a paged store at one snapshot through the kernel
// cursors: every node (user key, labels, properties) and every relationship
// (endpoint keys, type, int64 weight, properties).
func scan(ctx context.Context, pg *paged.Graph[string, int64]) (content, error) {
	gv, err := pg.View(ctx)
	if err != nil {
		return content{}, err
	}
	defer gv.Close()
	v, ok := gv.(*paged.ReadView[string, int64])
	if !ok {
		return content{}, fmt.Errorf("interchange: paged view is %T", gv)
	}
	k, snap, tokens, keys := v.PagedKernel(), v.PagedSnapshot(), v.PagedTokens(), pg.UserKeys()
	names := map[record.TokenKind]map[uint32]string{}
	name := func(kind record.TokenKind, id uint32) (string, error) {
		m := names[kind]
		if m == nil {
			m = map[uint32]string{}
			names[kind] = m
		}
		if s, ok := m[id]; ok {
			return s, nil
		}
		s, ok, err := tokens.Resolve(ctx, kind, id)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", fmt.Errorf("interchange: unknown %s token %d", kind, id)
		}
		m[id] = s
		return s, nil
	}
	pc := k.PropertyCursor()
	defer pc.Close()
	readProps := func() (map[string]lpg.PropertyValue, error) {
		out := map[string]lpg.PropertyValue{}
		for pc.Next() {
			key, err := name(record.TokenPropKey, pc.Key())
			if err != nil {
				return nil, err
			}
			if out[key], err = pc.Value(); err != nil {
				return nil, err
			}
		}
		return out, pc.Err()
	}
	var c content
	keyOf := map[uint64]string{}
	nc := k.NodeCursor()
	defer nc.Close()
	var lids []uint32
	for nc.Scan(ctx, snap, 0, 0); nc.Next(); {
		id := nc.ID()
		key, ok, err := keys.KeyOf(ctx, id)
		if err != nil {
			return content{}, err
		}
		if !ok {
			return content{}, fmt.Errorf("interchange: node %d has no key", id)
		}
		if lids, err = nc.Labels(lids[:0]); err != nil {
			return content{}, err
		}
		labels := make([]string, 0, len(lids))
		for _, l := range lids {
			s, err := name(record.TokenLabel, l)
			if err != nil {
				return content{}, err
			}
			labels = append(labels, s)
		}
		slices.Sort(labels)
		if err := nc.Properties(pc); err != nil {
			return content{}, err
		}
		props, err := readProps()
		if err != nil {
			return content{}, err
		}
		keyOf[id] = key
		c.nodes = append(c.nodes, cNode{key: key, labels: labels, props: props})
	}
	if err := nc.Err(); err != nil {
		return content{}, err
	}
	wc := txn.NewInt64WeightCodec()
	rc := k.RelCursor()
	defer rc.Close()
	for rc.Scan(ctx, snap, 0, 0); rc.Next(); {
		typ, err := name(record.TokenRelType, rc.Type())
		if err != nil {
			return content{}, err
		}
		var w int64
		if wb := rc.Weight(); len(wb) > 0 {
			if w, _, err = wc.Decode(wb); err != nil {
				return content{}, err
			}
		}
		if err := rc.Properties(pc); err != nil {
			return content{}, err
		}
		props, err := readProps()
		if err != nil {
			return content{}, err
		}
		c.edges = append(c.edges, cEdge{src: keyOf[rc.Source()], dst: keyOf[rc.Target()], typ: typ, w: w, props: props})
	}
	return c, rc.Err()
}

// ---- stores -----------------------------------------------------------------

// int64Options are the options a codec store is opened with: string keys and
// int64 weights (the graph/io stores' codecs), no fsync (the stores are
// private to the run and deleted after it).
func int64Options() store.Options[string, int64] {
	return store.Options[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec()}
}

// openStore opens the paged store at dir with int64Options and no fsync.
func openStore(ctx context.Context, dir string) (*store.Opened[string, int64], error) {
	return store.OpenPagedCtx(ctx, dir, int64Options(), &paged.Options{NoSync: true})
}

// buildInt64 writes the records into a new paged store at dir with the paged
// bulk builder: string keys, int64 weights (int64(Edge.Weight)), node ids in
// record order, properties in key order.
func buildInt64(ctx context.Context, dir string, nodes []fixture.Node, edges []fixture.Edge) error {
	keys, weights := txn.NewStringCodec(), txn.NewInt64WeightCodec()
	enc, err := record.DetectWeightEncoding[int64](weights, record.WeightCopyDefault)
	if err != nil {
		return err
	}
	ids := make(map[string]uint64, len(nodes))
	for i, n := range nodes {
		ids[n.Key] = uint64(i) + 1
	}
	props := func(dst []bulk.Property, m map[string]lpg.PropertyValue) []bulk.Property {
		for _, k := range slices.Sorted(maps.Keys(m)) {
			dst = append(dst, bulk.Property{Key: k, Value: m[k]})
		}
		return dst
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
				bn = bulk.Node{Key: kb, Labels: n.Labels, Props: props(bn.Props[:0], n.Properties)}
				if !yield(&bn, nil) {
					return
				}
			}
		},
		Rels: func(yield func(*bulk.Rel, error) bool) {
			var br bulk.Rel
			var wb []byte
			for _, e := range edges {
				var err error
				if wb, err = weights.Encode(wb[:0], int64(e.Weight)); err != nil {
					yield(nil, err)
					return
				}
				br = bulk.Rel{Type: e.Type, Weight: wb, Props: props(br.Props[:0], e.Properties), Src: ids[e.Src], Dst: ids[e.Dst]}
				if !yield(&br, nil) {
					return
				}
			}
		},
	}
	_, err = bulk.Build(ctx, dir, in, bulk.BuildOptions{Weight: enc, Codecs: pagefile.CodecNames{Key: gcodec.Name(keys), Weight: gcodec.Name(weights)}})
	return err
}

// state is the run state. Safe for concurrent use (see the package
// documentation).
type state struct {
	src     *store.Opened[string, int64]
	recs    content
	dir     string
	nodes   int64
	edges   int64
	fpNodes uint64
	fpEdges uint64

	bulkNodes []fixture.Node
	bulkEdges []fixture.Edge
	bulkFP    uint64
	seq       atomic.Int64 // store directories allocated

	mu       sync.Mutex
	verified map[string]uint64
}

// pg returns the source store's paged graph.
func (s *state) pg() *paged.Graph[string, int64] { return s.src.Paged() }

// newDir returns a fresh directory path under the state's directory.
func (s *state) newDir(prefix string) string {
	return filepath.Join(s.dir, prefix+"-"+strconv.FormatInt(s.seq.Add(1), 10))
}

// Close closes the source store and removes the input files.
func (s *state) Close() error {
	return errors.Join(s.src.Close(), os.RemoveAll(s.dir))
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
// fixture spec, the seed and size of the bulk-import feeds, and the private
// input directory.
type openPlan struct {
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
	dataDir, err := rc.PropStr(fixture.PropDataDir)
	if err != nil {
		return openPlan{}, err
	}
	if dataDir == "" {
		return openPlan{}, fixture.ErrNoDataDir
	}
	proc := fixture.ProcDir(dataDir)
	if err := os.MkdirAll(proc, 0o750); err != nil {
		return openPlan{}, err
	}
	dir, err := os.MkdirTemp(proc, "interchange-")
	if err != nil {
		return openPlan{}, err
	}
	return openPlan{spec: fixture.Spec{Generator: fixture.GenLDBC, Nodes: n, Degree: degree, Seed: seed, Target: fixture.Store},
		seed: seed, n: n, degree: degree, dir: dir}, nil
}

// open generates the fixture records, bulk-loads their int64-weight copy into
// the source store and prepares every input: the codec input files and the
// bulk-import records. It is InterchangeOpen's measured body; the reference
// fingerprints are computed by (*state).verify after the clock stops. A
// failed open removes the plan's directory.
func open(ctx context.Context, p *openPlan) (*state, error) {
	nodes, edges, err := fixture.Records(p.spec)
	if err != nil {
		return nil, errors.Join(err, os.RemoveAll(p.dir))
	}
	srcDir := filepath.Join(p.dir, "src")
	if err := buildInt64(ctx, srcDir, nodes, edges); err != nil {
		return nil, errors.Join(err, os.RemoveAll(p.dir))
	}
	o, err := openStore(ctx, srcDir)
	if err != nil {
		return nil, errors.Join(err, os.RemoveAll(p.dir))
	}
	s := &state{src: o, recs: fromRecords(nodes, edges), dir: p.dir, verified: make(map[string]uint64),
		nodes: int64(len(nodes)), edges: int64(len(edges))}
	ok := false
	defer func() {
		if !ok {
			_ = s.Close() // the open failed; its error is the one returned
		}
	}()
	for _, c := range []codec{codecCSV, codecGraphML, codecJSONL} {
		var buf bytes.Buffer
		if err := encode(ctx, &buf, c, s.pg()); err != nil {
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
// against, outside the timed region: the node and edge fidelities of the
// generated records; the full-fidelity fingerprint of the source store, which
// must equal the records'; and the logical fingerprint of the bulk-import
// records built through the paged transaction API. It returns
// InterchangeOpen's digest.
func (s *state) verify(ctx context.Context) (uint64, error) {
	full, err := fingerprint(s.recs, fidFull)
	if err != nil {
		return 0, err
	}
	got, err := scan(ctx, s.pg())
	if err != nil {
		return 0, err
	}
	stored, err := fingerprint(got, fidFull)
	if err != nil {
		return 0, err
	}
	if stored != full {
		return 0, fmt.Errorf("%w: the source store reads %016x, its records %016x", ErrVerify, stored, full)
	}
	if s.fpNodes, err = fingerprint(s.recs, fidNodes); err != nil {
		return 0, err
	}
	if s.fpEdges, err = fingerprint(s.recs, fidEdges); err != nil {
		return 0, err
	}
	if s.bulkFP, err = s.reference(ctx); err != nil {
		return 0, err
	}
	return s.fpNodes ^ mix(s.fpEdges) ^ mix(mix(s.bulkFP)), nil
}

// encode writes the store g in codec c (the paged graph/io writers).
func encode(ctx context.Context, w io.Writer, c codec, g *paged.Graph[string, int64]) error {
	var err error
	switch c {
	case codecCSV:
		opts := csv.DefaultOptions()
		opts.AllowLoss = true // the measure is the rows
		_, err = csv.WriteStoreCtx(ctx, w, g, opts)
	case codecGraphML:
		err = graphml.WriteStoreWithPropsCtx(ctx, w, g)
	case codecJSONL:
		_, err = jsonl.WriteStoreWithPropsCtx(ctx, w, g)
	default:
		err = dot.WriteStoreCtx(ctx, w, g, dot.Options{AllowLoss: true})
	}
	return err
}

// decode builds a new paged store at dir from a document of codec c (the
// paged graph/io readers, store/bulk.Build) and returns the rows read.
func decode(ctx context.Context, r io.Reader, c codec, dir string) (int, error) {
	switch c {
	case codecCSV:
		return csv.BuildStore(ctx, r, dir, csv.DefaultOptions())
	case codecGraphML:
		return graphml.BuildStore(ctx, r, dir, graphml.DefaultMaxBytes)
	default:
		return jsonl.BuildStore(ctx, r, dir, jsonl.DefaultMaxBytes)
	}
}

// check opens the store a reader built at dir and requires it to reproduce
// the source fingerprint of its codec's fidelity; the store is closed and
// removed.
func (s *state) check(ctx context.Context, name, dir string, c codec) error {
	defer os.RemoveAll(dir) //nolint:errcheck // best-effort removal of a checked store; the proc dir is removed at run end
	o, err := openStore(ctx, dir)
	if err != nil {
		return fmt.Errorf("%w: %s: open the decoded store: %w", ErrVerify, name, err)
	}
	got, err := scan(ctx, o.Paged())
	if err := errors.Join(err, o.Close()); err != nil {
		return err
	}
	fp, err := fingerprint(got, c.fid)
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
	s.bulkNodes = make([]fixture.Node, 0, n)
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
		s.bulkNodes = append(s.bulkNodes, fixture.Node{Key: item.Key, Labels: []string{item.Label}, Properties: props})
	}
	s.bulkEdges = make([]fixture.Edge, 0, n*degree)
	for {
		e, err := ef.Next(0)
		if errors.Is(err, perf.ErrExhausted) {
			break
		}
		if err != nil {
			return err
		}
		s.bulkEdges = append(s.bulkEdges, fixture.Edge{
			Src: "p" + strconv.FormatUint(e.Src, 10), Dst: "p" + strconv.FormatUint(e.Dst, 10), Type: "LINK", Weight: 1,
			Properties: map[string]lpg.PropertyValue{"rank": lpg.Int64Value(int64(e.Src ^ e.Dst))}, //nolint:gosec // G115: bit pattern
		})
	}
	return nil
}

// reference builds the bulk records through the paged transaction API in a
// fresh in-memory paged graph (one transaction) and returns its logical
// fingerprint (fixture.Logical): the reference BulkImport's store must equal.
func (s *state) reference(ctx context.Context) (uint64, error) {
	g, err := fixture.NewStringGraph(ctx)
	if err != nil {
		return 0, err
	}
	err = fixture.PagedOf(g).Update(ctx, func(tx *paged.Tx[string, float64]) error {
		ids := make(map[string]uint64, len(s.bulkNodes))
		for _, nd := range s.bulkNodes {
			props := make([]paged.Property, 0, len(nd.Properties))
			for _, k := range slices.Sorted(maps.Keys(nd.Properties)) {
				props = append(props, paged.Property{Key: k, Value: nd.Properties[k]})
			}
			id, _, err := tx.CreateKeyedNode(ctx, nd.Key, nd.Labels, props)
			if err != nil {
				return err
			}
			ids[nd.Key] = id
		}
		for _, e := range s.bulkEdges {
			props := make([]paged.Property, 0, len(e.Properties))
			for _, k := range slices.Sorted(maps.Keys(e.Properties)) {
				props = append(props, paged.Property{Key: k, Value: e.Properties[k]})
			}
			if _, err := tx.CreateRel(ctx, ids[e.Src], ids[e.Dst], e.Type, e.Weight, props); err != nil {
				return err
			}
		}
		return nil
	})
	var fp uint64
	if err == nil {
		fp, err = fixture.Logical(g)
	}
	return fp, errors.Join(err, g.Close())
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

// Register declares the family's task types.
func Register(reg *perf.Registry) error {
	f := &family{key: perf.NewStateKey[*state]("interchange.fixture")}
	errs := make([]error, 0, 10)
	errs = append(errs,
		reg.Register(&perf.TaskType{
			Name: "InterchangeOpen", Unit: "record", Fixture: true, Packages: []string{"bench/perf/fixture", "store/bulk", "graph/io/csv", "graph/io/graphml", "graph/io/jsonl"},
			Params: []perf.ParamSpec{{Name: "degree", Kind: perf.KindInt, Default: "4", Doc: "KNOWS per Person"}},
			New:    f.newOpen,
		}),
		reg.Register(&perf.TaskType{Name: "BulkImport", Unit: "record", Packages: []string{"store/bulk"}, New: f.newBulkImport}),
		reg.Register(&perf.TaskType{Name: "DOTWrite", Unit: "record", Packages: []string{"graph/io/dot", "graph/io/internal/storeio", "graph/codec", "store/record"}, New: f.newDOTWrite}),
	)
	// Every format reaches the paged store through graph/io/internal/storeio
	// and encodes node keys with graph/codec; the property-typed formats
	// (GraphML, JSONL) also convert graph/lpg/value values (measured per task
	// with a coverage build, rmp #3592).
	for _, c := range []struct {
		name  string
		pkg   string
		c     codec
		extra []string
		read  []string // more of the read
	}{
		{"CSV", "graph/io/csv", codecCSV, nil, nil},
		{"GraphML", "graph/io/graphml", codecGraphML, []string{"graph/lpg/value"}, []string{"graph/io/internal/jsontext"}},
		{"JSONL", "graph/io/jsonl", codecJSONL, []string{"graph/lpg/value"}, []string{"graph/io/internal/jsontext"}},
	} {
		errs = append(errs,
			reg.Register(&perf.TaskType{Name: c.name + "Write", Unit: "record", Packages: slices.Concat([]string{c.pkg, "store/kernel", "graph/io/internal/storeio", "graph/codec", "store/record"}, c.extra), New: f.newWrite(c.name+"Write", c.c)}),
			reg.Register(&perf.TaskType{Name: c.name + "Read", Unit: "record", Packages: slices.Concat([]string{c.pkg, "store/bulk", "graph/io/internal/storeio", "graph/codec"}, c.extra, c.read), New: f.newRead(c.name+"Read", c.c)}),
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
	// Setup reads the properties and creates the input directory; Do builds
	// the source store and writes the inputs; verify computes the references.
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
		return s.verify(ctx)
	}}, nil
}

// newWrite encodes the source store into a reused memory buffer; Teardown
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
			do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
				if err := encode(ctx, &buf, c, s.pg()); err != nil {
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
				dir := s.newDir("check")
				if _, err := decode(ctx, bytes.NewReader(buf.Bytes()), c, dir); err != nil {
					return fmt.Errorf("%w: %s output does not decode: %w", ErrVerify, name, err)
				}
				return errors.Join(s.check(ctx, name, dir, c), annotate(rc, name, buf.Len(), s.records(c)))
			},
		}, nil
	}
}

// newRead builds a store from the setup file; Teardown checks the first built
// store of each instance against the fingerprint and removes every one.
func (f *family) newRead(name string, c codec) func(perf.Params) (perf.Task, error) {
	return func(perf.Params) (perf.Task, error) {
		var s *state
		var size, n int64
		var rows int
		var fh *os.File
		var dir string
		checked := false
		return &task{
			// Setup opens the file, reads its size and the record count and
			// picks a fresh store directory; Do is the build alone; Verify
			// digests the rows read and Teardown checks or removes the store
			// and closes the file, after the clock stops.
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
				size, n, dir = fi.Size(), s.records(c), s.newDir("read")
				return nil
			},
			do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
				var err error
				if rows, err = decode(ctx, fh, c, dir); err != nil {
					return perf.Result{}, err
				}
				return perf.Result{Count: n}, nil
			},
			verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
				return mix(uint64(rows)<<32 ^ uint64(size)), nil //nolint:gosec // G115: counts
			},
			teardown: func(ctx context.Context, rc *perf.RunContext, res perf.Result) error {
				cerr := fh.Close()
				fh = nil
				if rows == 0 {
					return errors.Join(cerr, os.RemoveAll(dir))
				}
				rows = 0
				var errs []error
				if first, err := s.once(name, res.Digest); err != nil {
					errs = append(errs, err, os.RemoveAll(dir))
				} else if first || !checked {
					checked = true
					errs = append(errs, s.check(ctx, name, dir, c), annotate(rc, name, int(size), s.records(c)))
				} else {
					errs = append(errs, os.RemoveAll(dir))
				}
				return errors.Join(append(errs, cerr)...)
			},
		}, nil
	}
}

// newDOTWrite encodes the source store as DOT; its output must be
// byte-identical in every execution (DOT has no reader to round-trip through).
func (f *family) newDOTWrite(perf.Params) (perf.Task, error) {
	var s *state
	var buf bytes.Buffer
	return &task{
		setup: func(_ context.Context, rc *perf.RunContext) (err error) {
			s, err = f.get(rc)
			return err
		},
		do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
			buf.Reset()
			if err := dot.WriteStoreCtx(ctx, &buf, s.pg(), dot.Options{AllowLoss: true}); err != nil {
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

// newBulkImport builds the feed records into a fresh paged store under the
// data directory with the paged bulk builder (fixture.Publish,
// store/bulk.Build): the whole build is timed. Teardown opens the store,
// requires the reference fingerprint, and erases it.
func (f *family) newBulkImport(perf.Params) (perf.Task, error) {
	var s *state
	var dir string
	return &task{
		setup: func(_ context.Context, rc *perf.RunContext) (err error) {
			if s, err = f.get(rc); err != nil {
				return err
			}
			dir = s.newDir("bulk")
			return nil
		},
		do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
			if err := fixture.Publish(ctx, dir, s.bulkNodes, s.bulkEdges); err != nil {
				return perf.Result{}, err
			}
			return perf.Result{Count: int64(len(s.bulkNodes) + len(s.bulkEdges))}, nil
		},
		verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
			return mix(uint64(len(s.bulkNodes))<<32 ^ uint64(len(s.bulkEdges))), nil
		},
		teardown: func(ctx context.Context, rc *perf.RunContext, _ perf.Result) error {
			defer os.RemoveAll(dir) //nolint:errcheck // best-effort removal of a verified store; the proc dir is removed at run end
			o, err := store.OpenPagedCtx(ctx, dir, fixture.StoreOptions(nil), &paged.Options{NoSync: true})
			if err != nil {
				return fmt.Errorf("%w: open bulk import: %w", ErrVerify, err)
			}
			fp, err := fixture.Logical(o.Graph())
			if err := errors.Join(err, o.Close()); err != nil {
				return err
			}
			if fp != s.bulkFP {
				return fmt.Errorf("%w: bulk import reads %016x, reference %016x", ErrVerify, fp, s.bulkFP)
			}
			size := dirSize(dir)
			if first, err := s.once("BulkImport", fp); err != nil || !first {
				return err
			}
			return annotate(rc, "BulkImport", size, int64(len(s.bulkNodes)+len(s.bulkEdges)))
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
