package main

// paged.go — the paged-engine scenarios of the crash battery (sprint 382 task
// 3480). Each workload opens a disk-primary store with store.OpenPaged (or
// builds one with store/bulk, or migrates a legacy one with internal/migrate)
// and dies by SIGKILL at a crashpoint selected by GOGRAPH_CRASH_AT, optionally
// after GOGRAPH_CRASH_AFTER hits. The parent (internal/crashinject/paged_test.go)
// recovers the directory in-process and holds it to the oracle below.
//
// # Oracle protocol (stdout, one line per event, written before the event's
// effect could be lost)
//
//	TRY <id>    a create transaction for group id is about to begin
//	ACK <id>    the create transaction of group id was acknowledged (commit returned nil)
//	DTRY <id>   a delete transaction for group id is about to begin
//	DACK <id>   the delete transaction of group id was acknowledged
//	LOSER <id>  group id is written by a transaction that never commits
//	TORN <path> <off>  the page at off of the data file path was half written
//
// A group id names three keyed nodes "k<id>-<j>" (j = 0, 1, 2) with label T and
// properties tx=id, j=j and pad, and two relationships k<id>-0→k<id>-1 and
// k<id>-1→k<id>-2 of type R with property tx=id, all created by one transaction.
//
// # Environment
//
//	GOGRAPH_PAGED_WRITERS  concurrent writer goroutines (default 4, at most 8)
//	GOGRAPH_PAGED_TXS      create transactions per writer (default 200)
//	GOGRAPH_PAGED_PAD      bytes of the pad property (default 64)
//	GOGRAPH_PAGED_CACHE    page cache bytes (default 8 MiB)
//	GOGRAPH_PAGED_CKPT_MS  period of explicit checkpoints, 0 for none (default 0)
//	GOGRAPH_PAGED_WARMUP   acknowledged commits before the data-file write hook arms (default 20)
//	GOGRAPH_PAGED_LOSER    creates in the loser transaction (default 200)
//	GOGRAPH_PAGED_TEAR     "torn": the armed data-file write hook writes the first
//	                       half of one page and kills the process
//	GOGRAPH_FSYNC_LATENCY_SEED, GOGRAPH_FSYNC_LATENCY  seeded fsync latency
//	                       (internal/synclatency); the parent chooses the seed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Workloads of the paged family (GOGRAPH_CRASH_WORKLOAD).
const (
	workloadPagedWriters  = "paged-writers"
	workloadPagedRollback = "paged-rollback"
	workloadPagedLoser    = "paged-loser"
	workloadPagedReopen   = "paged-reopen"
	workloadPagedPurge    = "paged-purge"
	workloadPagedAbort    = "paged-abort"
	workloadPagedBulk     = "paged-bulk"
	workloadPagedMigrate  = "paged-migrate"
)

// Crashpoints owned by the helper. The data-file write hook calls the first
// two; the loser workload calls the third once its loser is durable in the WAL.
const (
	pagedPointWritten = "paged.writeback.written"
	pagedPointTorn    = "paged.writeback.torn"
	pagedPointLoser   = "paged.helper.loser-open"
)

// pagedStoreDir is the store directory inside GOGRAPH_CRASH_DIR.
const pagedStoreDir = "store"

// pagedEnv is the workload configuration read from the environment.
type pagedEnv struct {
	writers, txs, pad, warmup, loser int
	cache                            int64
	ckpt                             time.Duration
	torn                             bool
}

func readPagedEnv() pagedEnv {
	e := pagedEnv{
		writers: min(envInt("GOGRAPH_PAGED_WRITERS", 4), 8),
		txs:     envInt("GOGRAPH_PAGED_TXS", 200),
		pad:     envInt("GOGRAPH_PAGED_PAD", 64),
		warmup:  envInt("GOGRAPH_PAGED_WARMUP", 20),
		loser:   envInt("GOGRAPH_PAGED_LOSER", 200),
		cache:   int64(envInt("GOGRAPH_PAGED_CACHE", 8<<20)),
		ckpt:    time.Duration(envInt("GOGRAPH_PAGED_CKPT_MS", 0)) * time.Millisecond,
		torn:    os.Getenv("GOGRAPH_PAGED_TEAR") == "torn",
	}
	if e.writers == 0 {
		e.writers = 1
	}
	return e
}

