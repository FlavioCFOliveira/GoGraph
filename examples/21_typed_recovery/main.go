// Example 21_typed_recovery — durable recovery of a typed
// (int64, float64) graph through the generic store.OpenPaged[N, W] path.
//
// It builds a seeded, scale-parametrised weighted routing network with
// numeric station IDs (int64) and real-valued edge distances (float64),
// commits it through the typed txn.Store of a paged store, closes the store
// (final checkpoint), then reopens it from disk via store.OpenPagedCtx
// instantiated with the matching codec pair — the reopen recovers the WAL tail
// after the checkpoint. It then proves the round-trip preserved the data and
// reports the evidence that matters for a persistence subject — on-disk
// bytes, recovery wall-clock and work, and live heap before versus after the
// reopen.
//
// # Model
//
//	(:STATION|:HUB {name, zone, elevation_m})           // numeric int64 id
//	(:STATION|:HUB)-[:HIGHWAY|:REGIONAL|:LOCAL          // road class
//	    {distance_km, lanes, toll}]->(:STATION|:HUB)    // float64 weight
//
// Every node is an int64 key drawn from a fixed base; a fraction of the
// nodes are promoted to :HUB and the rest are :STATION. Every node
// carries three typed properties: a name (string), a zone (int64), and an
// elevation_m (float64). Roads are directed out-edges: each node connects
// to a random fan-out of distinct other nodes, the edge weight IS the
// distance in kilometres (float64), and the same value is also stored as
// the edge's distance_km property so it can be read back two ways. Each
// edge carries a road-class label and two further typed properties: lanes
// (int64) and toll (bool).
//
// The float64 weights are drawn to exercise the IEEE-754 round-trip:
// transcendental-scaled values, a guaranteed exact integer, and a
// guaranteed denormal-adjacent value per build, so the bit-exact check
// has something non-trivial to verify. The whole dataset — node count,
// labels, weights, and properties — is reproducible for a fixed -seed.
//
// # What it proves (deterministic facts)
//
//   - the recovered node, edge, and label record counts match what was
//     committed;
//   - every float64 weight survives bit-for-bit through
//     txn.NewFloat64WeightCodec (weights.bit_exact=true plus the count of
//     weights verified by comparing math.Float64bits before and after);
//   - typed properties (string / int64 / float64 / bool) committed before
//     the close survive recovery: the node and relationship property
//     totals, counted by a scan of the recovered store, match what was
//     written;
//   - the reopen started from the close's checkpoint
//     (recovered.checkpoint_found).
//
// This is the same flow the production restart path uses; the only thing
// that changes from one (N, W) instantiation to another is the codec pair
// passed to store.Options. The weight encoding is fixed at creation and a
// reopen with another codec is refused.
//
// # Scale
//
// Run with no flags the example builds a small deterministic default
// (256 stations, fan-out 3..6) that the regression test pins and that
// completes in well under a second. Every dimension is a flag, so the
// same binary scales up to where the recovery cost and on-disk footprint
// become observable:
//
//	go run ./examples/21_typed_recovery -nodes 500000 -fanout-max 12 -seed 7
//
// The deterministic data shape is reproducible for a fixed -seed; only
// the telemetry (lines prefixed with "# ") — durations, on-disk bytes,
// and heap figures — varies between runs and machines. The store is
// written to an os.MkdirTemp directory that is removed on exit and kept
// out of the report so the deterministic output stays byte-stable.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/examples/internal/exprof"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

const (
	// pageCacheBytes is the page-cache arena of the example's paged store:
	// 16 MiB holds the default network resident.
	pageCacheBytes = 16 << 20
	// closeTimeout bounds a store's close (final checkpoint included).
	closeTimeout = 60 * time.Second
)

// openStore opens, or creates, the paged store in dir with the (int64,
// float64) codec pair.
func openStore(ctx context.Context, dir string) (*store.Opened[int64, float64], error) {
	return store.OpenPagedCtx(ctx, dir, store.Options[int64, float64]{
		Codec:       txn.NewInt64Codec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
	}, &paged.Options{PageCacheBytes: pageCacheBytes})
}

// closeStore closes o — final checkpoint, then the WAL — bounded by
// closeTimeout.
func closeStore(ctx context.Context, o *store.Opened[int64, float64]) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	return o.CloseCtx(cctx)
}

