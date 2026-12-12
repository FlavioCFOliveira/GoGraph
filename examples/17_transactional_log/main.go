// Example 17_transactional_log — a durable financial ledger: a paged store
// whose background fuzzy checkpointer writes dirty pages back and reclaims
// the write-ahead log, plus recovery after a simulated and after a real crash.
//
// The flow: open a paged store ([store.OpenPagedCtx]) with a string node codec
// and an int64 weight codec, commit a seeded stream of ledger transfers — one
// transaction each, through its [txn.Store] — while the store's background
// checkpointer writes dirty pages back to the data files and reclaims the WAL
// below each checkpoint's redo point, then close the store and reopen it from
// disk alone, verifying that every committed transfer comes back with its
// exact amount.
//
// # Model
//
//	(:ACCOUNT {id})                              // id is a 24-char hex string
//	(:ACCOUNT)-[transfer]->(:ACCOUNT)            // weight = amount in cents
//
// A transfer is a directed edge whose WEIGHT carries the transfer amount in
// minor currency units (integer cents). The amount is therefore part of the
// durable record: it is committed via [txn.Tx.AddEdge], stored in the
// relationship record through the int64 weight encoding the store fixes at
// creation, and read back after recovery through a graph.View. No redundant
// "amount" property is stored — the edge weight is the single source of truth,
// so the example exercises the weighted relationship and the weight encoding
// end to end.
//
// The ledger is a SIMPLE directed graph: at most one transfer per ordered
// (src, dst) pair and no self-loops. That keeps the per-amount verification
// unambiguous — one edge per pair means the weight read for (src, dst) is
// exactly that transfer's amount.
//
// After recovery the example runs a double-entry reconciliation
// (reconcileNetPositions) that reconstructs each account's net position —
// inflows minus outflows — by walking the RECOVERED graph's own edges, and
// checks it against the net position obtained by replaying the plan. Because
// the reconstruction reads the graph's edge set and weights directly, not the
// plan's, it is a genuine invariant that would fail if a recovered edge were
// spurious, duplicated, missing, or attributed to the wrong endpoint — it is
// not the same accumulator counted twice. debit_sum (outflows per source) and
// credit_sum (inflows per destination) are reported from that same walk; for a
// balanced ledger they are equal and both equal the sum of committed amounts.
//
// # ACID coordination
//
// The paged engine's checkpointer is fuzzy: it runs beside committing
// transactions without stopping them. Every page change is logged to the WAL
// before the page is written back (WAL-first), so a checkpoint may write back a
// page holding an uncommitted change: recovery redoes the log from the
// checkpoint's redo point and undoes every transaction without a COMMIT record,
// so atomicity holds whatever the checkpoint captured. The WAL below a
// checkpoint's redo point is reclaimed only once every page it describes is on
// disk. The example therefore needs no lock of its own around the checkpointer;
// it sets the checkpoint triggers (-checkpoint-every, and a small WAL-growth
// threshold) so several checkpoints run during the commit stream.
//
// # Crash modes
//
// The example ships two crash demonstrations. The default is an in-process
// crash: run drives the commit stream, closes the store, and reopens it from
// disk. It is fast and deterministic, so the regression
// test pins it — but it never exercises OS-level torn-frame handling, because
// nothing was interrupted mid-write. The -real-crash flag instead re-execs this
// binary as a child process (runRealCrashDemo): the child commits
// -crash-committed transfers, each fsynced, appends a torn partial WAL frame
// modelling an interrupted next commit, and hard-kills itself with SIGKILL; the
// parent then reopens the data directory with store.OpenPagedCtx and proves the
// ledger balances to exactly the durably-committed prefix — no committed
// transfer lost, no uncommitted or torn frame accepted. The real-crash path
// needs SIGKILL and degrades to a no-op on platforms that lack it.
//
// # Scale
//
// The default is a small, deterministic ledger (200 accounts, 2000 transfers)
// that builds and recovers well under a second, so the regression test stays
// fast. Every dimension is a flag, so the same binary scales up to where the
// persistence stack is worth observing:
//
//	go run ./examples/17_transactional_log -accounts 50000 -transfers 2000000 -seed 7
//
// The deterministic facts (counts, the recovered-amount sum, the conservation
// totals) are reproducible for a fixed -seed; only the telemetry (lines
// prefixed with "# ") and the temp directory path vary between runs and
// machines.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand"
	"os"
	"path/filepath"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/examples/internal/exprof"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// Node label for the ledger accounts. Centralised so the model is described