// ackOut serialises the oracle lines on stdout. os.Stdout is unbuffered, so a
// line is in the pipe once its Write returns.
var ackOut sync.Mutex

func announce(format string, args ...any) {
	line := fmt.Sprintf(format, args...) + "\n"
	ackOut.Lock()
	_, err := os.Stdout.WriteString(line)
	ackOut.Unlock()
	if err != nil {
		log.Fatalf("announce: %v", err)
	}
}

// PagedPad returns the pad property of node j of group id: a deterministic
// string of n bytes, so a torn or stale page shows as a wrong value.
func pagedPad(id int64, j, n int) string {
	if n == 0 {
		return ""
	}
	seed := fmt.Sprintf("%d.%d|", id, j)
	return strings.Repeat(seed, n/len(seed)+1)[:n]
}

// pagedKey is the user key of node j of group id.
func pagedKey(id int64, j int) string { return fmt.Sprintf("k%d-%d", id, j) }

// hookFS tears or kills at one data-file page write once armed.
type hookFS struct {
	pagefile.FS
	armed atomic.Bool
	torn  bool
	fired atomic.Bool
}

func (f *hookFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	file, err := f.FS.OpenFile(path, flag, mode)
	if err != nil {
		return nil, err
	}
	return &hookFile{File: file, fs: f, path: path}, nil
}

type hookFile struct {
	pagefile.File
	fs   *hookFS
	path string
}

func (h *hookFile) WriteAt(p []byte, off int64) (int, error) {
	if len(p) != pagefile.PageSize || !h.fs.armed.Load() {
		return h.File.WriteAt(p, off)
	}
	if h.fs.torn {
		// Tear only a page whose second half changes: tearing a page whose
		// new second half equals the old one (a page filled from its start
		// into zeros) leaves a whole page and proves nothing.
		half := pagefile.PageSize / 2
		old := make([]byte, half)
		if n, _ := h.ReadAt(old, off+int64(half)); n < half || bytes.Equal(old, p[half:]) {
			return h.File.WriteAt(p, off)
		}
		if !h.fs.fired.CompareAndSwap(false, true) {
			return h.File.WriteAt(p, off)
		}
		// A torn write-back: the first half of the page reaches the file, the
		// process dies before the second half. Recovery must not trust the page
		// (it fails its checksum) and must restore it from its full-page image.
		if _, err := h.File.WriteAt(p[:pagefile.PageSize/2], off); err != nil {
			return 0, err
		}
		announce("TORN %s %d", h.path, off)
		crashpoint.Breakpoint(pagedPointTorn)
		return 0, errors.New("crashinject-helper: torn write survived its crashpoint")
	}
	n, err := h.File.WriteAt(p, off)
	if err == nil {
		crashpoint.Breakpoint(pagedPointWritten)
	}
	return n, err
}

// pagedOpen opens (creating when absent) the paged store in dir.
func pagedOpen(dir string, e pagedEnv, fsys pagefile.FS) *store.Opened[string, float64] {
	popts := &paged.Options{
		FS:                 fsys,
		PageCacheBytes:     e.cache,
		CheckpointInterval: 1 << 40,
		CheckpointWALBytes: 1 << 40,
	}
	if synclatency.Enabled() {
		seed, err := synclatency.Seed()
		if err != nil {
			log.Fatalf("fsync latency seed: %v", err)
		}
		popts.SyncLatency = wal.NewSyncLatency(seed, synclatency.Floor, synclatency.Max)
	}
	o, err := store.OpenPaged(dir, store.Options[string, float64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
	}, popts)
	if err != nil {
		log.Fatalf("OpenPaged: %v", err)
	}
	return o
}

// createGroup writes group id in tx.
func createGroup(ctx context.Context, tx *paged.Tx[string, float64], id int64, pad int) error {
	var ids [3]uint64
	for j := range 3 {
		nid, created, err := tx.CreateKeyedNode(ctx, pagedKey(id, j), []string{"T"}, []paged.Property{
			{Key: "tx", Value: lpg.Int64Value(id)},
			{Key: "j", Value: lpg.Int64Value(int64(j))},
			{Key: "pad", Value: lpg.StringValue(pagedPad(id, j, pad))},
		})
		if err != nil {
			return fmt.Errorf("create node %s: %w", pagedKey(id, j), err)
		}
		if !created {
			return fmt.Errorf("node %s already exists", pagedKey(id, j))
		}
		ids[j] = nid
	}
	for j := range 2 {
		if _, err := tx.CreateRel(ctx, ids[j], ids[j+1], "R", float64(id), []paged.Property{
			{Key: "tx", Value: lpg.Int64Value(id)},
		}); err != nil {
			return fmt.Errorf("create relationship of group %d: %w", id, err)
		}
	}
	return nil
}