// Node labels and relationship types, plus the property keys. Centralised
// so the model is described in exactly one place and a rename surfaces as
// a compile error everywhere it is used.
const (
	labelStation = "STATION"
	labelHub     = "HUB"

	relHighway  = "HIGHWAY"
	relRegional = "REGIONAL"
	relLocal    = "LOCAL"

	// Node properties.
	propName      = "name"        // string
	propZone      = "zone"        // int64
	propElevation = "elevation_m" // float64

	// Edge properties. distance_km mirrors the float64 weight, so it is
	// the property-tier echo of the bit-exact subject.
	propDistance = "distance_km" // float64 (== edge weight)
	propLanes    = "lanes"       // int64
	propToll     = "toll"        // bool

	// stationBase is the fixed offset every node id counts up from, so the
	// keys are genuinely large int64 values (not 0..n) and the int64 codec
	// is exercised on realistic identifiers.
	stationBase int64 = 10_000
)

// config captures every scale and shape knob of the example. The zero
// value is not valid; build one with defaultConfig and override fields
// from flags (see main) or construct one directly (see the regression
// test).
type config struct {
	nodes     int     // number of nodes (STATION + HUB)
	fanoutMin int     // minimum out-degree per node (inclusive)
	fanoutMax int     // maximum out-degree per node (inclusive)
	hubFrac   float64 // fraction of nodes promoted to :HUB, in [0,1]
	seed      int64   // RNG seed; fixes the deterministic data shape
}

// defaultConfig returns the small, deterministic default the regression
// test pins. It is intentionally tiny so `go test` stays far under the
// 60 s short-layer budget while still exercising every code path —
// labels, four property types, and the bit-exact weight round-trip — over
// hundreds of nodes and roughly a thousand edges.
func defaultConfig() config {
	return config{
		nodes:     256,
		fanoutMin: 3,
		fanoutMax: 6,
		hubFrac:   0.1,
		seed:      1,
	}
}

// validate rejects a configuration that cannot produce the requested
// shape — for instance more out-edges than there are other nodes to
// connect to. It is checked once, at the boundary, before any work.
func (c config) validate() error {
	switch {
	case c.nodes <= 0:
		return fmt.Errorf("nodes must be > 0, got %d", c.nodes)
	case c.fanoutMin < 0 || c.fanoutMax < c.fanoutMin:
		return fmt.Errorf("require 0 <= fanoutMin <= fanoutMax, got [%d,%d]", c.fanoutMin, c.fanoutMax)
	case c.fanoutMax >= c.nodes:
		return fmt.Errorf("fanoutMax (%d) exceeds nodes-1 (%d): not enough distinct targets", c.fanoutMax, c.nodes-1)
	case c.hubFrac < 0 || c.hubFrac > 1:
		return fmt.Errorf("hubFrac must be in [0,1], got %g", c.hubFrac)
	}
	return nil
}

func main() {
	cfg := defaultConfig()
	flag.IntVar(&cfg.nodes, "nodes", cfg.nodes, "number of nodes (STATION + HUB)")
	flag.IntVar(&cfg.fanoutMin, "fanout-min", cfg.fanoutMin, "minimum out-degree per node")
	flag.IntVar(&cfg.fanoutMax, "fanout-max", cfg.fanoutMax, "maximum out-degree per node")
	flag.Float64Var(&cfg.hubFrac, "hub-frac", cfg.hubFrac, "fraction of nodes promoted to :HUB, in [0,1]")
	flag.Int64Var(&cfg.seed, "seed", cfg.seed, "RNG seed (fixes the deterministic data shape)")
	prof := exprof.Bind(flag.CommandLine)
	flag.Parse()

	if err := prof.Run(os.Stdout, func() error {
		return run(context.Background(), os.Stdout, cfg)
	}); err != nil {
		log.Fatal(err)
	}
}