// in exactly one place.
const labelAccount = "ACCOUNT"

// config captures every scale and shape knob of the ledger benchmark. The
// zero value is not valid; build one with defaultConfig and override fields
// from flags (see main) or construct one directly (see the regression test).
type config struct {
	accounts  int   // number of :ACCOUNT nodes
	transfers int   // number of directed transfer edges (distinct src,dst pairs)
	minAmount int64 // minimum transfer amount in cents (inclusive)
	maxAmount int64 // maximum transfer amount in cents (inclusive)
	seed      int64 // RNG seed; fixes the deterministic data shape

	// checkpointEvery is the background checkpointer's age threshold: once
	// the WAL has grown, a checkpoint fires when this much wall-clock time has
	// elapsed since the previous one. It controls how often dirty pages are
	// written back and the WAL reclaimed during the commit stream; it does
	// not change the recovered facts.
	checkpointEvery time.Duration
}

// The real cross-process crash demonstration (main's -real-crash path) is driven
// by plain local variables rather than config fields, so config stays a compact
// value type passed by value throughout the in-process flow.

// defaultConfig returns the small, deterministic ledger the regression test
// pins: 100 accounts, 600 transfers, amounts in [1.00, 10000.00], with the
// checkpointer eligible every 5 ms once the WAL has grown past
// checkpointWALBytes, so several checkpoints run during the commit stream. The default commits one fsynced transaction per transfer,
// so it stays comfortably under the 60 s per-package short-test budget while
// still exercising the WAL, the background checkpointer, and recovery for real.
func defaultConfig() config {
	return config{
		accounts:        100,
		transfers:       600,
		minAmount:       100,     // 1.00 in cents
		maxAmount:       1000000, // 10000.00 in cents
		seed:            1,
		checkpointEvery: 5 * time.Millisecond,
	}
}

// validate rejects a configuration that cannot produce the requested shape —
// for instance more distinct transfers than there are ordered account pairs.
// It is checked once, at the boundary, before any work.
func (c config) validate() error {
	switch {
	case c.accounts <= 0:
		return fmt.Errorf("accounts must be > 0, got %d", c.accounts)
	case c.transfers < 0:
		return fmt.Errorf("transfers must be >= 0, got %d", c.transfers)
	case c.minAmount <= 0 || c.maxAmount < c.minAmount:
		return fmt.Errorf("require 0 < minAmount <= maxAmount, got [%d,%d]", c.minAmount, c.maxAmount)
	case c.checkpointEvery <= 0:
		return fmt.Errorf("checkpoint-every must be > 0, got %s", c.checkpointEvery)
	}
	// A simple directed graph with no self-loops has at most accounts*(accounts-1)
	// distinct ordered pairs; asking for more transfers than that cannot be
	// satisfied without duplicate or self edges.
	if maxPairs := int64(c.accounts) * int64(c.accounts-1); int64(c.transfers) > maxPairs {
		return fmt.Errorf("transfers (%d) exceeds accounts*(accounts-1) (%d): not enough distinct ordered pairs", c.transfers, maxPairs)
	}
	return nil
}