// commitGroup commits group id in its own transaction and announces it.
func commitGroup(ctx context.Context, g *paged.Graph[string, float64], id int64, pad int) {
	announce("TRY %d", id)
	if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		return createGroup(ctx, tx, id, pad)
	}); err != nil {
		log.Fatalf("commit group %d: %v", id, err)
	}
	announce("ACK %d", id)
}

// deleteGroup deletes group id's nodes (and so its relationships) in one
// transaction and announces it.
func deleteGroup(ctx context.Context, g *paged.Graph[string, float64], id int64) {
	announce("DTRY %d", id)
	if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		for j := range 3 {
			nid, ok, err := tx.NodeID(ctx, pagedKey(id, j))
			if err != nil || !ok {
				return fmt.Errorf("node %s: found %v: %w", pagedKey(id, j), ok, err)
			}
			if err := tx.DetachDeleteNode(ctx, nid); err != nil {
				return fmt.Errorf("delete node %s: %w", pagedKey(id, j), err)
			}
		}
		return nil
	}); err != nil {
		log.Fatalf("delete group %d: %v", id, err)
	}
	announce("DACK %d", id)
}

// runPaged runs the paged workload w; it returns only when the crashpoint did
// not fire, which the parent reports as a failure.
func runPaged(dir, w string) {
	e := readPagedEnv()
	sdir := filepath.Join(dir, pagedStoreDir)
	ctx := context.Background()
	switch w {
	case workloadPagedBulk:
		runPagedBulk(ctx, sdir, e)
		return
	case workloadPagedMigrate:
		runPagedMigrate(ctx, sdir, e)
		return
	}
	hfs := &hookFS{FS: pagefile.NewOSFS(nil), torn: e.torn}
	o := pagedOpen(sdir, e, hfs)
	g := o.Paged()
	switch w {
	case workloadPagedWriters:
		runPagedWriters(ctx, g, e, hfs)
	case workloadPagedRollback, workloadPagedLoser:
		runPagedLoser(ctx, g, e, w == workloadPagedRollback)
	case workloadPagedReopen:
		// Recovery ran inside OpenPaged and queued its losers to the rollback
		// pool; the crashpoint fires in the pool (or in purge) while this waits.
		awaitKill(30 * time.Second)
	case workloadPagedPurge, workloadPagedAbort:
		// A reader holds the horizon through both phases, so purge starts only
		// once every deletion (or rollback) is acknowledged: the countdown of
		// the purge crashpoints then counts from a known history — the e.txs
		// creating transactions first, then the e.txs of the second phase.
		snap := g.BeginRead()
		for id := int64(1); id <= int64(e.txs); id++ {
			commitGroup(ctx, g, id, e.pad)
		}
		if w == workloadPagedPurge {
			for id := int64(1); id <= int64(e.txs); id++ {
				deleteGroup(ctx, g, id)
			}
		} else {
			// Rolled-back inserts: purge releases the ids of their records.
			for id := int64(e.txs) + 1; id <= 2*int64(e.txs); id++ {
				announce("LOSER %d", id)
				tx, err := g.Begin(ctx)
				if err != nil {
					log.Fatalf("begin: %v", err)
				}
				if err := createGroup(ctx, tx, id, e.pad); err != nil {
					log.Fatalf("aborted group %d: %v", id, err)
				}
				if err := tx.Rollback(ctx); err != nil {
					log.Fatalf("rollback of group %d: %v", id, err)
				}
			}
		}
		g.EndRead(snap)
		p := g.Components().Purger
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			p.Notify()
			if s := p.Stats(); s.History == 0 && s.Transactions >= 2*uint64(e.txs) { //nolint:gosec // G115: e.txs >= 0
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		// Reached only without the crash: the calibration of the countdowns.
		announce("PURGESTATS %+v", p.Stats())
	default:
		fmt.Fprintf(os.Stderr, "crashinject-helper: unknown paged workload %q\n", w)
		os.Exit(1)
	}
	if err := o.Close(); err != nil {
		log.Printf("close: %v", err)
	}
	fmt.Printf("runPaged(%s): completed without crash (GOGRAPH_CRASH_AT=%s)\n", w, os.Getenv(crashpoint.EnvCrashAt))
}

// awaitKill waits for a background goroutine of the store to reach the armed
// crashpoint.
func awaitKill(d time.Duration) { time.Sleep(d) }

// runPagedWriters runs e.writers concurrent writers of e.txs groups each, with
// explicit checkpoints every e.ckpt when set, and arms the data-file write hook
// after e.warmup acknowledged commits.
func runPagedWriters(ctx context.Context, g *paged.Graph[string, float64], e pagedEnv, hfs *hookFS) {
	var acks atomic.Int64
	stop := make(chan struct{})
	var bg sync.WaitGroup
	if e.ckpt > 0 {
		bg.Go(func() {
			t := time.NewTicker(e.ckpt)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					if acks.Load() < int64(e.warmup) {
						continue
					}
					if err := g.Components().Checkpoint.RunOnce(ctx); err != nil {
						log.Fatalf("checkpoint: %v", err)
					}
				}
			}
		})
	}
	var wg sync.WaitGroup
	for w := range e.writers {
		wg.Go(func() {
			base := int64(w+1) * 1_000_000
			for i := range e.txs {
				commitGroup(ctx, g, base+int64(i), e.pad)
				if acks.Add(1) == int64(e.warmup) {
					hfs.armed.Store(true)
				}
			}
		})
	}
	wg.Wait()
	close(stop)
	bg.Wait()
}

