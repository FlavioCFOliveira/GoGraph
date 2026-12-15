// Example 04_persistence — the full GoGraph durability path on a real
// directory, driven at a configurable, reproducible scale.
//
// It builds a seeded software-supply-chain graph entirely through committed
// transactions on a paged store ([store.OpenPaged]: data files of 16 KiB
// pages, a bounded page cache and a write-ahead log), closes the store, then
// reopens it from disk and verifies the data survived.
//
//  1. Every mutation — nodes, labels, edges, edge types, typed node
//     properties, typed edge properties — is buffered by a store/txn
//     transaction and applied at commit as one storage transaction: its page
//     changes are logged to the WAL and the commit is durable (fsync) before
//     Commit returns, so the whole graph is durable, not just its topology.
//  2. Close runs the store's final checkpoint: every dirty page is written
//     back to the data files and a checkpoint record bounds the WAL tail a
//     reopen must redo.
//  3. The process "restarts": the store is reopened with store.OpenPaged,
//     which recovers the WAL tail after the last checkpoint (redo, then undo
//     of any transaction that never committed) without loading the graph into
//     memory. The recovered store is then read back at one snapshot to confirm
//     counts and sample property values round-trip.
//  4. Atomicity on the abort path is demonstrated deliberately: two extra
//     transactions run on the same store just before the close — a
//     committed "survivor" publication that must persist, and a "phantom"
//     publication whose release accidentally declares a DEPENDS_ON its own
//     owning package (a self-dependency the supply-chain invariant forbids),
//     so it is intentionally aborted with Tx.Rollback instead of committed.
//     After the reopen the recovered graph must equal the pre-transaction
//     state exactly: the survivor is present, none of the phantom's nodes,
//     edges, labels or properties are, and the WAL holds no COMMIT record
//     (and not one byte) of the aborted transaction: a store/txn transaction
//     buffers its ops and a rollback before commit never reaches the store. A rolled-back mutation
//     that survived would be an Atomicity violation and is surfaced as a
//     fatal error, not hidden.
//  5. Atomicity of the committed path is proved on the recovered data: the
//     example records every write of each acknowledged transaction (its
//     oracle) and, after the reopen, checks that every transaction is wholly
//     present and none partial or lost. The retained WAL is only checked to
//     hold no more COMMIT records than committed transactions: a background
//     checkpoint retires the segments before its redo position, so at scale
//     most COMMIT records are no longer in the log (decision D616).
//
// # Model
//
//	(:Package {name, language, downloads})       // a published library
//	(:Release {coord, version, published})        // one version of a package
//	(:Package)-[:PUBLISHED {weight}]->(:Release)   // package owns its releases
//	(:Release)-[:DEPENDS_ON {constraint, weight}]->(:Package)
//
// Every Package owns exactly one Release in this model (coord = name@version),
// and each Release declares a random number of DEPENDS_ON edges to other
// packages, each carrying a semver-style version constraint string and an
// int64 weight (the declared dependency rank). PUBLISHED and DEPENDS_ON edges
// both carry a durable int64 weight, stored in the relationship record, and
// the typed-property path carries strings, int64s and a timestamp.
//
// All node and edge properties are written inside the transaction, so they
// reach the data pages through WAL-logged page changes and are redone on
// recovery when their pages were not yet written back; the checkpoint lets
// recovery start at its redo position rather than at the start of the log.
//
// # Scale
//
// Run with no flags, the example builds a small, deterministic default
// (300 packages) that persists, checkpoints and recovers well under a second,
// so `go test` stays comfortably inside the short-layer budget. Every
// dimension is a flag, so the same binary scales up to a size where the
// persistence cost is observable:
//
//	go run ./examples/04_persistence -packages 200000 -seed 7
//
// The deterministic data shape — recovered node, edge and label counts and
// the sampled property values — is reproducible for a fixed -seed; only the
// telemetry (lines prefixed with "# ": throughput, on-disk bytes, recovery
// wall-clock and work, live heap) varies between runs and machines. The store is
// written to a directory created with [os.MkdirTemp] whose path differs every
// run and is deliberately never printed, so the report stays stable.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/examples/internal/exprof"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

const (
	// pageCacheBytes is the page-cache arena of the example's paged store:
	// 16 MiB holds the default graph resident.
	pageCacheBytes = 16 << 20
	// closeTimeout bounds a store's close (final checkpoint included).
	closeTimeout = 60 * time.Second
)

// openStore opens, or creates, the paged store in dir: string node keys,
// int64 relationship weights. checkpointWALBytes is the WAL growth that
// triggers a background checkpoint; zero selects the engine default.
func openStore(ctx context.Context, dir string, checkpointWALBytes int64) (*store.Opened[string, int64], error) {
	return store.OpenPagedCtx(ctx, dir, store.Options[string, int64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewInt64WeightCodec(),
	}, &paged.Options{PageCacheBytes: pageCacheBytes, CheckpointWALBytes: checkpointWALBytes})
}

// closeStore closes o — final checkpoint, then the WAL — bounded by
// closeTimeout.
func closeStore(ctx context.Context, o *store.Opened[string, int64]) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	return o.CloseCtx(cctx)
}

// Node labels and relationship types. Centralised so the model is
// described in exactly one place and a rename surfaces as a compile
// error everywhere it is used.
const (
	labelPackage = "Package"
	labelRelease = "Release"

	relPublished = "PUBLISHED"  // (:Package)-[:PUBLISHED]->(:Release)
	relDependsOn = "DEPENDS_ON" // (:Release)-[:DEPENDS_ON]->(:Package)

	// Typed node properties.
	propName       = "name"      // Package.name      (string)
	propLanguage   = "language"  // Package.language  (string)
	propDownloads  = "downloads" // Package.downloads (int64)
	propCoord      = "coord"     // Release.coord     (string, "name@version")
	propVersion    = "version"   // Release.version   (string)
	propPublishedt = "published" // Release.published (timestamp)

	// Typed edge properties.
	propConstraint = "constraint" // DEPENDS_ON.constraint (string, e.g. "^1.4.0")
)

// Fixed identities for the atomicity demonstration. They are deliberately
// literal (never seed-derived) so the survivor and phantom are byte-stable
// across seeds, and shaped so they cannot collide with a generated package
// name (which is always "<prefix>-<noun>-<index>" with a numeric suffix).
const (
	// survivor* names the committed transaction that must survive the reopen.
	survivorPkgKey           = "hotfix-security-pkg"
	survivorRelKey           = "hotfix-security-pkg@2.0.0"
	survivorVersion          = "2.0.0"
	survivorDownloads  int64 = 4_200_000
	survivorConstraint       = "^1.0.0"

	// phantom* names the intentionally aborted transaction that must leave no
	// trace. Its release declares a self-dependency on its own owning package,
	// which violates the supply-chain invariant and triggers the rollback.
	phantomPkgKey           = "phantom-rogue-pkg"
	phantomRelKey           = "phantom-rogue-pkg@9.9.9"
	phantomVersion          = "9.9.9"
	phantomDownloads  int64 = 9_000_000
	phantomConstraint       = "^9.0.0"
)

// Fixed publish timestamps for the survivor and phantom releases, anchored to
// constants rather than the wall clock so the demonstration stays reproducible.
// Immutable after init.
var (
	survivorPub = time.Date(2024, time.June, 1, 0, 0, 0, 0, time.UTC)
	phantomPub  = time.Date(2023, time.March, 15, 0, 0, 0, 0, time.UTC)
)

// config captures every scale and shape knob of the example. The zero
// value is not valid; build one with defaultConfig and override fields
// from flags (see main) or construct one directly (see the regression
// test).
type config struct {
	packages int   // number of :Package nodes (each owns one :Release)
	depsMin  int   // minimum DEPENDS_ON out-degree per release (inclusive)
	depsMax  int   // maximum DEPENDS_ON out-degree per release (inclusive)
	batch    int   // packages processed between context-cancellation checks
	seed     int64 // RNG seed; fixes the deterministic data shape

	// checkpointWALBytes overrides the WAL growth that triggers a background
	// checkpoint (zero: the engine default). It has no flag: the regression
	// test lowers it so a small run retires WAL segments, the condition an
	// observable-scale run reaches with the default.
	checkpointWALBytes int64
}