func main() {
	cfg := defaultConfig()
	flag.IntVar(&cfg.accounts, "accounts", cfg.accounts, "number of ACCOUNT nodes")
	flag.IntVar(&cfg.transfers, "transfers", cfg.transfers, "number of distinct directed transfer edges")
	flag.Int64Var(&cfg.minAmount, "min-amount", cfg.minAmount, "minimum transfer amount in cents")
	flag.Int64Var(&cfg.maxAmount, "max-amount", cfg.maxAmount, "maximum transfer amount in cents")
	flag.Int64Var(&cfg.seed, "seed", cfg.seed, "RNG seed (fixes the deterministic data shape)")
	flag.DurationVar(&cfg.checkpointEvery, "checkpoint-every", cfg.checkpointEvery,
		"background checkpointer age threshold (once the WAL has grown, how often dirty pages are written back)")

	// Real-crash knobs are plain locals (not config fields) so config stays a
	// compact by-value type. realCrash selects the demo; crashCommitted sizes
	// it; crashChildDir is the INTERNAL re-exec signal set by runRealCrashDemo.
	var (
		realCrash      bool
		crashCommitted int
		crashChildDir  string
	)
	flag.BoolVar(&realCrash, "real-crash", false,
		"run the real cross-process kill -9 crash + recovery demonstration instead of the in-process one")
	flag.IntVar(&crashCommitted, "crash-committed", 50,
		"real-crash demo: number of durably-committed transfers before the kill")
	flag.StringVar(&crashChildDir, "crash-child-dir", "",
		"INTERNAL: crash-child data dir; when set, this process commits -crash-committed transfers, appends torn work, and SIGKILLs itself")
	prof := exprof.Bind(flag.CommandLine)
	flag.Parse()

	ctx := context.Background()
	switch {
	case crashChildDir != "":
		// INTERNAL crash-child mode: commit, tear, and self-SIGKILL. On a
		// supported platform this call does not return; the error path covers
		// only a pre-crash failure or an unsupported platform.
		//
		// Deliberately NOT profiled. The process is killed with SIGKILL by
		// design, so no teardown can run: a profile started here would be
		// truncated garbage. The parent re-execs this mode with a fixed argument
		// list (see runRealCrashDemo) that never forwards -profile-dir, so the
		// child cannot inherit one either.
		if err := runCrashChild(ctx, cfg, crashChildDir, crashCommitted); err != nil {
			log.Fatal(err)
		}
	case realCrash:
		if err := prof.Run(os.Stdout, func() error {
			return runRealCrashDemo(ctx, os.Stdout, cfg, crashCommitted, os.Args[0])
		}); err != nil {
			log.Fatal(err)
		}
	default:
		if err := prof.Run(os.Stdout, func() error {
			return run(ctx, os.Stdout, cfg)
		}); err != nil {
			log.Fatal(err)
		}
	}
}