// run builds the routing network described by cfg on a paged store, closes
// it, reopens it through store.OpenPagedCtx, verifies the round-trip,
// and writes a report to w. Bare lines carry deterministic facts (counts,
// the bit-exact verdict, sampled property values — reproducible for a
// fixed seed); lines prefixed with "# " carry volatile telemetry
// (durations, on-disk bytes, heap figures) that vary per run and per
// machine. All output goes to w so a test can capture and assert on the
// deterministic lines.
func run(ctx context.Context, w io.Writer, cfg config) (err error) {
	if err := cfg.validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}

	fmt.Fprintf(w, "config.nodes=%d\n", cfg.nodes)
	fmt.Fprintf(w, "config.fanout=[%d,%d]\n", cfg.fanoutMin, cfg.fanoutMax)
	fmt.Fprintf(w, "config.seed=%d\n", cfg.seed)

	dir, err := os.MkdirTemp("", "gograph-ex21-")
	if err != nil {
		return fmt.Errorf("MkdirTemp: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	// === Phase 1: build + commit the typed graph, then close the store ===
	gen, err := buildAndPersist(ctx, dir, cfg, w)
	if err != nil {
		return err
	}

	// === Phase 2: reopen the store from disk (recovery of the WAL tail) ===
	if err := ctx.Err(); err != nil {
		return err
	}
	base := readMem()
	start := time.Now()
	o, err := openStore(ctx, dir)
	if err != nil {
		return fmt.Errorf("store.OpenPagedCtx: %w", err)
	}
	elapsed := time.Since(start)
	defer func() { err = errors.Join(err, closeStore(ctx, o)) }()
	recovered := readMem()

	// A damaged WAL is fail-stop: the open refuses it (handled above), and
	// the outcome's IsClean reports only a benign torn final frame as clean.
	out := o.PagedRecovery()
	if out == nil || !out.IsClean() {
		return fmt.Errorf("recovery: refusing to use an unclean WAL: %v", out)
	}

	// === Phase 3: deterministic facts about the recovered graph ===
	shape, err := readShape(ctx, o.Paged())
	if err != nil {
		return fmt.Errorf("read recovered shape: %w", err)
	}
	fmt.Fprintf(w, "recovered.nodes=%d\n", shape.nodes)
	fmt.Fprintf(w, "recovered.edges=%d\n", shape.edges)
	fmt.Fprintf(w, "recovered.labels_in_use=%d\n", shape.labels)
	fmt.Fprintf(w, "recovered.node_properties=%d\n", shape.nodeProps)
	fmt.Fprintf(w, "recovered.rel_properties=%d\n", shape.relProps)
	fmt.Fprintf(w, "recovered.checkpoint_found=%t\n", out.CheckpointFound)

	// === Phase 4: bit-exact float64 weight verification ===
	// Compare math.Float64bits of every weight captured at generation time
	// against the weight read back from the recovered graph. A single
	// mismatch makes the verdict false; the count records how many weights
	// were checked. Using the weights captured during the build (rather than
	// re-deriving them from the seed) makes the check robust: it asserts the
	// on-disk codec preserved exactly what was committed.
	verified, allExact, err := verifyWeights(ctx, o.Graph(), gen.expectedWeights)
	if err != nil {
		return fmt.Errorf("verify weights: %w", err)
	}
	fmt.Fprintf(w, "weights.verified=%d\n", verified)
	fmt.Fprintf(w, "weights.bit_exact=%t\n", allExact)

	// === Phase 5: sampled typed-property values (one per type) ===
	if err := reportSampleProperties(ctx, w, o.Graph(), gen); err != nil {
		return err
	}

	// === Phase 6: volatile telemetry (subject = persistence/recovery) ===
	dataBytes, err := dirSize(filepath.Join(dir, pagefile.PagesDir))
	if err != nil {
		return fmt.Errorf("data size: %w", err)
	}
	walPath := filepath.Join(dir, paged.WALFileName)
	walSegBytes, err := dirSize(wal.SegmentDir(walPath))
	if err != nil {
		return fmt.Errorf("wal size: %w", err)
	}
	walCtlBytes, err := fileSize(walPath)
	if err != nil {
		return fmt.Errorf("wal control size: %w", err)
	}
	fmt.Fprintf(w, "# build.elapsed=%s\n", gen.buildElapsed.Round(time.Microsecond))
	fmt.Fprintf(w, "# close.elapsed=%s\n", gen.closeElapsed.Round(time.Microsecond))
	fmt.Fprintf(w, "# disk.data_bytes=%s\n", humanBytes(dataBytes))
	fmt.Fprintf(w, "# disk.wal_bytes=%s\n", humanBytes(walSegBytes+walCtlBytes))
	fmt.Fprintf(w, "# recovery.elapsed=%s\n", elapsed.Round(time.Microsecond))
	fmt.Fprintf(w, "# recovery.wal_records=%d\n", out.Stats.Records)
	fmt.Fprintf(w, "# recovery.redo_applied=%d\n", out.Stats.Applied)
	fmt.Fprintf(w, "# mem.heap_before_recovery=%s\n", humanBytes(base.HeapAlloc))
	fmt.Fprintf(w, "# mem.heap_after_recovery=%s\n", humanBytes(recovered.HeapAlloc))
	fmt.Fprintf(w, "# mem.heap_growth=%s\n", humanBytes(saturatingSub(recovered.HeapAlloc, base.HeapAlloc)))
	return nil
}

// edgeKey packs a directed (src, dst) pair into a single comparable map
// key so the captured weights can be looked up by endpoint pair.
type edgeKey struct {
	src, dst int64
}

// edgeSpec is one fully-drawn out-edge from a source node: its destination,
// float64 weight (== distance_km), road-class label, and the two further
// typed edge properties. All fields are drawn from the seeded RNG up front
// so the dataset is fixed by the seed, then written in one transaction per
// source node.
type edgeSpec struct {
	class  string
	dst    int64
	weight float64
	lanes  int64
	toll   bool
}

// genResult carries the realised shape of a build (the random fan-out
// means the edge total is not known until the graph is materialised) plus
// the wall-clock costs, the weights captured at generation time (the
// bit-exact verification oracle), and a sample node/edge to anchor the
// property report.
type genResult struct {
	expectedWeights map[edgeKey]float64 // weight committed for each edge, the verify oracle
	nodes           int
	edges           int
	hubs            int
	sampleNode      int64 // a fixed node whose typed properties are reported
	sampleSrc       int64 // a fixed edge's endpoints, for the edge-property sample
	sampleDst       int64
	buildElapsed    time.Duration
	closeElapsed    time.Duration
}

// buildAndPersist materialises the routing network described by cfg into a
// new paged store in dir, commits every node, edge and typed property through
// transactions, and closes the store (final checkpoint). It returns the
// realised shape so the caller can verify the recovery against it. ctx
// cancellation is honoured between phases and on a periodic check inside the
// loops.
func buildAndPersist(ctx context.Context, dir string, cfg config, _ io.Writer) (_ genResult, err error) {
	o, err := openStore(ctx, dir)
	if err != nil {
		return genResult{}, fmt.Errorf("store.OpenPagedCtx: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			err = errors.Join(err, closeStore(ctx, o))
		}
	}()
	ts := o.Store()

	//nolint:gosec // G404: a seeded math/rand is intentional here — the example
	// must reproduce a fixed dataset for a given -seed; crypto/rand would defeat that.
	rng := rand.New(rand.NewSource(cfg.seed))
	start := time.Now()

	// Pre-compute which nodes are hubs, deterministically from the seed.
	hubs := 0
	isHub := make([]bool, cfg.nodes)
	for i := 0; i < cfg.nodes; i++ {
		if rng.Float64() < cfg.hubFrac {
			isHub[i] = true
			hubs++
		}
	}

	// Nodes. Every node and its label is committed in one transaction so all
	// edge targets exist before the edge phase references them. Batching the
	// node creation into a single atomic commit (rather than one fsync per
	// node) is both realistic — "load the full station list" — and keeps the
	// build fast. The typed node properties follow in a second transaction.
	if err := commitTx(ts, func(tx *txn.Tx[int64, float64]) error {
		for i := 0; i < cfg.nodes; i++ {
			if i%checkEvery == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			id := stationBase + int64(i)
			label := labelStation
			if isHub[i] {
				label = labelHub
			}
			if err := tx.AddNode(id); err != nil {
				return fmt.Errorf("AddNode %d: %w", id, err)
			}
			if err := tx.SetNodeLabel(id, label); err != nil {
				return fmt.Errorf("SetNodeLabel %d/%s: %w", id, label, err)
			}
		}
		return nil
	}); err != nil {
		return genResult{}, err
	}
	if err := commitTx(ts, func(tx *txn.Tx[int64, float64]) error {
		for i := 0; i < cfg.nodes; i++ {
			if err := setNodeProps(tx, stationBase+int64(i), rng, isHub[i]); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return genResult{}, err
	}

	// Edges. Each node gets a random out-degree in [fanoutMin, fanoutMax] to
	// distinct other nodes; the edge weight is the float64 distance and is
	// echoed as the distance_km property. A node and all its out-edges are
	// committed in a single transaction — "wire this station's roads
	// atomically" — and each generated weight is recorded in expected so the
	// recovery can be verified bit-for-bit without re-deriving it from the
	// seed.
	edges := 0
	expected := make(map[edgeKey]float64, cfg.nodes*cfg.fanoutMax)
	targets := make(map[int]struct{}, cfg.fanoutMax)
	specs := make([]edgeSpec, 0, cfg.fanoutMax)
	order := make([]int, 0, cfg.fanoutMax)
	sampleDst := int64(-1)
	for i := 0; i < cfg.nodes; i++ {
		if i%checkEvery == 0 {
			if err := ctx.Err(); err != nil {
				return genResult{}, err
			}
		}
		degree := cfg.fanoutMin + rng.Intn(cfg.fanoutMax-cfg.fanoutMin+1)
		clear(targets)
		for len(targets) < degree {
			j := rng.Intn(cfg.nodes)
			if j != i {
				targets[j] = struct{}{}
			}
		}
		src := stationBase + int64(i)
		// Shape this source's edges in ascending target-index order so the
		// WAL/commit order is deterministic regardless of Go's randomised map
		// iteration. All RNG draws happen here, so the dataset is fixed by the
		// seed; the actual writes follow below.
		// The targets are sorted rather than found by a scan of every node
		// index: the scan made the build O(nodes^2) and the documented
		// -nodes 500000 run did not finish in 900 s (task 3488). Both visit
		// the same targets in the same order, so the RNG draws are unchanged.
		order = order[:0]
		for j := range targets {
			order = append(order, j)
		}
		slices.Sort(order)
		specs := specs[:0]
		for _, j := range order {
			specs = append(specs, edgeSpec{
				dst:    stationBase + int64(j),
				weight: edgeWeight(rng),
				class:  roadClass(rng),
				lanes:  int64(1 + rng.Intn(maxLanes)),
				toll:   rng.Float64() < tollFrac,
			})
		}
		// Commit this source's edges, their road classes and their typed
		// properties atomically. The commit folds each AddEdge with the
		// SetEdgeLabel and SetEdgeProperty ops that follow it into one
		// relationship created with its type and properties: a paged store
		// fixes a relationship's type at creation.
		err := commitTx(ts, func(tx *txn.Tx[int64, float64]) error {
			for _, s := range specs {
				if err := tx.AddEdge(src, s.dst, s.weight); err != nil {
					return fmt.Errorf("AddEdge %d->%d: %w", src, s.dst, err)
				}
				if err := tx.SetEdgeLabel(src, s.dst, s.class); err != nil {
					return fmt.Errorf("SetEdgeLabel %d->%d: %w", src, s.dst, err)
				}
				if err := setEdgeProps(tx, src, s.dst, s.weight, s.lanes, s.toll); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return genResult{}, err
		}
		for _, s := range specs {
			expected[edgeKey{src, s.dst}] = s.weight
			edges++
		}
		// A fixed sample edge: the first out-edge of node 0 in ascending
		// target order, which for fanoutMin >= 1 always exists. Its endpoints
		// anchor the edge-property sample in the report.
		if i == 0 && len(specs) > 0 {
			sampleDst = specs[0].dst
		}
	}
	buildElapsed := time.Since(start)
	if sampleDst < 0 {
		return genResult{}, fmt.Errorf("node %d has no out-edge to sample", stationBase)
	}

	// Close the store: the final checkpoint writes every dirty page back to
	// the data files and logs a checkpoint record, then the WAL closes.
	if err := ctx.Err(); err != nil {
		return genResult{}, err
	}
	closeStart := time.Now()
	closed = true
	if err := closeStore(ctx, o); err != nil {
		return genResult{}, fmt.Errorf("close: %w", err)
	}
	closeElapsed := time.Since(closeStart)
	sampleSrc := stationBase
	return genResult{
		nodes:           cfg.nodes,
		edges:           edges,
		hubs:            hubs,
		expectedWeights: expected,
		sampleNode:      stationBase,
		sampleSrc:       sampleSrc,
		sampleDst:       sampleDst,
		buildElapsed:    buildElapsed,
		closeElapsed:    closeElapsed,
	}, nil
}

// checkEvery bounds how often the build polls ctx for cancellation: often
// enough that a cancelled large build stops promptly, rare enough that the
// check is free relative to the surrounding work.
const checkEvery = 4096

// commitTx runs fn inside a fresh transaction and commits it, rolling the
// transaction back if fn fails so a partial write never reaches the WAL
// (atomicity). The commit fsyncs the WAL, so grouping many operations per
// transaction amortises that cost — the reason the build batches a node's
// out-edges into one commit. The float64 edge weights it writes are encoded
// by txn.NewFloat64WeightCodec, whose bit-exact survival the example
// verifies after recovery.
func commitTx(ts *txn.Store[int64, float64], fn func(tx *txn.Tx[int64, float64]) error) error {
	tx := ts.Begin()
	if err := fn(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// setNodeProps records the three typed node properties in tx: name (string),
// zone (int64), and elevation_m (float64).
func setNodeProps(g *txn.Tx[int64, float64], id int64, rng *rand.Rand, hub bool) error {
	name := stationName(rng, hub)
	if err := g.SetNodeProperty(id, propName, lpg.StringValue(name)); err != nil {
		return fmt.Errorf("SetNodeProperty %s %d: %w", propName, id, err)
	}
	zone := int64(1 + rng.Intn(zoneCount))
	if err := g.SetNodeProperty(id, propZone, lpg.Int64Value(zone)); err != nil {
		return fmt.Errorf("SetNodeProperty %s %d: %w", propZone, id, err)
	}
	elevation := math.Round(rng.Float64()*maxElevationM*100) / 100 // two decimals
	if err := g.SetNodeProperty(id, propElevation, lpg.Float64Value(elevation)); err != nil {
		return fmt.Errorf("SetNodeProperty %s %d: %w", propElevation, id, err)
	}
	return nil
}

// setEdgeProps records the three typed edge properties in tx: distance_km
// (float64, the same value as the weight), lanes (int64), and toll (bool).
// distance_km is stored bit-for-bit identical to the weight so a reader can
// recover the distance from either tier. It must follow the AddEdge of the
// same (src, dst) in the transaction.
func setEdgeProps(g *txn.Tx[int64, float64], src, dst int64, weight float64, lanes int64, toll bool) error {
	if err := g.SetEdgeProperty(src, dst, propDistance, lpg.Float64Value(weight)); err != nil {
		return fmt.Errorf("SetEdgeProperty %s %d->%d: %w", propDistance, src, dst, err)
	}
	if err := g.SetEdgeProperty(src, dst, propLanes, lpg.Int64Value(lanes)); err != nil {
		return fmt.Errorf("SetEdgeProperty %s %d->%d: %w", propLanes, src, dst, err)
	}
	if err := g.SetEdgeProperty(src, dst, propToll, lpg.BoolValue(toll)); err != nil {
		return fmt.Errorf("SetEdgeProperty %s %d->%d: %w", propToll, src, dst, err)
	}
	return nil
}

// verifyWeights confirms every weight captured at generation time survived
// the close+recovery round-trip bit-for-bit. It reads every recorded
// source's out-relationships, with their weights, through one graph.View of
// the recovered store and compares math.Float64bits of each with the value
// written. It returns how many weights it checked (every recorded edge) and
// whether all of them matched exactly. Because the comparison is against the
// values committed — not a re-derivation from the seed — it directly asserts
// that the store's float64 weight encoding preserved what was written.
func verifyWeights(ctx context.Context, g *lpg.Graph[int64, float64], expected map[edgeKey]float64) (int, bool, error) {
	v, err := g.View(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("view: %w", err)
	}
	defer v.Close()
	// Index the recovered weights once: iterate each source's neighbours and
	// record the weight per (src, dst). This is O(edges) total, rather than
	// an O(degree) scan per expected edge.
	got := make(map[edgeKey]float64, len(expected))
	seenSrc := make(map[int64]bool)
	checked := 0
	for k := range expected {
		if checked%checkEvery == 0 {
			if err := ctx.Err(); err != nil {
				return 0, false, err
			}
		}
		checked++
		if seenSrc[k.src] {
			continue
		}
		seenSrc[k.src] = true
		for n, wgt := range v.Neighbours(ctx, k.src) {
			got[edgeKey{k.src, n}] = wgt
		}
		if err := v.Err(); err != nil {
			return 0, false, fmt.Errorf("neighbours of %d: %w", k.src, err)
		}
	}

	verified := 0
	allExact := true
	for k, want := range expected {
		w, ok := got[k]
		if !ok {
			return verified, false, fmt.Errorf("recovered graph missing edge %d->%d", k.src, k.dst)
		}
		if !bitsEqual(w, want) {
			allExact = false
		}
		verified++
	}
	return verified, allExact, nil
}

// reportSampleProperties prints one recovered property per type — string,
// int64, float64, and bool — so the test can pin a concrete value for each
// without depending on the volatile telemetry. The chosen node and edge
// are fixed by the seed (node 0 and its first out-edge).
func reportSampleProperties(ctx context.Context, w io.Writer, g *lpg.Graph[int64, float64], gen genResult) error {
	nodeProp := func(key string) (lpg.PropertyValue, error) {
		v, ok, err := g.NodePropertyCtx(ctx, gen.sampleNode, key)
		if err != nil {
			return v, fmt.Errorf("read node %d.%s: %w", gen.sampleNode, key, err)
		}
		if !ok {
			return v, fmt.Errorf("recovered graph missing node %d.%s", gen.sampleNode, key)
		}
		return v, nil
	}
	edgeProp := func(key string) (lpg.PropertyValue, error) {
		v, ok, err := g.EdgePropertyCtx(ctx, gen.sampleSrc, gen.sampleDst, key)
		if err != nil {
			return v, fmt.Errorf("read edge (%d,%d).%s: %w", gen.sampleSrc, gen.sampleDst, key, err)
		}
		if !ok {
			return v, fmt.Errorf("recovered graph missing edge (%d,%d).%s", gen.sampleSrc, gen.sampleDst, key)
		}
		return v, nil
	}

	name, err := nodeProp(propName)
	if err != nil {
		return err
	}
	// Assert the recovered value round-trips as the type it was written with:
	// a discarded conversion ok would let a type regression print a zero value
	// as if it were a genuine fact, defeating the point of a typed-recovery demo.
	ns, ok := name.String()
	if !ok {
		return fmt.Errorf("recovered node %d.%s did not round-trip as a string (typed-property regression)", gen.sampleNode, propName)
	}
	fmt.Fprintf(w, "sample.node_name=%s\n", ns)

	zone, err := nodeProp(propZone)
	if err != nil {
		return err
	}
	zi, ok := zone.Int64()
	if !ok {
		return fmt.Errorf("recovered node %d.%s did not round-trip as an int64 (typed-property regression)", gen.sampleNode, propZone)
	}
	fmt.Fprintf(w, "sample.node_zone=%d\n", zi)

	dist, err := edgeProp(propDistance)
	if err != nil {
		return err
	}
	df, ok := dist.Float64()
	if !ok {
		return fmt.Errorf("recovered edge (%d,%d).%s did not round-trip as a float64 (typed-property regression)", gen.sampleSrc, gen.sampleDst, propDistance)
	}
	// Echo the distance as its raw IEEE-754 bits so the value is pinned
	// exactly (a decimal rendering could round); this is a deterministic
	// fact, not telemetry.
	fmt.Fprintf(w, "sample.edge_distance_bits=%#016x\n", math.Float64bits(df))

	toll, err := edgeProp(propToll)
	if err != nil {
		return err
	}
	tb, ok := toll.Bool()
	if !ok {
		return fmt.Errorf("recovered edge (%d,%d).%s did not round-trip as a bool (typed-property regression)", gen.sampleSrc, gen.sampleDst, propToll)
	}
	fmt.Fprintf(w, "sample.edge_toll=%t\n", tb)
	return nil
}

// shape is the recovered store's shape at one snapshot.
type shape struct {
	nodes, edges        uint64
	labels              int
	nodeProps, relProps int
}

// readShape reads the shape of pg at one snapshot: node and relationship
// counts, the distinct labels in use, and the totals of node and
// relationship properties, counted by one scan of every node and every
// relationship with the kernel's cursors.
func readShape(ctx context.Context, pg *paged.Graph[int64, float64]) (sh shape, err error) {
	snap := pg.BeginRead()
	defer pg.EndRead(snap)
	v, ok := pg.PagedView(snap).(*paged.ReadView[int64, float64])
	if !ok {
		return sh, fmt.Errorf("paged view: unexpected type %T", pg.PagedView(snap))
	}
	if sh.nodes, err = v.Order(ctx); err != nil {
		return sh, fmt.Errorf("order: %w", err)
	}
	if sh.edges, err = v.Size(ctx); err != nil {
		return sh, fmt.Errorf("size: %w", err)
	}
	labels, err := v.LabelsInUse(ctx)
	if err != nil {
		return sh, fmt.Errorf("labels in use: %w", err)
	}
	sh.labels = len(labels)

	k := pg.Kernel()
	pc := k.PropertyCursor()
	defer pc.Close()
	countProps := func(position func(*kernel.PropertyCursor) error) (int, error) {
		if err := position(pc); err != nil {
			return 0, err
		}
		n := 0
		for pc.Next() {
			n++
		}
		return n, pc.Err()
	}
	nc := k.NodeCursor()
	defer nc.Close()
	nc.Scan(ctx, v.PagedSnapshot(), 0, 0)
	for nc.Next() {
		n, err := countProps(nc.Properties)
		if err != nil {
			return sh, fmt.Errorf("properties of node %d: %w", nc.ID(), err)
		}
		sh.nodeProps += n
	}
	if err := nc.Err(); err != nil {
		return sh, fmt.Errorf("node scan: %w", err)
	}
	rc := k.RelCursor()
	defer rc.Close()
	rc.Scan(ctx, v.PagedSnapshot(), 0, 0)
	for rc.Next() {
		n, err := countProps(rc.Properties)
		if err != nil {
			return sh, fmt.Errorf("properties of relationship %d: %w", rc.ID(), err)
		}
		sh.relProps += n
	}
	if err := rc.Err(); err != nil {
		return sh, fmt.Errorf("relationship scan: %w", err)
	}
	return sh, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Deterministic data shaping
// ─────────────────────────────────────────────────────────────────────────────

// Property-range constants. Fixed so the dataset is reproducible.
const (
	zoneCount     = 9      // zone in [1, zoneCount]
	maxElevationM = 2500.0 // elevation_m in [0, maxElevationM]
	maxLanes      = 6      // lanes in [1, maxLanes]
	tollFrac      = 0.25   // probability an edge is a toll road
)

// edgeWeight returns a deterministic float64 distance in kilometres drawn
// from rng. The draw is engineered so the bit-exact round-trip is
// non-trivial: most weights are transcendental-scaled (a product of an
// irrational constant and a random fraction, so they have a full 52-bit
// mantissa), one in every sampleExactEvery draws is a guaranteed exact
// integer, and one in every sampleTinyEvery draws is a guaranteed
// denormal-adjacent tiny value. All three classes must survive the codec
// bit-for-bit.
func edgeWeight(rng *rand.Rand) float64 {
	switch n := rng.Intn(sampleTinyEvery); {
	case n == 0:
		return 1e-300 // denormal-adjacent
	case n%sampleExactEvery == 1:
		return float64(1 + rng.Intn(500)) // exact integer
	default:
		return math.Pi * rng.Float64() * 100 // transcendental-scaled, full mantissa
	}
}

const (
	sampleExactEvery = 7  // ~1/7 of edges get an exact-integer weight
	sampleTinyEvery  = 50 // ~1/50 of edges get a denormal-adjacent weight
)

// roadClass returns a deterministic road-class label drawn from rng.
func roadClass(rng *rand.Rand) string {
	switch rng.Intn(3) {
	case 0:
		return relHighway
	case 1:
		return relRegional
	default:
		return relLocal
	}
}

// stationName assembles a plausible place name from fixed word lists. Hubs
// draw from a separate suffix list so their names read as interchanges.
func stationName(rng *rand.Rand, hub bool) string {
	base := placePrefixes[rng.Intn(len(placePrefixes))] + placeSuffixes[rng.Intn(len(placeSuffixes))]
	if hub {
		return base + " " + hubSuffixes[rng.Intn(len(hubSuffixes))]
	}
	return base
}

// ─────────────────────────────────────────────────────────────────────────────
// Telemetry and filesystem helpers
// ─────────────────────────────────────────────────────────────────────────────

// readMem returns a memory snapshot after forcing a GC so HeapAlloc
// reflects live (reachable) bytes rather than floating garbage.
func readMem() runtime.MemStats {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m
}

// saturatingSub returns a-b, or 0 when b > a (a GC between the two
// snapshots can leave the "after" heap smaller than the "before").
func saturatingSub(a, b uint64) uint64 {
	if b > a {
		return 0
	}
	return a - b
}

// dirSize returns the total size in bytes of every regular file under dir
// (recursively). Used to report the on-disk footprint. A regular
// file's size is non-negative, so the running total is accumulated as a
// uint64; any (impossible) negative size is treated as zero.
func dirSize(dir string) (uint64, error) {
	var total uint64
	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if sz := info.Size(); sz > 0 {
			total += uint64(sz)
		}
		return nil
	})
	return total, err
}

// fileSize returns the size in bytes of a single file. A file's size is
// non-negative, so it is returned as a uint64; an (impossible) negative
// size is reported as zero.
func fileSize(path string) (uint64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	if sz := info.Size(); sz > 0 {
		return uint64(sz), nil
	}
	return 0, nil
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

// bitsEqual returns true iff a and b have identical IEEE-754
// representations. Used to confirm a float weight survived the
// close+recovery round-trip without rounding.
func bitsEqual(a, b float64) bool {
	return math.Float64bits(a) == math.Float64bits(b)
}

// ─────────────────────────────────────────────────────────────────────────────
// Realistic-data word lists. Fixed so the dataset is reproducible.
// ─────────────────────────────────────────────────────────────────────────────

var placePrefixes = []string{
	"North", "South", "East", "West", "Upper", "Lower", "Old", "New",
	"Great", "Little", "High", "Low", "Mill", "Stone", "Ash", "Oak",
}

var placeSuffixes = []string{
	"ford", "bridge", "haven", "field", "wood", "dale", "moor", "gate",
	"port", "hill", "vale", "cross", "bourne", "wick", "thorpe", "mere",
}

var hubSuffixes = []string{
	"Interchange", "Junction", "Central", "Terminal", "Exchange",
}