// runPagedLoser commits e.txs acknowledged groups, then writes e.loser groups
// in one transaction that never commits. With rollback it rolls that
// transaction back (the CLR crashpoint fires inside the rollback); otherwise it
// makes the loser's records durable behind one more acknowledged commit and
// dies at pagedPointLoser with the loser open.
func runPagedLoser(ctx context.Context, g *paged.Graph[string, float64], e pagedEnv, rollback bool) {
	for id := int64(1); id <= int64(e.txs); id++ {
		commitGroup(ctx, g, id, e.pad)
	}
	tx, err := g.Begin(ctx)
	if err != nil {
		log.Fatalf("begin loser: %v", err)
	}
	for i := range e.loser {
		id := int64(500_000 + i)
		announce("LOSER %d", id)
		if err := createGroup(ctx, tx, id, e.pad); err != nil {
			log.Fatalf("loser group %d: %v", id, err)
		}
	}
	if rollback {
		if err := tx.Rollback(ctx); err != nil {
			log.Fatalf("rollback: %v", err)
		}
		return
	}
	commitGroup(ctx, g, int64(e.txs)+1, e.pad) // forces the WAL past the loser's records
	crashpoint.Breakpoint(pagedPointLoser)
	_ = tx.Rollback(ctx) // reached only without the crash; the parent fails the run
}

// bulkGroups is the input of the bulk workload: e.txs groups in the shape of
// createGroup, with the ids the builder assigns (1, 2, 3, … in stream order).
func bulkGroups(e pagedEnv) *bulk.Input {
	codec, wcodec := txn.NewStringCodec(), txn.NewFloat64WeightCodec()
	n := int64(e.txs)
	return &bulk.Input{
		Nodes: func(yield func(*bulk.Node, error) bool) {
			for id := int64(1); id <= n; id++ {
				for j := range 3 {
					key, err := codec.Encode(nil, pagedKey(id, j))
					node := &bulk.Node{Key: key, Labels: []string{"T"}, Props: []bulk.Property{
						{Key: "tx", Value: lpg.Int64Value(id)},
						{Key: "j", Value: lpg.Int64Value(int64(j))},
						{Key: "pad", Value: lpg.StringValue(pagedPad(id, j, e.pad))},
					}}
					if !yield(node, err) {
						return
					}
				}
			}
		},
		Rels: func(yield func(*bulk.Rel, error) bool) {
			for id := int64(1); id <= n; id++ {
				first := uint64(id-1)*3 + 1
				for j := range uint64(2) {
					w, err := wcodec.Encode(nil, float64(id))
					rel := &bulk.Rel{Type: "R", Weight: w, Src: first + j, Dst: first + j + 1, Props: []bulk.Property{
						{Key: "tx", Value: lpg.Int64Value(id)},
					}}
					if !yield(rel, err) {
						return
					}
				}
			}
		},
	}
}