// run drives the whole walk-through and writes its report to w. Bare lines
// carry deterministic facts (counts, the recovered-amount sum, the
// conservation totals — reproducible for a fixed seed); lines prefixed with
// "# " carry volatile telemetry (throughput, on-disk bytes, recovery
// wall-clock, heap) that varies per run and per machine. All output goes to w
// so a test can capture and assert on the deterministic lines. run returns
// errors instead of terminating so a test can drive it; only main exits.
func run(ctx context.Context, w io.Writer, cfg config) error {
	if err := cfg.validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}

	fmt.Fprintf(w, "config.accounts=%d\n", cfg.accounts)
	fmt.Fprintf(w, "config.transfers=%d\n", cfg.transfers)
	fmt.Fprintf(w, "config.amount=[%d,%d]\n", cfg.minAmount, cfg.maxAmount)
	fmt.Fprintf(w, "config.seed=%d\n", cfg.seed)

	// Generate the deterministic ledger plan up front, so the durable commit
	// stream and the post-recovery verification both read from the same fixed
	// shape. ctx cancellation is honoured during generation.
	plan, err := generateLedger(ctx, cfg)
	if err != nil {
		return fmt.Errorf("generate: %w", err)
	}

	dir, err := os.MkdirTemp("", "gograph-ex17-")
	if err != nil {
		return fmt.Errorf("mkdir temp: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	stats, err := commitLedger(ctx, dir, cfg, plan, w)
	if err != nil {
		return err
	}

	// Deterministic facts about what was committed.
	fmt.Fprintf(w, "nodes.accounts=%d\n", cfg.accounts)
	fmt.Fprintf(w, "edges.transfers=%d\n", len(plan.transfers))
	fmt.Fprintf(w, "ledger.amount_sum=%d\n", plan.totalAmount)

	// Volatile telemetry about the durable write phase and the checkpointer.
	fmt.Fprintf(w, "# commit.elapsed=%s\n", stats.commitElapsed.Round(time.Microsecond))
	fmt.Fprintf(w, "# commit.tx_rate=%.0f tx/s\n", rate(len(plan.transfers), stats.commitElapsed))
	fmt.Fprintf(w, "# checkpoint.count=%d\n", stats.checkpoints)
	fmt.Fprintf(w, "# checkpoint.pages_flushed=%d\n", stats.pagesFlushed)
	fmt.Fprintf(w, "# checkpoint.wal_bytes_reclaimed=%s\n", humanBytes(stats.walBytesReclaimed))
	fmt.Fprintf(w, "# disk.data_bytes=%s\n", humanBytes(stats.dataBytes))

	// The store is closed; reopen the ledger from disk alone (data files plus
	// the WAL tail after the last checkpoint). Nothing from the write phase is
	// touched after this point.
	rec, err := recoverLedger(ctx, dir, plan, w)
	if err != nil {
		return err
	}

	// Deterministic facts about the recovered ledger. Recovery must reproduce
	// the exact committed shape and the exact per-transfer amounts.
	fmt.Fprintf(w, "recovered.accounts=%d\n", rec.accounts)
	fmt.Fprintf(w, "recovered.transfers=%d\n", rec.transfers)
	fmt.Fprintf(w, "recovered.amount_sum=%d\n", rec.amountSum)
	fmt.Fprintf(w, "ledger.debit_sum=%d\n", rec.debitSum)
	fmt.Fprintf(w, "ledger.credit_sum=%d\n", rec.creditSum)
	fmt.Fprintf(w, "ledger.accounts_reconciled=%d\n", boolToInt(rec.accountsReconciled))
	fmt.Fprintf(w, "ledger.conserved=%t\n", rec.amountSum == plan.totalAmount)

	return nil
}

// transfer is one ledger entry: an amount (in cents) moved from a source
// account to a destination account. src and dst are indices into the
// account-id slice; amount is the durable edge weight.
type transfer struct {
	src, dst int
	amount   int64
}

// ledgerPlan is the deterministic ledger the run commits and then verifies
// after recovery. The slice order is the commit order; totalAmount is the sum
// of every transfer amount, which a sound recovery must reproduce exactly.
type ledgerPlan struct {
	accountIDs  []string
	transfers   []transfer
	totalAmount int64
}

// generateLedger builds the deterministic ledger described by cfg from a
// seeded RNG: cfg.accounts accounts with 24-char hex ids, then cfg.transfers
// distinct directed transfers (no self-loops, no duplicate ordered pairs),
// each carrying a random amount in [minAmount, maxAmount]. Fixing -seed fixes
// the whole shape — the same ids, pairs, amounts, and commit order — so the
// deterministic facts reproduce across machines. Generation honours ctx
// cancellation on a coarse interval.
func generateLedger(ctx context.Context, cfg config) (ledgerPlan, error) {
	//nolint:gosec // G404: a seeded math/rand is intentional here — the example
	// must reproduce a fixed ledger for a given -seed; crypto/rand would defeat that.
	rng := rand.New(rand.NewSource(cfg.seed))

	accountIDs := make([]string, cfg.accounts)
	seen := make(map[string]struct{}, cfg.accounts)
	for i := range accountIDs {
		if i%checkEvery == 0 {
			if err := ctx.Err(); err != nil {
				return ledgerPlan{}, err
			}
		}
		accountIDs[i] = uniqueHexID(rng, seen)
	}

	transfers := make([]transfer, 0, cfg.transfers)
	pairs := make(map[[2]int]struct{}, cfg.transfers)
	span := cfg.maxAmount - cfg.minAmount + 1
	var total int64
	for len(transfers) < cfg.transfers {
		if len(transfers)%checkEvery == 0 {
			if err := ctx.Err(); err != nil {
				return ledgerPlan{}, err
			}
		}
		src := rng.Intn(cfg.accounts)
		dst := rng.Intn(cfg.accounts)
		if src == dst {
			continue // no self-loops
		}
		key := [2]int{src, dst}
		if _, dup := pairs[key]; dup {
			continue // at most one transfer per ordered pair
		}
		pairs[key] = struct{}{}
		amount := cfg.minAmount + rng.Int63n(span)
		transfers = append(transfers, transfer{src: src, dst: dst, amount: amount})
		total += amount
	}

	return ledgerPlan{accountIDs: accountIDs, transfers: transfers, totalAmount: total}, nil
}

// commitStats reports the volatile cost of the durable write phase plus the
// checkpointer's lifetime counters and the data files' footprint.
type commitStats struct {
	commitElapsed     time.Duration
	checkpoints       uint64
	pagesFlushed      uint64
	walBytesReclaimed uint64
	dataBytes         uint64
}

const (
	// pageCacheBytes is the page-cache arena of the example's paged store.
	pageCacheBytes = 16 << 20
	// checkpointWALBytes is the WAL growth that makes the background
	// checkpointer eligible to run: small, so several checkpoints run during
	// the default commit stream.
	checkpointWALBytes = 256 << 10
	// closeTimeout bounds a store's close (final checkpoint included).
	closeTimeout = 60 * time.Second
)

// openLedgerStore opens, or creates, the paged ledger store in dir: string
// account keys, int64 amounts as relationship weights, and the checkpoint
// triggers of cfg.
func openLedgerStore(ctx context.Context, dir string, cfg config) (*store.Opened[string, int64], error) {
	return store.OpenPagedCtx(ctx, dir, store.Options[string, int64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewInt64WeightCodec(),
	}, &paged.Options{
		PageCacheBytes:     pageCacheBytes,
		CheckpointInterval: cfg.checkpointEvery,
		CheckpointWALBytes: checkpointWALBytes,
	})
}

// closeLedgerStore closes o — final checkpoint, then the WAL — bounded by
// closeTimeout.
func closeLedgerStore(ctx context.Context, o *store.Opened[string, int64]) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	return o.CloseCtx(cctx)
}