// defaultConfig returns a small, deterministic configuration whose
// recovered facts the regression test pins. Persistence I/O makes a run
// markedly slower than an in-memory build, so the default is kept modest:
// it persists, checkpoints and recovers in well under a second, leaving the
// short-layer 60 s package budget untouched.
func defaultConfig() config {
	return config{
		packages: 300,
		depsMin:  2,
		depsMax:  6,
		batch:    50,
		seed:     1,
	}
}

// validate rejects a configuration that cannot produce the requested
// shape — for instance more dependencies than there are other packages
// to depend on. It is checked once, at the boundary, before any work.
func (c config) validate() error {
	switch {
	case c.packages <= 0:
		return fmt.Errorf("packages must be > 0, got %d", c.packages)
	case c.depsMin < 0 || c.depsMax < c.depsMin:
		return fmt.Errorf("require 0 <= depsMin <= depsMax, got [%d,%d]", c.depsMin, c.depsMax)
	case c.depsMax >= c.packages:
		return fmt.Errorf("depsMax (%d) exceeds packages-1 (%d): not enough distinct dependencies", c.depsMax, c.packages-1)
	case c.batch <= 0:
		return fmt.Errorf("batch must be > 0, got %d", c.batch)
	case c.checkpointWALBytes < 0:
		return fmt.Errorf("checkpointWALBytes must be >= 0, got %d", c.checkpointWALBytes)
	}
	return nil
}

func main() {
	cfg := defaultConfig()
	flag.IntVar(&cfg.packages, "packages", cfg.packages, "number of Package nodes (each owns one Release)")
	flag.IntVar(&cfg.depsMin, "deps-min", cfg.depsMin, "minimum DEPENDS_ON out-degree per release")
	flag.IntVar(&cfg.depsMax, "deps-max", cfg.depsMax, "maximum DEPENDS_ON out-degree per release")
	flag.IntVar(&cfg.batch, "batch", cfg.batch, "packages processed between context-cancellation checks")
	flag.Int64Var(&cfg.seed, "seed", cfg.seed, "RNG seed (fixes the deterministic data shape)")
	prof := exprof.Bind(flag.CommandLine)
	flag.Parse()

	if err := prof.Run(os.Stdout, func() error {
		return run(context.Background(), os.Stdout, cfg)
	}); err != nil {
		log.Fatal(err)
	}
}

