package main

// Crash workloads of rmp #3138 (option A of
// docs/design-edge-property-dedup-2026-11.md, crash tests 3 and 8 of its
// storage section): the migration of a store written before the single
// edge-property format, and concurrent by-handle writers on one hub source.

import (
	"errors"
	"fmt"
	"log"
	"strconv"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/recovery"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

const (
	// workloadPreAMigration recovers the pre-A store the parent placed in the
	// directory (string keys, float64 weights: the prea_* fixtures of
	// store/recovery), which migrates it; the parent names the breakpoint
	// inside the migration to crash at.
	workloadPreAMigration = "prea-migration"
	// workloadHubByHandle drives concurrent by-handle property writers on the
	// relationships of one hub source; see runHubByHandleWriters.
	workloadHubByHandle = "hub-byhandle"

	// envHubDegree is the number of relationships of the hub.
	envHubDegree = "GOGRAPH_CRASH_HUBDEG"
)

// hubSource is the hub node of runHubByHandleWriters; hubDst(j) is the
// destination of its relationship j, whose stable handle is hubHandle(j).
const hubSource int64 = 1

func hubDst(j int64) int64     { return 1000 + j }
func hubHandle(j int64) uint64 { return uint64(j) + 1 } //nolint:gosec // G115: j is a small non-negative index

// runPreAMigration recovers the store in dir with the codecs the prea_*
// fixtures were written with; the recovery migrates it before it returns.
func runPreAMigration(dir string) {
	if _, err := recovery.Open[string, float64](dir, recovery.Options[string, float64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
	}); err != nil {
		log.Fatalf("recovery.Open: %v", err)
	}
}

// runHubByHandleWriters is runConcurrentWriters for the per-relationship
// property write of option A: every transaction writes two properties, by
// handle, on two relationships of ONE hub source, so every commit rebuilds the
// same adjacency entry and claims the same node (condition C5), and the WAL
// receives one by-handle frame per property. The hub carries
// GOGRAPH_CRASH_HUBDEG relationships (at least the handle-index threshold, so
// the lookup goes through the entry's handle-to-slot index).
//
// Transaction id writes key "t<id>" = id on relationship id mod deg and key
// "u<id>" = id on relationship (id+1) mod deg, and prints an ACK line once its
// commit returned nil. A commit the store refuses as a write conflict is retried
// with a fresh transaction; any other refusal is fatal. The parent crashes the
// process at a WAL breakpoint and checks the durability and atomicity of every
// transaction against the acknowledgements.
func runHubByHandleWriters(dir, scenario string) {
	writers := envInt(envConcWriters, 8)
	warmup := envInt(envConcWarmup, 4)
	perWriter := envInt(envConcPerWriter, 100)
	deg := int64(envInt(envHubDegree, 40))

	w := openConcurrentWAL(dir)
	g := lpg.New[int64, int64](adjlist.Config{})
	store := txn.NewStoreWithOptions[int64, int64](g, w, txn.Options[int64, int64]{
		Codec:       txn.NewInt64Codec(),
		WeightCodec: txn.NewInt64WeightCodec(),
	})
	seed := store.Begin()
	for j := int64(0); j < deg; j++ {
		if err := seed.AddEdgeWithHandle(hubSource, hubDst(j), 1, hubHandle(j)); err != nil {
			log.Fatalf("hub relationship %d: %v", j, err)
		}
	}
	if err := seed.Commit(); err != nil {
		log.Fatalf("hub commit: %v", err)
	}
	for id := int64(1); id <= int64(warmup); id++ {
		commitHubTxn(store, id, deg)
	}
	var wg sync.WaitGroup
	for wi := 0; wi < writers; wi++ {
		wg.Add(1)
		go func(wi int) {
			defer wg.Done()
			first := int64(warmup) + 1 + int64(wi)*int64(perWriter)
			for i := int64(0); i < int64(perWriter); i++ {
				commitHubTxn(store, first+i, deg)
			}
		}(wi)
	}
	wg.Wait()
	if cerr := w.Close(); cerr != nil {
		log.Fatalf("wal.Close: %v", cerr)
	}
	fmt.Printf("runHubByHandleWriters: completed without crash (%s), %d transactions\n",
		scenario, int64(warmup)+int64(writers)*int64(perWriter))
}

// commitHubTxn commits transaction id's two by-handle writes, retrying a write
// conflict, and announces the acknowledgement.
func commitHubTxn(store *txn.Store[int64, int64], id, deg int64) {
	j, j2 := id%deg, (id+1)%deg
	for attempt := 0; ; attempt++ {
		tx := store.Begin()
		if err := tx.SetEdgePropertyByHandle(hubSource, hubDst(j), hubHandle(j), "t"+strconv.FormatInt(id, 10), lpg.Int64Value(id)); err != nil {
			log.Fatalf("txn %d stage t: %v", id, err)
		}
		if err := tx.SetEdgePropertyByHandle(hubSource, hubDst(j2), hubHandle(j2), "u"+strconv.FormatInt(id, 10), lpg.Int64Value(id)); err != nil {
			log.Fatalf("txn %d stage u: %v", id, err)
		}
		err := tx.Commit()
		if err == nil {
			fmt.Printf("%s%d\n", ackPrefix, id)
			return
		}
		if !errors.Is(err, lpg.ErrDirectWriteConflict) || attempt > 1000 {
			log.Fatalf("txn %d Commit: %v", id, err)
		}
	}
}