// checkEvery bounds how often the generator and commit loop poll ctx for
// cancellation: often enough that a cancelled large run stops promptly, rare
// enough that the check is free relative to the surrounding work.
const checkEvery = 1024

// commitLedger opens a new paged store in dir — whose background checkpointer
// starts with it — and commits every transfer in the plan as its own
// transaction. It then reads the checkpointer's lifetime counters and closes
// the store (the final checkpoint runs, then the WAL closes; every engine
// goroutine stops). It returns the write-phase telemetry.
func commitLedger(ctx context.Context, dir string, cfg config, plan ledgerPlan, w io.Writer) (commitStats, error) {
	o, err := openLedgerStore(ctx, dir, cfg)
	if err != nil {
		return commitStats{}, fmt.Errorf("open store: %w", err)
	}

	// Commit the workload, one transaction per transfer. On any failure the
	// store is still closed before returning, so no goroutine or file handle
	// leaks on the error path.
	start := time.Now()
	commitErr := commitTransfers(ctx, o.Store(), plan)
	commitElapsed := time.Since(start)

	// The checkpointer's counters before the close's final checkpoint: what
	// the background checkpoints did during the commit stream.
	cpStats := o.Paged().Components().Checkpoint.Stats()
	if closeErr := closeLedgerStore(ctx, o); closeErr != nil {
		commitErr = errors.Join(commitErr, fmt.Errorf("close store: %w", closeErr))
	}
	if commitErr != nil {
		return commitStats{}, commitErr
	}

	fmt.Fprintf(w, "# checkpoint.last_error=%q\n", cpStats.LastError)

	return commitStats{
		commitElapsed:     commitElapsed,
		checkpoints:       cpStats.Checkpoints,
		pagesFlushed:      cpStats.PagesFlushed,
		walBytesReclaimed: cpStats.WALReclaimedBytes,
		dataBytes:         dirBytes(filepath.Join(dir, pagefile.PagesDir)),
	}, nil
}

// commitTransfers commits every transfer in the plan as its own transaction:
// each transaction interns both endpoints, adds the weighted transfer edge
// (the amount is the durable edge weight), and commits — so the WAL gains one
// fsynced transaction per transfer. It honours ctx cancellation on a coarse
// interval between transactions.
func commitTransfers(ctx context.Context, ts *txn.Store[string, int64], plan ledgerPlan) error {
	for i, t := range plan.transfers {
		if i%checkEvery == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if err := commitTransfer(ts, plan.accountIDs[t.src], plan.accountIDs[t.dst], t.amount); err != nil {
			return fmt.Errorf("commit transfer %d (%s->%s): %w", i, plan.accountIDs[t.src], plan.accountIDs[t.dst], err)
		}
	}
	return nil
}