// run drives the full persistence walk-through — committed transactions on
// a paged store, a clean close, then recovery from disk — and writes a
// report to w. Bare lines carry deterministic facts (recovered counts and
// sampled property values, reproducible for a fixed seed); lines prefixed
// with "# " carry volatile telemetry (throughput, on-disk bytes, recovery
// wall-clock and heap figures) that varies per run and per machine. All
// output goes to w so a test can capture and assert the deterministic
// lines; run returns wrapped errors rather than terminating the process.
// The temp directory it persists to is never written to w, so the report
// stays deterministic.
func run(ctx context.Context, w io.Writer, cfg config) error {
	if err := cfg.validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}

	fmt.Fprintf(w, "config.packages=%d\n", cfg.packages)
	fmt.Fprintf(w, "config.deps=[%d,%d]\n", cfg.depsMin, cfg.depsMax)
	fmt.Fprintf(w, "config.batch=%d\n", cfg.batch)
	fmt.Fprintf(w, "config.seed=%d\n", cfg.seed)

	dir, err := os.MkdirTemp("", "gograph-ex04-")
	if err != nil {
		return fmt.Errorf("MkdirTemp: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	// Phase 1: build the graph through WAL-committed transactions, then run the
	// committed-survivor / aborted-phantom atomicity contrast on the same store.
	stats, rb, err := commit(ctx, dir, cfg, w)
	if err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Phase 2: reopen the closed store from disk, proving
	// the committed data survived and the aborted transaction left no trace.
	if err := restore(ctx, dir, cfg, &stats, &rb, w); err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	return nil
}

// commitStats reports the realised shape of the write phase (the random
// degrees mean the edge total is not known until the graph is built) plus
// the wall-clock cost, the on-disk footprint, and a sample package coord
// used to anchor the recovered-property assertions.
type commitStats struct {
	samplePub   time.Time
	sampleCoord string // coord of release[0], anchors the recovered-value facts
	packages    int
	releases    int
	publishedE  int
	dependsOnE  int
	commits     int
	elapsed     time.Duration
	walBytes    uint64
	dataBytes   uint64
	sampleDls   int64 // package[0].downloads, asserted after recovery

	// oracle is what every acknowledged genesis transaction wrote, one entry
	// per package in commit order. The recovered graph is checked against it
	// (see verifyOracle): each transaction must be wholly present.
	oracle []txOracle
}

// txOracle records everything one genesis transaction (one package) wrote:
// the Package and Release nodes with their typed properties, the PUBLISHED
// edge, and each DEPENDS_ON edge with its constraint. It is the example's own
// record of acknowledged writes, independent of the store.
type txOracle struct {
	pkg, rel    string
	language    string
	downloads   int64
	published   time.Time
	deps        []int    // indexes into oracle of the DEPENDS_ON targets
	constraints []string // constraint of deps[k]
}

// rollbackStats captures the atomicity demonstration: the committed survivor,
// the intentionally aborted phantom, the pre-transaction baseline the abort
// must not disturb, and the WAL's structural proof that the abort wrote
// nothing. The pre-tx baseline is read from the store at one snapshot after
// the survivor commit and before the phantom transaction, so it is the durable
// state as of the last commit — exactly what the recovered graph must equal.
type rollbackStats struct {
	survivorDep string // the DEPENDS_ON target of the committed survivor
	phantomDep  string // the (self-referential) DEPENDS_ON target of the phantom

	opsAttempted  int    // mutations buffered by the aborted phantom transaction (K)
	walMarkers    int    // COMMIT records in the retained WAL (<= committed transactions)
	phantomFrames int    // WAL frames whose payload contains the phantom name (must be 0)
	retiredSegs   uint64 // WAL segments retired by checkpoints before the close

	pre storeState // the store's state at the pre-tx baseline
}

// storeState is the shape of a store at one snapshot: node and relationship
// counts, distinct labels in use, and the total of node properties.
type storeState struct {
	nodes     uint64
	edges     uint64
	labels    int
	nodeProps int
}

// commit builds the seeded supply-chain graph entirely through committed
// transactions on a new paged store in dir -- one transaction per package
// (package node, release node, and their PUBLISHED/DEPENDS_ON edges) -- then
// runs the committed-survivor / aborted-phantom atomicity contrast on the same
// store, and closes it (final checkpoint). It returns the realised shape, the
// atomicity demonstration's facts, and the on-disk byte footprint. The write
// loop polls ctx for cancellation every cfg.batch packages.
//
// one linear build pipeline: nodes+labels+props, then edges+props, one tx per package.
func commit(ctx context.Context, dir string, cfg config, w io.Writer) (commitStats, rollbackStats, error) {
	//nolint:gosec // G404: a seeded math/rand is intentional — the example must
	// reproduce a fixed dataset for a given -seed; crypto/rand would defeat that.
	rng := rand.New(rand.NewSource(cfg.seed))
	start := time.Now()

	walPath := filepath.Join(dir, paged.WALFileName)
	o, err := openStore(ctx, dir, cfg.checkpointWALBytes)
	if err != nil {
		return commitStats{}, rollbackStats{}, fmt.Errorf("store.OpenPaged: %w", err)
	}
	ts := o.Store()

	// Pre-draw the package facts so dependency edges (added in the same
	// pass) can reference any other package's stable key by index.
	pkgKeys := make([]string, cfg.packages)
	relKeys := make([]string, cfg.packages)
	downloads := make([]int64, cfg.packages)
	for i := 0; i < cfg.packages; i++ {
		name := packageName(rng, i)
		version := semver(rng)
		pkgKeys[i] = name
		relKeys[i] = name + "@" + version
		downloads[i] = int64(rng.Intn(50_000_000))
	}

	st := commitStats{packages: cfg.packages, releases: cfg.packages, oracle: make([]txOracle, cfg.packages)}
	st.sampleCoord = relKeys[0]
	st.sampleDls = downloads[0]

	deps := make(map[int]struct{}, cfg.depsMax)
	for i := 0; i < cfg.packages; i++ {
		if i%cfg.batch == 0 {
			if err := ctx.Err(); err != nil {
				return commitStats{}, rollbackStats{}, errors.Join(err, closeStore(ctx, o))
			}
		}
		tx := ts.Begin()

		// Package node, its label and typed properties.
		pkg, rel := pkgKeys[i], relKeys[i]
		want := &st.oracle[i]
		want.pkg, want.rel = pkg, rel
		want.language, want.downloads = languages[i%len(languages)], downloads[i]
		if err := txSetNode(tx, pkg, labelPackage); err != nil {
			return commitStats{}, rollbackStats{}, abort(ctx, tx, o, err)
		}
		if err := tx.SetNodeProperty(pkg, propName, lpg.StringValue(pkg)); err != nil {
			return commitStats{}, rollbackStats{}, abort(ctx, tx, o, fmt.Errorf("set %s.name: %w", pkg, err))
		}
		if err := tx.SetNodeProperty(pkg, propLanguage, lpg.StringValue(want.language)); err != nil {
			return commitStats{}, rollbackStats{}, abort(ctx, tx, o, fmt.Errorf("set %s.language: %w", pkg, err))
		}
		if err := tx.SetNodeProperty(pkg, propDownloads, lpg.Int64Value(downloads[i])); err != nil {
			return commitStats{}, rollbackStats{}, abort(ctx, tx, o, fmt.Errorf("set %s.downloads: %w", pkg, err))
		}

		// Release node, its label and typed properties.
		published := isoPublish(rng)
		want.published = published
		if i == 0 {
			st.samplePub = published
		}
		if err := txSetNode(tx, rel, labelRelease); err != nil {
			return commitStats{}, rollbackStats{}, abort(ctx, tx, o, err)
		}
		if err := tx.SetNodeProperty(rel, propCoord, lpg.StringValue(rel)); err != nil {
			return commitStats{}, rollbackStats{}, abort(ctx, tx, o, fmt.Errorf("set %s.coord: %w", rel, err))
		}
		if err := tx.SetNodeProperty(rel, propVersion, lpg.StringValue(versionOf(rel))); err != nil {
			return commitStats{}, rollbackStats{}, abort(ctx, tx, o, fmt.Errorf("set %s.version: %w", rel, err))
		}
		if err := tx.SetNodeProperty(rel, propPublishedt, lpg.TimeValue(published)); err != nil {
			return commitStats{}, rollbackStats{}, abort(ctx, tx, o, fmt.Errorf("set %s.published: %w", rel, err))
		}

		// PUBLISHED edge: the package owns its release (weight = 1).
		if err := txAddLabeledEdge(tx, pkg, rel, 1, relPublished); err != nil {
			return commitStats{}, rollbackStats{}, abort(ctx, tx, o, err)
		}
		st.publishedE++

		// DEPENDS_ON edges: the release declares a random number of
		// dependencies on other packages, each with a version constraint
		// and an int64 weight (the dependency rank).
		degree := cfg.depsMin + rng.Intn(cfg.depsMax-cfg.depsMin+1)
		clear(deps)
		for len(deps) < degree {
			j := rng.Intn(cfg.packages)
			if j != i {
				deps[j] = struct{}{}
			}
		}
		rank := int64(1)
		want.deps = make([]int, 0, len(deps))
		want.constraints = make([]string, 0, len(deps))
		for j := range deps {
			if err := txAddLabeledEdge(tx, rel, pkgKeys[j], rank, relDependsOn); err != nil {
				return commitStats{}, rollbackStats{}, abort(ctx, tx, o, err)
			}
			constraint := constraintOf(rng)
			if err := tx.SetEdgeProperty(rel, pkgKeys[j], propConstraint, lpg.StringValue(constraint)); err != nil {
				return commitStats{}, rollbackStats{}, abort(ctx, tx, o, fmt.Errorf("set constraint: %w", err))
			}
			want.deps = append(want.deps, j)
			want.constraints = append(want.constraints, constraint)
			st.dependsOnE++
			rank++
		}

		if err := tx.Commit(); err != nil {
			return commitStats{}, rollbackStats{}, errors.Join(fmt.Errorf("commit tx at package %d: %w", i, err), closeStore(ctx, o))
		}
		st.commits++
	}

	// Atomicity demonstration on the same store and WAL: commit a survivor
	// publication, then attempt a phantom publication that violates the
	// supply-chain invariant and abort it with Rollback. The survivor must
	// survive the reopen; the phantom must leave no trace.
	rb, err := demonstrateAtomicRollback(ctx, o, pkgKeys[0])
	if err != nil {
		return commitStats{}, rollbackStats{}, errors.Join(fmt.Errorf("atomic-rollback demo: %w", err), closeStore(ctx, o))
	}
	st.commits++ // the committed survivor transaction

	// Close: the final checkpoint writes every dirty page back to the data
	// files and logs a checkpoint record; then the WAL closes. It reflects the
	// graph after the survivor commit and the phantom rollback, so the phantom
	// is absent from the data files by construction.
	if err := closeStore(ctx, o); err != nil {
		return commitStats{}, rollbackStats{}, fmt.Errorf("close: %w", err)
	}

	// Structural evidence, read straight from the closed WAL: not a single byte
	// of the aborted phantom anywhere in the retained log, and no more COMMIT
	// records than committed transactions. The count is a bound, not an
	// equality: a background checkpoint retires the WAL segments before its
	// redo position, and their COMMIT records go with them (decision D616).
	// Atomicity of every acknowledged transaction is proved on the recovered
	// data instead (verifyOracle).
	rb.walMarkers, rb.phantomFrames, rb.retiredSegs, err = inspectWAL(walPath, phantomPkgKey)
	if err != nil {
		return commitStats{}, rollbackStats{}, fmt.Errorf("inspectWAL: %w", err)
	}

	st.elapsed = time.Since(start)
	st.walBytes = dirSize(wal.SegmentDir(walPath)) + fileSize(walPath)
	st.dataBytes = dirSize(filepath.Join(dir, pagefile.PagesDir))

	// Deterministic facts: the realised shape the recovery phase must match.
	fmt.Fprintf(w, "nodes.packages=%d\n", st.packages)
	fmt.Fprintf(w, "nodes.releases=%d\n", st.releases)
	fmt.Fprintf(w, "edges.published=%d\n", st.publishedE)
	fmt.Fprintf(w, "edges.depends_on=%d\n", st.dependsOnE)

	// Deterministic facts of the atomicity demonstration.
	fmt.Fprintf(w, "survivor.committed=1\n")
	fmt.Fprintf(w, "rollback.ops_attempted=%d\n", rb.opsAttempted)
	markersBounded := rb.walMarkers <= st.commits
	fmt.Fprintf(w, "wal.markers_within_commits=%d\n", b2i(markersBounded))
	fmt.Fprintf(w, "wal.phantom_frames=%d\n", rb.phantomFrames)

	// Fail-stop: the retained WAL must carry at most one COMMIT per committed
	// transaction and no trace of the aborted one. More COMMIT records than
	// commits means the rolled-back transaction leaked to the durable log — an
	// Atomicity violation, surfaced, not hidden.
	if !markersBounded {
		return commitStats{}, rollbackStats{}, fmt.Errorf(
			"ATOMICITY VIOLATION: the retained WAL holds %d COMMIT records, more than the %d committed transactions; the aborted transaction may have leaked one",
			rb.walMarkers, st.commits)
	}
	if rb.phantomFrames != 0 {
		return commitStats{}, rollbackStats{}, fmt.Errorf(
			"ATOMICITY VIOLATION: the aborted transaction's identity appears in %d WAL frame(s); a rolled-back mutation reached the durable log",
			rb.phantomFrames)
	}

	// Volatile telemetry: write throughput and on-disk footprint.
	edges := st.publishedE + st.dependsOnE
	fmt.Fprintf(w, "# commit.elapsed=%s\n", st.elapsed.Round(time.Millisecond))
	fmt.Fprintf(w, "# commit.tx_rate=%.0f tx/s\n", rate(st.commits, st.elapsed))
	fmt.Fprintf(w, "# commit.edge_rate=%.0f edges/s\n", rate(edges, st.elapsed))
	fmt.Fprintf(w, "# wal.commit_markers=%d\n", rb.walMarkers)
	fmt.Fprintf(w, "# wal.retired_segments=%d\n", rb.retiredSegs)
	fmt.Fprintf(w, "# disk.wal_bytes=%s\n", humanBytes(st.walBytes))
	fmt.Fprintf(w, "# disk.data_bytes=%s\n", humanBytes(st.dataBytes))
	fmt.Fprintf(w, "# disk.bytes_per_edge=%.1f\n", safeDiv(float64(st.walBytes+st.dataBytes), float64(edges)))
	return st, rb, nil
}

// restore reopens the store from disk with store.OpenPaged — which recovers
// the WAL tail after the last checkpoint — and verifies the recovered shape
// and a few sampled property values against the write phase. Deterministic
// facts are the recovered counts and sampled values; telemetry is the
// recovery wall-clock, its work, and the live heap before vs after the open.
//
// the recovery-verification step is a flat sequence of independent property round-trip checks.
func restore(ctx context.Context, dir string, cfg config, st *commitStats, rb *rollbackStats, w io.Writer) (err error) {
	before := readMem()

	start := time.Now()
	o, err := openStore(ctx, dir, cfg.checkpointWALBytes)
	if err != nil {
		return fmt.Errorf("store.OpenPaged: %w", err)
	}
	elapsed := time.Since(start)
	defer func() { err = errors.Join(err, closeStore(ctx, o)) }()
	after := readMem()
	// A damaged WAL is fail-stop: the open refuses it (handled above); the
	// outcome's IsClean reports a benign torn final frame as clean.
	out := o.PagedRecovery()
	if out == nil {
		return errors.New("recovery: no paged recovery outcome")
	}
	if !out.IsClean() {
		return fmt.Errorf("recovery: unclean WAL: %w", out.TailErr)
	}

	pg := o.Paged()
	g := o.Graph()
	rec, err := readState(ctx, pg)
	if err != nil {
		return fmt.Errorf("read recovered state: %w", err)
	}

	// Deterministic facts: the recovered shape must match what was committed.
	fmt.Fprintf(w, "recovered.nodes=%d\n", rec.nodes)
	fmt.Fprintf(w, "recovered.edges=%d\n", rec.edges)
	fmt.Fprintf(w, "recovered.labels=%d\n", rec.labels)
	fmt.Fprintf(w, "recovered.checkpoint_found=%t\n", out.CheckpointFound)

	// Sampled property round-trip: prove typed values of three kinds
	// (string, int64, timestamp) survived the commit -> checkpoint ->
	// recovery cycle. These are deterministic for a fixed seed.
	pkg := nameOf(st.sampleCoord)
	if err := wantLabel(ctx, g, pkg, labelPackage); err != nil {
		return err
	}
	if err := wantLabel(ctx, g, st.sampleCoord, labelRelease); err != nil {
		return err
	}
	if ok, err := relOfType(ctx, pg, pkg, st.sampleCoord, relPublished); err != nil || !ok {
		return errors.Join(fmt.Errorf("recovered edge %q-[%s]->%q lost its type", pkg, relPublished, st.sampleCoord), err)
	}

	if err := wantString(ctx, g, pkg, propName, pkg); err != nil {
		return err
	}
	fmt.Fprintf(w, "recovered.sample_name=%s\n", pkg)

	if err := wantInt64(ctx, g, pkg, propDownloads, st.sampleDls); err != nil {
		return err
	}
	fmt.Fprintf(w, "recovered.sample_downloads=%d\n", st.sampleDls)

	if err := wantString(ctx, g, st.sampleCoord, propCoord, st.sampleCoord); err != nil {
		return err
	}
	fmt.Fprintf(w, "recovered.sample_coord=%s\n", st.sampleCoord)

	if err := wantTime(ctx, g, st.sampleCoord, propPublishedt, st.samplePub); err != nil {
		return err
	}
	fmt.Fprintf(w, "recovered.sample_published=%s\n", st.samplePub.UTC().Format("2006-01-02"))

	// ── Atomicity of every acknowledged transaction ──────────────────────────
	// Check the recovered graph against the example's own record of what each
	// genesis transaction wrote: every one must be wholly present, none partial
	// and none lost (decision D616). The node and relationship totals must also
	// equal the genesis build plus the survivor, so nothing extra survived.
	ov, err := verifyOracle(ctx, pg, g, st.oracle)
	if err != nil {
		return err
	}
	wantNodes := uint64(2*st.packages + 2)                 //nolint:gosec // G115: a count of nodes this run created, never negative
	wantEdges := uint64(st.publishedE + st.dependsOnE + 2) //nolint:gosec // G115: a count of edges this run created, never negative
	countsMatch := rec.nodes == wantNodes && rec.edges == wantEdges
	fmt.Fprintf(w, "oracle.tx_whole=%d\n", ov.whole)
	fmt.Fprintf(w, "oracle.tx_partial=%d\n", ov.partial)
	fmt.Fprintf(w, "oracle.tx_absent=%d\n", ov.absent)
	fmt.Fprintf(w, "oracle.counts_match=%d\n", b2i(countsMatch))
	if ov.partial != 0 {
		return fmt.Errorf("ATOMICITY VIOLATION: %d acknowledged transaction(s) recovered partially (first: package %q)",
			ov.partial, ov.firstBad)
	}
	if ov.absent != 0 {
		return fmt.Errorf("DURABILITY VIOLATION: %d acknowledged transaction(s) lost after reopen (first: package %q)",
			ov.absent, ov.firstBad)
	}
	if !countsMatch {
		return fmt.Errorf("CONSISTENCY VIOLATION: recovered %d nodes and %d edges, want %d and %d (genesis + survivor)",
			rec.nodes, rec.edges, 2*st.packages+2, st.publishedE+st.dependsOnE+2)
	}

	// ── Atomicity of the aborted transaction ─────────────────────────────────
	// Count how many of the phantom transaction's entities (nodes, labels, node
	// property, both edges, edge property) survived into the recovered graph.
	// Atomicity on the abort path demands zero.
	applied, err := countPhantomSurvivors(ctx, pg, g, rb)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "rollback.applied_after_reopen=%d\n", applied)

	// The recovered graph must equal the pre-transaction baseline exactly —
	// same node, edge, label and node-property counts.
	matches := rec == rb.pre
	fmt.Fprintf(w, "state.matches_pre_tx=%d\n", b2i(matches))

	// The committed survivor, by contrast, must be fully present.
	survived, err := survivorPresent(ctx, pg, g, rb)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "survivor.present=%d\n", b2i(survived))

	// Fail-stop: a rolled-back mutation that survived, a pre-tx baseline that
	// drifted, or a lost committed survivor is an ACID violation — surface it
	// with the concrete divergence rather than reporting success.
	if applied != 0 {
		return fmt.Errorf(
			"ATOMICITY VIOLATION: %d entit(y/ies) of the rolled-back transaction (%s / %s) survived into the recovered graph",
			applied, phantomPkgKey, phantomRelKey)
	}
	if !matches {
		return fmt.Errorf(
			"ATOMICITY VIOLATION: recovered state diverged from the pre-tx baseline (nodes %d want %d, edges %d want %d, labels %d want %d, node-props %d want %d)",
			rec.nodes, rb.pre.nodes, rec.edges, rb.pre.edges,
			rec.labels, rb.pre.labels, rec.nodeProps, rb.pre.nodeProps)
	}
	if !survived {
		return fmt.Errorf(
			"DURABILITY VIOLATION: the committed survivor %q was lost after reopen", survivorPkgKey)
	}

	// Volatile telemetry: recovery cost and work, and the live heap before and
	// after the open (after a forced GC, so it reflects reachable bytes). The
	// recovered graph is not loaded into memory: its pages are read on demand
	// through the page cache.
	fmt.Fprintf(w, "# recovery.elapsed=%s\n", elapsed.Round(time.Microsecond))
	fmt.Fprintf(w, "# recovery.wal_records=%d\n", out.Stats.Records)
	fmt.Fprintf(w, "# recovery.wal_commits=%d\n", out.Stats.Commits)
	fmt.Fprintf(w, "# recovery.redo_applied=%d\n", out.Stats.Applied)
	fmt.Fprintf(w, "# recovery.redo_skipped=%d\n", out.Stats.Skipped)
	fmt.Fprintf(w, "# recovery.losers=%d\n", len(out.Losers))
	fmt.Fprintf(w, "# mem.heap_before=%s\n", humanBytes(before.HeapAlloc))
	fmt.Fprintf(w, "# mem.heap_after=%s\n", humanBytes(after.HeapAlloc))
	fmt.Fprintf(w, "# mem.heap_growth=%s\n",
		humanBytes(saturatingSub(after.HeapAlloc, before.HeapAlloc)))
	return nil
}