// runPagedBulk builds e.txs groups into dir; the bulk crashpoints fire inside.
func runPagedBulk(ctx context.Context, dir string, e pagedEnv) {
	weight, err := record.DetectWeightEncoding[float64](txn.NewFloat64WeightCodec(), record.WeightCopyDefault)
	if err != nil {
		log.Fatalf("weight encoding: %v", err)
	}
	if _, err := bulk.Build(ctx, dir, bulkGroups(e), bulk.BuildOptions{Weight: weight}); err != nil {
		log.Fatalf("bulk build: %v", err)
	}
	fmt.Printf("runPagedBulk: completed without crash (GOGRAPH_CRASH_AT=%s)\n", os.Getenv(crashpoint.EnvCrashAt))
}

// runPagedMigrate writes e.txs groups into a legacy (snapshot + WAL) store in
// dir — half before a legacy checkpoint, half in the WAL tail — and migrates
// it; the migration crashpoints fire inside. Every group is announced ACK once
// its legacy commit returned.
func runPagedMigrate(ctx context.Context, dir string, e pagedEnv) {
	codec, wcodec := txn.NewStringCodec(), txn.NewFloat64WeightCodec()
	// dir is GOGRAPH_CRASH_DIR/store: the harness's own temporary directory.
	if err := os.MkdirAll(dir, 0o700); err != nil { //nolint:gosec // G703: test-owned directory from the harness, not user input
		log.Fatalf("mkdir: %v", err)
	}
	o, err := store.OpenCtx(ctx, dir, store.Options[string, float64]{Codec: codec, WeightCodec: wcodec})
	if err != nil {
		log.Fatalf("open legacy store: %v", err)
	}
	if o.IsPaged() {
		log.Fatal("the legacy store opened with the paged engine")
	}
	g, st := o.Graph(), o.Store()
	commit := func(id int64) {
		announce("TRY %d", id)
		tx := st.Begin()
		must := func(err error) {
			if err != nil {
				log.Fatalf("legacy group %d: %v", id, err)
			}
		}
		for j := range 3 {
			k := pagedKey(id, j)
			must(tx.AddNode(k))
			must(tx.SetNodeLabel(k, "T"))
			must(tx.SetNodeProperty(k, "j", lpg.Int64Value(int64(j))))
			must(tx.SetNodeProperty(k, "pad", lpg.StringValue(pagedPad(id, j, e.pad))))
			must(tx.SetNodeProperty(k, "tx", lpg.Int64Value(id)))
		}
		for j := range 2 {
			src, dst := pagedKey(id, j), pagedKey(id, j+1)
			h := g.NextEdgeHandle()
			must(tx.AddEdgeWithHandle(src, dst, float64(id), h))
			must(tx.SetEdgeLabelByHandle(src, dst, h, "R"))
			must(tx.SetEdgePropertyByHandle(src, dst, h, "tx", lpg.Int64Value(id)))
		}
		must(tx.Commit())
		announce("ACK %d", id)
	}
	half := int64(e.txs) / 2
	for id := int64(1); id <= half; id++ {
		commit(id)
	}
	var unused sync.Mutex
	cp := checkpoint.New[string, float64](checkpoint.Config{Dir: dir}, g, o.WAL(), &unused,
		checkpoint.WithCommitSerialiser[string, float64](st.RunUnderCommitLock),
		checkpoint.WithMapperCodec[string, float64](codec),
		checkpoint.WithWeightCodec[string, float64](wcodec))
	if err := cp.RunCheckpoint(); err != nil {
		log.Fatalf("legacy checkpoint: %v", err)
	}
	for id := half + 1; id <= int64(e.txs); id++ {
		commit(id)
	}
	if err := o.Close(); err != nil {
		log.Fatalf("close legacy store: %v", err)
	}
	if _, err := migrate.Migrate(ctx, migrate.Config[string, float64]{
		Codec: codec, WeightCodec: wcodec, Dir: dir, MemoryBytes: migrate.MinMemoryBytes,
	}); err != nil {
		log.Fatalf("migrate: %v", err)
	}
	fmt.Printf("runPagedMigrate: completed without crash (GOGRAPH_CRASH_AT=%s)\n", os.Getenv(crashpoint.EnvCrashAt))
}