// commitTransfer commits one ledger transfer as a single transaction: it
// interns the two accounts (idempotent if already present), labels them, and
// adds the directed transfer edge whose weight is the amount in cents. The
// whole batch is made durable atomically — recovery replays all of it or none
// of it.
func commitTransfer(ts *txn.Store[string, int64], src, dst string, amount int64) error {
	tx := ts.Begin()
	if err := tx.AddNode(src); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("add node %s: %w", src, err)
	}
	if err := tx.SetNodeLabel(src, labelAccount); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("label node %s: %w", src, err)
	}
	if err := tx.AddNode(dst); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("add node %s: %w", dst, err)
	}
	if err := tx.SetNodeLabel(dst, labelAccount); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("label node %s: %w", dst, err)
	}
	if err := tx.AddEdge(src, dst, amount); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("add transfer edge: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// recoveryStats reports what was reconstructed from disk after the simulated
// crash, including the bit-exact amount verification.
type recoveryStats struct {
	accounts  int
	transfers int
	amountSum int64 // sum of every recovered transfer's edge weight
	debitSum  int64 // sum of amounts leaving an account (per src), from the graph walk
	creditSum int64 // sum of amounts entering an account (per dst), from the graph walk
	// accountsReconciled is true when each account's net position (inflows
	// minus outflows), reconstructed by walking the recovered graph's own
	// edges, equals the net position obtained by replaying the plan, AND the
	// recovered edge count matches the plan. It is the genuine double-entry
	// invariant (see reconcileNetPositions), independent of the per-transfer
	// probe above.
	accountsReconciled bool
}

// readLedger reads every account's out-relationships, with their weights,
// through one graph.View of the recovered store: weights[src][dst] is the
// amount of the transfer src->dst. It also reports the store's node and
// relationship counts at the same snapshot, so a node or relationship that is
// not reachable from a known account still shows as a count mismatch. A
// recovered relationship to an unknown account is returned in unknown.
func readLedger(ctx context.Context, g *lpg.Graph[string, int64], accountIDs []string) (weights map[string]map[string]int64, nodes, rels uint64, unknown int, err error) {
	v, err := g.View(ctx)
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("view: %w", err)
	}
	defer v.Close()
	if nodes, err = v.Order(ctx); err != nil {
		return nil, 0, 0, 0, fmt.Errorf("order: %w", err)
	}
	if rels, err = v.Size(ctx); err != nil {
		return nil, 0, 0, 0, fmt.Errorf("size: %w", err)
	}
	known := make(map[string]bool, len(accountIDs))
	for _, id := range accountIDs {
		known[id] = true
	}
	weights = make(map[string]map[string]int64, len(accountIDs))
	for i, src := range accountIDs {
		if i%checkEvery == 0 {
			if err := ctx.Err(); err != nil {
				return nil, 0, 0, 0, err
			}
		}
		for dst, wgt := range v.Neighbours(ctx, src) {
			if !known[dst] {
				unknown++
				continue
			}
			if weights[src] == nil {
				weights[src] = make(map[string]int64)
			}
			weights[src][dst] += wgt
		}
		if err := v.Err(); err != nil {
			return nil, 0, 0, 0, fmt.Errorf("transfers of %s: %w", src, err)
		}
	}
	return weights, nodes, rels, unknown, nil
}

// reconcileNetPositions performs a double-entry reconciliation of the recovered
// ledger, read from the recovered relationships (weights, as readLedger
// returns them) rather than from the plan. It attributes each relationship's
// weight as a debit to its source account and a credit to its destination
// account, then compares each account's net position (credit minus debit) to
// the net position obtained by replaying want (the transfers a sound recovery
// must reproduce). It returns the per-source debit total, the per-destination
// credit total (genuinely distinct aggregations, unlike a single accumulator
// counted twice), and whether every account reconciled AND the observed
// relationship count matched len(want) with no relationship to an unknown
// account. It therefore fails if a recovered edge is spurious, duplicated,
// missing, or attributed to the wrong endpoint — corruption the per-transfer
// point probe cannot see.
func reconcileNetPositions(weights map[string]map[string]int64, rels uint64, unknown int, accountIDs []string, want []transfer) (debitSum, creditSum int64, reconciled bool) {
	idxOf := make(map[string]int, len(accountIDs))
	for i, id := range accountIDs {
		idxOf[id] = i
	}
	debit := make([]int64, len(accountIDs))
	credit := make([]int64, len(accountIDs))
	for src, out := range weights {
		for dst, wgt := range out {
			debit[idxOf[src]] += wgt
			credit[idxOf[dst]] += wgt
		}
	}
	for i := range accountIDs {
		debitSum += debit[i]
		creditSum += credit[i]
	}
	expectedNet := make([]int64, len(accountIDs))
	for _, t := range want {
		expectedNet[t.src] -= t.amount
		expectedNet[t.dst] += t.amount
	}
	reconciled = unknown == 0 && rels == uint64(len(want)) //nolint:gosec // G115: len is non-negative.
	for a := range expectedNet {
		if credit[a]-debit[a] != expectedNet[a] {
			reconciled = false
		}
	}
	return debitSum, creditSum, reconciled
}