// wantLabel returns an error when node does not carry label in the store.
func wantLabel(ctx context.Context, g *lpg.Graph[string, int64], node, label string) error {
	labels, err := g.NodeLabelsCtx(ctx, node)
	if err != nil {
		return fmt.Errorf("read labels of %q: %w", node, err)
	}
	for _, l := range labels {
		if l == label {
			return nil
		}
	}
	return fmt.Errorf("recovered node %q lost its %s label", node, label)
}

// wantString reads a recovered string node property and returns an error
// when it is missing or does not equal want — i.e. when the value failed to
// round-trip through the store.
func wantString(ctx context.Context, g *lpg.Graph[string, int64], node, key, want string) error {
	v, ok, err := g.NodePropertyCtx(ctx, node, key)
	if err != nil {
		return fmt.Errorf("read %s.%s: %w", node, key, err)
	}
	if !ok {
		return fmt.Errorf("recovered node %q lost its %s property", node, key)
	}
	if s, _ := v.String(); s != want {
		return fmt.Errorf("recovered %s.%s = %q, want %q", node, key, s, want)
	}
	return nil
}

// wantInt64 reads a recovered int64 node property and returns an error when
// it is missing or does not equal want.
func wantInt64(ctx context.Context, g *lpg.Graph[string, int64], node, key string, want int64) error {
	v, ok, err := g.NodePropertyCtx(ctx, node, key)
	if err != nil {
		return fmt.Errorf("read %s.%s: %w", node, key, err)
	}
	if !ok {
		return fmt.Errorf("recovered node %q lost its %s property", node, key)
	}
	if n, _ := v.Int64(); n != want {
		return fmt.Errorf("recovered %s.%s = %d, want %d", node, key, n, want)
	}
	return nil
}

