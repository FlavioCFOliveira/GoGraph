// Command crashchild is the child process of the larger-than-RAM acceptance
// suite (internal/largerthanram, sprint 382 task 3486). It is not a tool: the
// suite builds it with internal/testbin and runs it against a store the suite
// created.
//
// Modes:
//
//   - write: opens the store and commits, one transaction at a time, a
//     :Crash node keyed c<seq> with property seq and a CRASHED relationship to
//     the paper p<seq mod papers>, printing "ack <seq>" on standard output
//     after each commit returns. After -checkpoint-after acknowledgements it
//     starts one checkpoint concurrently with the writes. It runs until it is
//     killed (the suite sends SIGKILL) or -max transactions are committed.
//   - read: opens the store, reads -reads papers chosen by a fixed sequence
//     and exits 0 when every paper holds its id, and 1 otherwise. The Linux
//     cgroup test runs it under memory.max.
//
// The paper key format (p%06d) and the store options are the suite's; the
// suite passes the cache and the budget as flags.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func main() { os.Exit(run()) }

// run parses the flags, opens the store, runs the mode and closes the store;
// it returns the process exit code.
func run() int {
	var (
		mode            = flag.String("mode", "", "write or read")
		dir             = flag.String("dir", "", "store directory")
		cache           = flag.Int64("cache", 0, "page-cache bytes")
		budget          = flag.Int64("budget", 0, "memory budget bytes")
		papers          = flag.Int("papers", 0, "number of papers in the store")
		checkpointAfter = flag.Int("checkpoint-after", 0, "write: acknowledgements before the concurrent checkpoint (0: none)")
		maxTx           = flag.Int("max", 1_000_000, "write: transactions before a clean exit")
		reads           = flag.Int("reads", 1000, "read: papers read")
	)
	flag.Parse()
	if *dir == "" || *papers <= 0 || *cache <= 0 {
		fmt.Fprintln(os.Stderr, "crashchild: -dir, -papers and -cache are required")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	o, err := store.OpenPagedCtx(ctx, *dir, store.Options[string, float64]{
		Codec:             txn.NewStringCodec(),
		WeightCodec:       txn.NewFloat64WeightCodec(),
		PageCacheBytes:    *cache,
		MemoryBudgetBytes: *budget,
	}, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "crashchild: open:", err)
		return 1
	}
	switch *mode {
	case "write":
		err = write(ctx, o, *papers, *checkpointAfter, *maxTx)
	case "read":
		err = read(ctx, o, *papers, *reads)
	default:
		err = fmt.Errorf("unknown mode %q", *mode)
	}
	cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer ccancel()
	if err := errors.Join(err, o.CloseCtx(cctx)); err != nil {
		fmt.Fprintln(os.Stderr, "crashchild:", err)
		return 1
	}
	return 0
}

// write commits Crash transactions and acknowledges each on stdout.
func write(ctx context.Context, o *store.Opened[string, float64], papers, checkpointAfter, maxTx int) error {
	var ckpt chan error
	for seq := range maxTx {
		key := fmt.Sprintf("c%08d", seq)
		target := fmt.Sprintf("p%06d", seq%papers)
		tx := o.Store().Begin()
		if err := errors.Join(
			tx.SetNodeLabel(key, "Crash"),
			tx.SetNodeProperty(key, "seq", lpg.Int64Value(int64(seq))),
			tx.AddEdge(key, target, 1),
			tx.SetEdgeLabel(key, target, "CRASHED"),
		); err != nil {
			return errors.Join(fmt.Errorf("seq %d: %w", seq, err), tx.Rollback())
		}
		if err := tx.CommitCtx(ctx); err != nil {
			return fmt.Errorf("commit seq %d: %w", seq, err)
		}
		if _, err := fmt.Fprintf(os.Stdout, "ack %d\n", seq); err != nil {
			return err
		}
		if seq+1 == checkpointAfter {
			ckpt = make(chan error, 1)
			go func() { ckpt <- o.Paged().Components().Checkpoint.TriggerCtx(ctx) }()
		}
	}
	if ckpt != nil {
		return <-ckpt
	}
	return nil
}

// read reads papers with a fixed stride and checks their id.
func read(ctx context.Context, o *store.Opened[string, float64], papers, reads int) error {
	g := o.Graph()
	for k := range reads {
		i := (k * 7919) % papers
		props, err := g.NodePropertiesCtx(ctx, fmt.Sprintf("p%06d", i))
		if err != nil {
			return fmt.Errorf("paper %d: %w", i, err)
		}
		if id, ok := props["id"].Int64(); !ok || id != int64(i) {
			return fmt.Errorf("paper %d: id %v", i, props["id"])
		}
	}
	return nil
}