// recoverLedger reopens the store from disk alone (data files plus the WAL
// tail after the last checkpoint), then verifies every committed transfer
// survived with its exact amount: per transfer, the recovered relationship
// exists and its weight equals the committed amount — a bit-exact
// verification of the durable weight path. It then runs a separate,
// relationship-driven double-entry reconciliation (reconcileNetPositions). A
// WAL that does not end cleanly is fail-stop: the open refuses it, and the run
// refuses to proceed onto a damaged prefix.
func recoverLedger(ctx context.Context, dir string, plan ledgerPlan, w io.Writer) (_ recoveryStats, err error) {
	start := time.Now()
	o, err := store.OpenPagedCtx(ctx, dir, store.Options[string, int64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewInt64WeightCodec(),
	}, &paged.Options{PageCacheBytes: pageCacheBytes})
	recoveryElapsed := time.Since(start)
	if err != nil {
		return recoveryStats{}, fmt.Errorf("recovery open: %w", err)
	}
	defer func() { err = errors.Join(err, closeLedgerStore(ctx, o)) }()
	out := o.PagedRecovery()
	if out == nil || !out.IsClean() {
		return recoveryStats{}, fmt.Errorf("recovery: refusing to use an unclean WAL: %v", out)
	}

	fmt.Fprintf(w, "# recovery.elapsed=%s\n", recoveryElapsed.Round(time.Microsecond))
	fmt.Fprintf(w, "# recovery.checkpoint_found=%t\n", out.CheckpointFound)
	fmt.Fprintf(w, "# recovery.wal_records=%d\n", out.Stats.Records)

	weights, nodes, rels, unknown, err := readLedger(ctx, o.Graph(), plan.accountIDs)
	if err != nil {
		return recoveryStats{}, err
	}
	var rec recoveryStats
	for i, t := range plan.transfers {
		src, dst := plan.accountIDs[t.src], plan.accountIDs[t.dst]
		got, ok := weights[src][dst]
		if !ok {
			return recoveryStats{}, fmt.Errorf("recovery lost committed transfer %d: %s->%s", i, src, dst)
		}
		if got != t.amount {
			return recoveryStats{}, fmt.Errorf("recovery corrupted transfer %d amount: %s->%s got %d, want %d", i, src, dst, got, t.amount)
		}
		rec.transfers++
		rec.amountSum += got
	}

	// Double-entry reconciliation over the recovered relationships, computed
	// independently of the per-transfer probe above. debitSum (per source) and
	// creditSum (per destination) are genuinely distinct sums here, and
	// accountsReconciled verifies each account's net position matches the
	// plan replay — a check that fails on a misattributed or spurious edge.
	rec.debitSum, rec.creditSum, rec.accountsReconciled = reconcileNetPositions(weights, rels, unknown, plan.accountIDs, plan.transfers)

	// Account count is the recovered store's node count rather than a figure
	// re-derived from the plan, so a lost or spurious node surfaces as a
	// mismatch the test pins; the ledger never removes a node.
	rec.accounts = int(nodes) //nolint:gosec // G115: the node count is bounded by cfg.accounts (an int).
	return rec, nil
}

// dirBytes returns the total size of the regular files under dir, or 0 if it
// cannot be walked. It is telemetry only and never asserted.
func dirBytes(dir string) uint64 {
	var total uint64
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil //nolint:nilerr // best-effort byte accounting for telemetry only
		}
		if info, statErr := d.Info(); statErr == nil && info.Size() > 0 {
			total += uint64(info.Size()) //nolint:gosec // G115: guarded info.Size() > 0
		}
		return nil
	})
	return total
}

// uniqueHexID returns a 24-character lowercase hex id (12 random bytes) that
// has not been handed out before, recording it in seen. Drawing from the
// seeded rng keeps the whole dataset reproducible.
func uniqueHexID(rng *rand.Rand, seen map[string]struct{}) string {
	const hexDigits = "0123456789abcdef"
	var b [24]byte
	for {
		for i := range b {
			b[i] = hexDigits[rng.Intn(16)]
		}
		id := string(b[:])
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		return id
	}
}

// rate returns count/elapsed in units per second, or 0 for a zero-length
// interval.
func rate(count int, elapsed time.Duration) float64 {
	if elapsed <= 0 {
		return 0
	}
	return float64(count) / elapsed.Seconds()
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