// wantTime reads a recovered timestamp node property and returns an error
// when it is missing or does not equal want.
func wantTime(ctx context.Context, g *lpg.Graph[string, int64], node, key string, want time.Time) error {
	v, ok, err := g.NodePropertyCtx(ctx, node, key)
	if err != nil {
		return fmt.Errorf("read %s.%s: %w", node, key, err)
	}
	if !ok {
		return fmt.Errorf("recovered node %q lost its %s property", node, key)
	}
	if tm, _ := v.Time(); !tm.Equal(want) {
		return fmt.Errorf("recovered %s.%s = %v, want %v", node, key, tm, want)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Transaction helpers
// ─────────────────────────────────────────────────────────────────────────────

// txSetNode adds a node (idempotent) and attaches its label inside the
// transaction, so both are WAL-logged. SetNodeLabel implicitly creates the
// node if it is new, so an explicit AddNode is not required.
func txSetNode(tx *txn.Tx[string, int64], key, label string) error {
	if err := tx.SetNodeLabel(key, label); err != nil {
		return fmt.Errorf("SetNodeLabel %s/%s: %w", key, label, err)
	}
	return nil
}

// txAddLabeledEdge adds a weighted directed edge and tags it with relType,
// both inside the transaction. The store/txn commit folds the two ops into one
// relationship created with its type and int64 weight: a paged store fixes a
// relationship's type at creation.
func txAddLabeledEdge(tx *txn.Tx[string, int64], src, dst string, weight int64, relType string) error {
	if err := tx.AddEdge(src, dst, weight); err != nil {
		return fmt.Errorf("AddEdge %s-[%s]->%s: %w", src, relType, dst, err)
	}
	if err := tx.SetEdgeLabel(src, dst, relType); err != nil {
		return fmt.Errorf("SetEdgeLabel %s-[%s]->%s: %w", src, relType, dst, err)
	}
	return nil
}

// abort rolls the transaction back and closes the store, joining the
// triggering error with any rollback or close error, so a mid-batch failure
// leaves the half-built tx undone (Atomicity) and the store closed.
func abort(ctx context.Context, tx *txn.Tx[string, int64], o *store.Opened[string, int64], cause error) error {
	return errors.Join(cause, tx.Rollback(), closeStore(ctx, o))
}

// ─────────────────────────────────────────────────────────────────────────────
// Atomicity demonstration: a committed survivor vs an aborted phantom
// ─────────────────────────────────────────────────────────────────────────────

// demonstrateAtomicRollback runs the committed-survivor / aborted-phantom
// contrast on the store o, sharing the same WAL as the genesis build. It
// commits a well-formed "survivor" publication (which must persist), reads
// the store's state as the pre-transaction baseline, then buffers a "phantom"
// publication and aborts it with Rollback because its release declares a
// DEPENDS_ON its own owning package — a self-dependency the supply-chain
// invariant forbids. survivorDep is an existing package the survivor legitimately
// depends on (genesis package 0). It returns the demonstration's facts; the WAL
// marker/phantom-frame counts are filled in by the caller after the WAL closes.
func demonstrateAtomicRollback(ctx context.Context, o *store.Opened[string, int64], survivorDep string) (rollbackStats, error) {
	rb := rollbackStats{survivorDep: survivorDep, phantomDep: phantomPkgKey}
	ts := o.Store()

	// (a) The committed survivor — a routine publication that satisfies every
	// invariant, so it commits and must survive the reopen.
	if err := commitSurvivor(ts, survivorDep); err != nil {
		return rollbackStats{}, fmt.Errorf("survivor: %w", err)
	}

	// Capture the pre-transaction baseline: the durable state as of the last
	// commit, against which the aborted transaction must leave no trace.
	pre, err := readState(ctx, o.Paged())
	if err != nil {
		return rollbackStats{}, fmt.Errorf("baseline: %w", err)
	}
	rb.pre = pre

	// (b) The aborted phantom — a publication buffered in full, then rolled
	// back because it violates the supply-chain invariant.
	k, err := attemptPhantom(ts, phantomPkgKey, rb.phantomDep)
	if err != nil {
		return rollbackStats{}, fmt.Errorf("phantom: %w", err)
	}
	rb.opsAttempted = k
	return rb, nil
}

// commitSurvivor buffers a well-formed publication and commits it, so the whole
// transaction becomes durable and must survive the reopen. survivorDep is the
// existing package it declares a DEPENDS_ON edge to.
func commitSurvivor(store *txn.Store[string, int64], survivorDep string) error {
	tx := store.Begin()
	if _, err := buildPublication(tx, survivorPkgKey, survivorRelKey,
		survivorDownloads, survivorVersion, survivorPub, survivorDep, survivorConstraint); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("build: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// attemptPhantom buffers a full publication for owningPkg/phantomRelKey whose
// release declares a DEPENDS_ON edge to depTarget, then enforces the
// supply-chain invariant that a release must not depend on its own owning
// package. Because depTarget is owningPkg here, the invariant is violated and
// the whole transaction is rolled back: Atomicity guarantees none of the k
// buffered mutations reach the WAL or the graph. It returns k, the number of
// mutations that were buffered before the abort.
func attemptPhantom(store *txn.Store[string, int64], owningPkg, depTarget string) (int, error) {
	tx := store.Begin()
	k, err := buildPublication(tx, owningPkg, phantomRelKey,
		phantomDownloads, phantomVersion, phantomPub, depTarget, phantomConstraint)
	if err != nil {
		_ = tx.Rollback()
		return 0, fmt.Errorf("build: %w", err)
	}
	// Consistency invariant: a Release must not DEPENDS_ON its own owning
	// Package. When the buffered publication violates it, abort before commit.
	if depTarget == owningPkg {
		if rerr := tx.Rollback(); rerr != nil {
			return 0, fmt.Errorf("rollback: %w", rerr)
		}
		return k, nil
	}
	if cerr := tx.Commit(); cerr != nil {
		return 0, fmt.Errorf("commit: %w", cerr)
	}
	return k, nil
}

// buildPublication buffers a complete package publication into tx — the Package
// and Release nodes with their labels and typed properties, the PUBLISHED edge,
// and one DEPENDS_ON edge (with a version-constraint property) to depTarget —
// and returns the number of mutations buffered. It neither commits nor rolls
// back: the caller owns the transaction's fate, so the committed survivor and
// the aborted phantom go through this one builder and differ only in whether
// the caller calls Commit or Rollback.
func buildPublication(tx *txn.Tx[string, int64], pkg, rel string, downloads int64, version string, published time.Time, depTarget, constraint string) (int, error) {
	ops := 0
	add := func(err error) error {
		if err == nil {
			ops++
		}
		return err
	}

	// Package node, label and typed properties.
	if err := add(tx.SetNodeLabel(pkg, labelPackage)); err != nil {
		return ops, fmt.Errorf("pkg label: %w", err)
	}
	if err := add(tx.SetNodeProperty(pkg, propName, lpg.StringValue(pkg))); err != nil {
		return ops, fmt.Errorf("pkg name: %w", err)
	}
	if err := add(tx.SetNodeProperty(pkg, propLanguage, lpg.StringValue("Go"))); err != nil {
		return ops, fmt.Errorf("pkg language: %w", err)
	}
	if err := add(tx.SetNodeProperty(pkg, propDownloads, lpg.Int64Value(downloads))); err != nil {
		return ops, fmt.Errorf("pkg downloads: %w", err)
	}

	// Release node, label and typed properties.
	if err := add(tx.SetNodeLabel(rel, labelRelease)); err != nil {
		return ops, fmt.Errorf("rel label: %w", err)
	}
	if err := add(tx.SetNodeProperty(rel, propCoord, lpg.StringValue(rel))); err != nil {
		return ops, fmt.Errorf("rel coord: %w", err)
	}
	if err := add(tx.SetNodeProperty(rel, propVersion, lpg.StringValue(version))); err != nil {
		return ops, fmt.Errorf("rel version: %w", err)
	}
	if err := add(tx.SetNodeProperty(rel, propPublishedt, lpg.TimeValue(published))); err != nil {
		return ops, fmt.Errorf("rel published: %w", err)
	}

	// PUBLISHED edge: the package owns its release (weight = 1).
	if err := add(tx.AddEdge(pkg, rel, 1)); err != nil {
		return ops, fmt.Errorf("PUBLISHED edge: %w", err)
	}
	if err := add(tx.SetEdgeLabel(pkg, rel, relPublished)); err != nil {
		return ops, fmt.Errorf("PUBLISHED label: %w", err)
	}

	// DEPENDS_ON edge to depTarget, with a version-constraint property.
	if err := add(tx.AddEdge(rel, depTarget, 1)); err != nil {
		return ops, fmt.Errorf("DEPENDS_ON edge: %w", err)
	}
	if err := add(tx.SetEdgeLabel(rel, depTarget, relDependsOn)); err != nil {
		return ops, fmt.Errorf("DEPENDS_ON label: %w", err)
	}
	if err := add(tx.SetEdgeProperty(rel, depTarget, propConstraint, lpg.StringValue(constraint))); err != nil {
		return ops, fmt.Errorf("DEPENDS_ON constraint: %w", err)
	}

	return ops, nil
}

// inspectWAL reads the closed WAL back frame by frame and returns the number of
// COMMIT records it holds and the number of frames whose raw payload contains
// phantom (the aborted transaction's package name — the string codec stores raw
// UTF-8, so any page change carrying the phantom's key or name would leave its
// bytes here). For a correct module the COMMIT count equals the number of
// committed transactions and the phantom-frame count is zero: the aborted
// transaction was buffered in its store/txn op buffer and rolled back before
// commit, so it never began a storage transaction and wrote nothing.
func inspectWAL(walPath, phantom string) (markers, phantomFrames int, retired uint64, err error) {
	retired, err = retiredSegments(walPath)
	if err != nil {
		return 0, 0, 0, err
	}
	l, err := wal.OpenLogWithOptions(walPath, wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		return 0, 0, 0, fmt.Errorf("wal.OpenLogWithOptions: %w", err)
	}
	defer func() { err = errors.Join(err, l.Close()) }()

	needle := []byte(phantom)
	for f := range l.Frames() {
		rec, derr := wal.DecodeRecord(f.Payload)
		if derr != nil {
			return markers, phantomFrames, retired, fmt.Errorf("decode WAL record: %w", derr)
		}
		if rec.Type() == wal.RecCommit {
			markers++
		}
		if bytes.Contains(f.Payload, needle) {
			phantomFrames++
		}
	}
	if te := l.TailError(); te != nil {
		return markers, phantomFrames, retired, fmt.Errorf("wal tail: %w", te)
	}
	return markers, phantomFrames, retired, nil
}

// retiredSegments returns how many WAL segments checkpoints have retired:
// segments are numbered consecutively from 1 (store/wal/FORMAT.md), so the
// lowest segment number still present, minus one, is the retired count.
func retiredSegments(walPath string) (uint64, error) {
	entries, err := os.ReadDir(wal.SegmentDir(walPath))
	if err != nil {
		return 0, fmt.Errorf("read WAL segment directory: %w", err)
	}
	var lowest uint64
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".wal")
		if !ok {
			continue
		}
		n, perr := strconv.ParseUint(name, 16, 64)
		if perr != nil || n == 0 {
			continue
		}
		if lowest == 0 || n < lowest {
			lowest = n
		}
	}
	if lowest == 0 {
		return 0, nil
	}
	return lowest - 1, nil
}

// readState reads the shape of the store pg at one snapshot: the node and
// relationship counts, the distinct labels in use, and the total of node
// properties, counted by one scan of every node with its property cursor. It
// is used for the pre-tx baseline and for the recovered graph, which must
// carry exactly the same figures — a rolled-back write would inflate one.
func readState(ctx context.Context, pg *paged.Graph[string, int64]) (st storeState, err error) {
	snap := pg.BeginRead()
	defer pg.EndRead(snap)
	v, ok := pg.PagedView(snap).(*paged.ReadView[string, int64])
	if !ok {
		return st, fmt.Errorf("paged view: unexpected type %T", pg.PagedView(snap))
	}
	if st.nodes, err = v.Order(ctx); err != nil {
		return st, fmt.Errorf("order: %w", err)
	}
	if st.edges, err = v.Size(ctx); err != nil {
		return st, fmt.Errorf("size: %w", err)
	}
	labels, err := v.LabelsInUse(ctx)
	if err != nil {
		return st, fmt.Errorf("labels in use: %w", err)
	}
	st.labels = len(labels)

	k := pg.Kernel()
	nc, pc := k.NodeCursor(), k.PropertyCursor()
	defer nc.Close()
	defer pc.Close()
	nc.Scan(ctx, v.PagedSnapshot(), 0, 0)
	for nc.Next() {
		if err := nc.Properties(pc); err != nil {
			return st, fmt.Errorf("properties of node %d: %w", nc.ID(), err)
		}
		for pc.Next() {
			st.nodeProps++
		}
		if err := pc.Err(); err != nil {
			return st, fmt.Errorf("properties of node %d: %w", nc.ID(), err)
		}
	}
	if err := nc.Err(); err != nil {
		return st, fmt.Errorf("node scan: %w", err)
	}
	return st, nil
}

// withView runs fn on a read view of pg pinned at one snapshot.
func withView(pg *paged.Graph[string, int64], fn func(v *paged.ReadView[string, int64]) error) error {
	snap := pg.BeginRead()
	defer pg.EndRead(snap)
	v, ok := pg.PagedView(snap).(*paged.ReadView[string, int64])
	if !ok {
		return fmt.Errorf("paged view: unexpected type %T", pg.PagedView(snap))
	}
	return fn(v)
}

// relOfType reports whether a relationship of type typ runs from src to dst.
func relOfType(ctx context.Context, pg *paged.Graph[string, int64], src, dst, typ string) (found bool, err error) {
	err = withView(pg, func(v *paged.ReadView[string, int64]) error {
		s, okS, err := v.NodeIDOf(ctx, src)
		if err != nil || !okS {
			return err
		}
		d, okD, err := v.NodeIDOf(ctx, dst)
		if err != nil || !okD {
			return err
		}
		rels, err := v.RelsBetween(ctx, s, d)
		if err != nil {
			return err
		}
		for _, r := range rels {
			if r.Type == typ {
				found = true
			}
		}
		return nil
	})
	return found, err
}

// nodeExists reports whether a node keyed key exists in pg.
func nodeExists(ctx context.Context, pg *paged.Graph[string, int64], key string) (ok bool, err error) {
	err = withView(pg, func(v *paged.ReadView[string, int64]) error {
		_, ok, err = v.NodeIDOf(ctx, key)
		return err
	})
	return ok, err
}

// hasLabel reports whether node carries label; an absent node has none.
func hasLabel(ctx context.Context, g *lpg.Graph[string, int64], node, label string) (bool, error) {
	labels, err := g.NodeLabelsCtx(ctx, node)
	if err != nil {
		return false, err
	}
	for _, l := range labels {
		if l == label {
			return true, nil
		}
	}
	return false, nil
}

// countPhantomSurvivors counts how many of the aborted phantom transaction's
// entities are present in the recovered graph: the two nodes, the node label,
// a node property, both edges, and the edge property. Atomicity on the abort
// path requires the result to be zero.
func countPhantomSurvivors(ctx context.Context, pg *paged.Graph[string, int64], g *lpg.Graph[string, int64], rb *rollbackStats) (int, error) {
	n := 0
	var errs []error
	count := func(present bool, err error) {
		errs = append(errs, err)
		if present && err == nil {
			n++
		}
	}
	count(nodeExists(ctx, pg, phantomPkgKey)) // phantom package node
	count(nodeExists(ctx, pg, phantomRelKey)) // phantom release node
	count(hasLabel(ctx, g, phantomPkgKey, labelPackage))
	_, ok, err := g.NodePropertyCtx(ctx, phantomPkgKey, propName)
	count(ok, err)                                      // phantom node property
	count(g.HasEdge(ctx, phantomPkgKey, phantomRelKey)) // phantom PUBLISHED edge
	count(g.HasEdge(ctx, phantomRelKey, rb.phantomDep)) // phantom DEPENDS_ON (self-dependency) edge
	_, ok, err = g.EdgePropertyCtx(ctx, phantomRelKey, rb.phantomDep, propConstraint)
	count(ok, err) // phantom edge property
	if err := errors.Join(errs...); err != nil {
		return 0, fmt.Errorf("probe phantom: %w", err)
	}
	return n, nil
}

// survivorPresent reports whether every entity of the committed survivor
// transaction is present in the recovered graph — the two nodes, both labels,
// a node property, both edges with their types, and the edge property.
func survivorPresent(ctx context.Context, pg *paged.Graph[string, int64], g *lpg.Graph[string, int64], rb *rollbackStats) (bool, error) {
	all := true
	var errs []error
	need := func(present bool, err error) {
		errs = append(errs, err)
		all = all && present && err == nil
	}
	need(nodeExists(ctx, pg, survivorPkgKey))
	need(hasLabel(ctx, g, survivorPkgKey, labelPackage))
	_, ok, err := g.NodePropertyCtx(ctx, survivorPkgKey, propName)
	need(ok, err)
	need(hasLabel(ctx, g, survivorRelKey, labelRelease))
	need(relOfType(ctx, pg, survivorPkgKey, survivorRelKey, relPublished))
	need(relOfType(ctx, pg, survivorRelKey, rb.survivorDep, relDependsOn))
	_, ok, err = g.EdgePropertyCtx(ctx, survivorRelKey, rb.survivorDep, propConstraint)
	need(ok, err)
	if err := errors.Join(errs...); err != nil {
		return false, fmt.Errorf("probe survivor: %w", err)
	}
	return all, nil
}

// oracleVerdict classifies the acknowledged genesis transactions by how much
// of each the recovered graph holds.
type oracleVerdict struct {
	whole    int    // every write of the transaction is present with its value
	partial  int    // some writes present, some missing: an Atomicity violation
	absent   int    // no write present: a Durability violation
	firstBad string // package key of the first partial or absent transaction
}

// verifyOracle checks the recovered graph against oracle, the record of every
// acknowledged genesis transaction. For each one it counts the writes present
// with their committed value — the Package and Release labels and typed
// properties, the typed PUBLISHED edge, and each typed DEPENDS_ON edge with its
// constraint — and classifies the transaction as whole, partial or absent. The
// relationship checks share one read view pinned at a single snapshot.
func verifyOracle(ctx context.Context, pg *paged.Graph[string, int64], g *lpg.Graph[string, int64], oracle []txOracle) (oracleVerdict, error) {
	var ov oracleVerdict
	err := withView(pg, func(v *paged.ReadView[string, int64]) error {
		for i := range oracle {
			if i%checkEvery == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			present, total, err := oraclePresent(ctx, v, g, oracle, i)
			if err != nil {
				return fmt.Errorf("verify package %q: %w", oracle[i].pkg, err)
			}
			switch present {
			case total:
				ov.whole++
				continue
			case 0:
				ov.absent++
			default:
				ov.partial++
			}
			if ov.firstBad == "" {
				ov.firstBad = oracle[i].pkg
			}
		}
		return nil
	})
	return ov, err
}

// checkEvery is how many oracle transactions verifyOracle checks between
// context-cancellation polls.
const checkEvery = 4096

// oraclePresent counts how many of the writes of oracle[i] the recovered graph
// holds with their committed value, out of total.
func oraclePresent(ctx context.Context, v *paged.ReadView[string, int64], g *lpg.Graph[string, int64], oracle []txOracle, i int) (present, total int, err error) {
	want := &oracle[i]
	var errs []error
	check := func(ok bool, err error) {
		total++
		errs = append(errs, err)
		if ok && err == nil {
			present++
		}
	}
	check(hasLabel(ctx, g, want.pkg, labelPackage))
	check(propEquals(ctx, g, want.pkg, propName, lpg.StringValue(want.pkg)))
	check(propEquals(ctx, g, want.pkg, propLanguage, lpg.StringValue(want.language)))
	check(propEquals(ctx, g, want.pkg, propDownloads, lpg.Int64Value(want.downloads)))
	check(hasLabel(ctx, g, want.rel, labelRelease))
	check(propEquals(ctx, g, want.rel, propCoord, lpg.StringValue(want.rel)))
	check(propEquals(ctx, g, want.rel, propVersion, lpg.StringValue(versionOf(want.rel))))
	check(propEquals(ctx, g, want.rel, propPublishedt, lpg.TimeValue(want.published)))
	check(typedRelIn(ctx, v, want.pkg, want.rel, relPublished))
	for k, j := range want.deps {
		dep := oracle[j].pkg
		check(typedRelIn(ctx, v, want.rel, dep, relDependsOn))
		c, ok, err := g.EdgePropertyCtx(ctx, want.rel, dep, propConstraint)
		s, _ := c.String()
		check(ok && s == want.constraints[k], err)
	}
	return present, total, errors.Join(errs...)
}

// propEquals reports whether node carries property key with exactly want. It
// compares the three kinds the oracle records: string, int64 and timestamp.
func propEquals(ctx context.Context, g *lpg.Graph[string, int64], node, key string, want lpg.PropertyValue) (bool, error) {
	got, ok, err := g.NodePropertyCtx(ctx, node, key)
	if err != nil || !ok || got.Kind() != want.Kind() {
		return false, err
	}
	switch want.Kind() {
	case lpg.PropString:
		a, _ := got.String()
		b, _ := want.String()
		return a == b, nil
	case lpg.PropInt64:
		a, _ := got.Int64()
		b, _ := want.Int64()
		return a == b, nil
	case lpg.PropTime:
		a, _ := got.Time()
		b, _ := want.Time()
		return a.Equal(b), nil
	default:
		return false, fmt.Errorf("propEquals: unsupported kind %d", want.Kind())
	}
}

// typedRelIn reports whether v holds a relationship of type typ from src to
// dst; an absent endpoint means no such relationship.
func typedRelIn(ctx context.Context, v *paged.ReadView[string, int64], src, dst, typ string) (bool, error) {
	s, ok, err := v.NodeIDOf(ctx, src)
	if err != nil || !ok {
		return false, err
	}
	d, ok, err := v.NodeIDOf(ctx, dst)
	if err != nil || !ok {
		return false, err
	}
	rels, err := v.RelsBetween(ctx, s, d)
	if err != nil {
		return false, err
	}
	for _, r := range rels {
		if r.Type == typ {
			return true, nil
		}
	}
	return false, nil
}

// b2i maps a boolean invariant to a deterministic 1/0 fact value.
func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ─────────────────────────────────────────────────────────────────────────────
// Seeded data generation. Fixed word lists keep the dataset reproducible.
// ─────────────────────────────────────────────────────────────────────────────

// packageName assembles a plausible, unique package name of the form
// "<prefix>-<noun>-<index>". The trailing index guarantees uniqueness while
// the words keep the data realistic.
func packageName(rng *rand.Rand, i int) string {
	return pkgPrefixes[rng.Intn(len(pkgPrefixes))] + "-" +
		pkgNouns[rng.Intn(len(pkgNouns))] + "-" + itoa(i)
}

// semver returns a deterministic semantic version string drawn from rng.
func semver(rng *rand.Rand) string {
	return itoa(rng.Intn(4)) + "." + itoa(rng.Intn(20)) + "." + itoa(rng.Intn(30))
}

// constraintOf returns a deterministic semver constraint string (the kind a
// dependency declaration carries), drawn from rng.
func constraintOf(rng *rand.Rand) string {
	return constraintOps[rng.Intn(len(constraintOps))] + semver(rng)
}

// versionOf extracts the version component from a "name@version" coord.
func versionOf(coord string) string {
	for i := len(coord) - 1; i >= 0; i-- {
		if coord[i] == '@' {
			return coord[i+1:]
		}
	}
	return coord
}

// nameOf extracts the package-name component from a "name@version" coord.
func nameOf(coord string) string {
	for i := len(coord) - 1; i >= 0; i-- {
		if coord[i] == '@' {
			return coord[:i]
		}
	}
	return coord
}

// publishRef is the fixed reference date the synthetic publish dates count
// back from. Anchoring to a constant — never the wall clock — keeps the
// dataset reproducible for a given -seed. Immutable after init.
var publishRef = time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)

// publishWindowDays bounds how far before publishRef a release may be dated:
// every Release.published falls within [publishRef-publishWindowDays,
// publishRef]. ~8 years.
const publishWindowDays = 2920

// isoPublish returns a deterministic publish timestamp (midnight UTC on a
// whole-day offset back from publishRef) drawn from rng.
func isoPublish(rng *rand.Rand) time.Time {
	return publishRef.AddDate(0, 0, -rng.Intn(publishWindowDays+1))
}

// itoa is a tiny base-10 formatter for non-negative ints, avoiding a
// strconv import for the few call sites here.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

var pkgPrefixes = []string{
	"go", "lib", "core", "fast", "micro", "open", "edge", "cloud",
	"data", "net", "sync", "async", "secure", "smart", "lite", "pure",
}

var pkgNouns = []string{
	"router", "cache", "logger", "parser", "queue", "codec", "client",
	"server", "store", "stream", "buffer", "pool", "schema", "engine",
	"index", "mapper", "tracer", "metrics", "broker", "registry",
}

var languages = []string{
	"Go", "Rust", "TypeScript", "Python", "Java", "C++", "Zig", "Elixir",
}

var constraintOps = []string{"^", "~", ">=", "=", ">"}

// ─────────────────────────────────────────────────────────────────────────────
// Telemetry helpers (mirroring example 26).
// ─────────────────────────────────────────────────────────────────────────────

// readMem returns a memory snapshot after forcing a GC so HeapAlloc
// reflects live (reachable) bytes rather than floating garbage.
func readMem() runtime.MemStats {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m
}

// rate returns count/elapsed in units per second, or 0 for a zero-length
// interval.
func rate(count int, elapsed time.Duration) float64 {
	if elapsed <= 0 {
		return 0
	}
	return float64(count) / elapsed.Seconds()
}

// safeDiv divides a by b, returning 0 when b is 0.
func safeDiv(a, b float64) float64 {
	if b == 0 {
		return 0
	}
	return a / b
}

// saturatingSub returns a-b, or 0 when b > a (a GC between the two
// snapshots can leave the "after" heap below the "before" heap).
func saturatingSub(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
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

// fileSize returns the size in bytes of the file at path, or 0 if it
// cannot be stat-ed (the byte figures are telemetry, never asserted). A
// negative size cannot occur for a regular file and is clamped to 0.
func fileSize(path string) uint64 {
	fi, err := os.Stat(path)
	if err != nil || fi.Size() < 0 {
		return 0
	}
	return uint64(fi.Size()) //nolint:gosec // G115: size is guarded non-negative just above
}

// dirSize returns the total size in bytes of every regular file under dir,
// or 0 on error. Used for the on-disk footprint telemetry.
func dirSize(dir string) uint64 {
	var total uint64
	_ = filepath.Walk(dir, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			return nil //nolint:nilerr // best-effort byte accounting for telemetry only
		}
		if !info.IsDir() && info.Size() > 0 {
			total += uint64(info.Size()) //nolint:gosec // G115: size is guarded positive in this branch
		}
		return nil
	})
	return total
}
