// Command gograph-migrate converts a store directory of the previous engine
// (a snapshot under <store>/snapshot and a write-ahead log at <store>/wal)
// into a store of the paged engine, offline.
//
// # Usage
//
//	gograph-migrate -store DIR [-scratch DIR] [-memory-mib N] [-accept-torn-tail]
//
// The store must not be open in any process: the command takes the previous
// engine's WAL lock for its whole run. On success DIR holds the paged store
// and DIR.v2-backup the untouched source; remove the backup once the migrated
// store has been verified. The command is idempotent: a run that crashed
// before publishing leaves the source intact and is simply rerun; a run that
// crashed between the two publication renames is completed by the next run.
//
// A store of which a part is missing is refused. So is one whose log ends in the middle of
// a record or a transaction: a crash leaves such an end, and so does the loss of
// acknowledged commits. -accept-torn-tail migrates what is before it, and the report then
// says what is left out.
//
// Node and relationship ids are not preserved: the paged store assigns dense
// ids, so id(n) and id(r) change while every relationship keeps its endpoints,
// type, weight and properties. A relationship the previous engine reported
// with several types becomes one relationship per type, each with the same
// endpoints, weight and properties.
//
// The store's node keys are strings and its weights float64, the
// configuration the Cypher engine and store.Open use.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "gograph-migrate: %v\n", err)
		os.Exit(1)
	}
}

// config is the resolved command line.
type config struct {
	store     string
	scratch   string
	memoryMiB int64
	// acceptTorn is -accept-torn-tail.
	acceptTorn bool
}

// run is main's testable body: it writes the report to out and the step log
// to logw, and returns an error rather than exiting.
func run(ctx context.Context, args []string, out, logw io.Writer) error {
	cfg, err := parseFlags(args, logw)
	if err != nil {
		return err
	}
	rep, err := migrate.Migrate(ctx, migrate.Config[string, float64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
		Logger:      slog.New(slog.NewTextHandler(logw, nil)),
		Dir:         cfg.store,
		ScratchDir:  cfg.scratch,
		MemoryBytes: cfg.memoryMiB << 20,

		AcceptTornTail: cfg.acceptTorn,
	})
	if errors.Is(err, migrate.ErrTornTail) {
		return fmt.Errorf("%w; or, to give up what is missing, rerun with -accept-torn-tail", err)
	}
	if err != nil {
		return err
	}
	if rep.Resumed {
		_, err = fmt.Fprintf(out, "completed the interrupted publication of %s (backup %s)\n", rep.Dir, rep.BackupDir)
		return err
	}
	_, err = fmt.Fprintf(out,
		"migrated %s in %v: %d nodes and %d relationships from the snapshot, %d tail transactions replayed; "+
			"%d relationships without a live endpoint dropped, %d multi-typed relationships split into one per type (%d added); "+
			"backup %s\n"+
			"the new store holds %d nodes, %d relationships (%d without a type), %d node labels, %d node properties, %d relationship properties, %d constraints, %d indexes\n",
		rep.Dir, rep.Duration, rep.Nodes, rep.Rels, rep.TailTxns, rep.DroppedRels, rep.SplitRels, rep.SplitAddedRels,
		rep.BackupDir,
		rep.Counts.Nodes, rep.Counts.Rels, rep.Counts.UntypedRels, rep.Counts.NodeLabels, rep.Counts.NodeProps, rep.Counts.RelProps, rep.Counts.Constraints, rep.Counts.Indexes)
	if err == nil && rep.TornTail != "" {
		_, err = fmt.Fprintf(out, "WARNING: the new store may lack the last commits of the old one: %s\n", rep.TornTail)
	}
	return err
}

// parseFlags resolves the command line; -h prints the usage to logw.
func parseFlags(args []string, logw io.Writer) (config, error) {
	var cfg config
	fs := flag.NewFlagSet("gograph-migrate", flag.ContinueOnError)
	fs.SetOutput(logw)
	fs.StringVar(&cfg.store, "store", "",
		"store directory of the previous engine to migrate in place (required); the source is kept as <store>.v2-backup")
	fs.StringVar(&cfg.scratch, "scratch", "",
		"directory for the external-sort runs "+
			"(default <store>.migrate-scratch; about 3x the snapshot size)")
	fs.Int64Var(&cfg.memoryMiB, "memory-mib", migrate.DefaultMemoryBytes>>20,
		fmt.Sprintf("memory budget in MiB for the sorts, the bulk build and the page cache (minimum %d)", migrate.MinMemoryBytes>>20))
	fs.BoolVar(&cfg.acceptTorn, "accept-torn-tail", false,
		"migrate a store whose log ends in the middle of a record or a transaction; commits may be missing, and the report says where the log ends")
	fs.Usage = func() {
		// A failed usage write has nowhere better to be reported.
		_, _ = fmt.Fprintf(fs.Output(), "Usage: gograph-migrate -store DIR [-scratch DIR] [-memory-mib N] [-accept-torn-tail]\n\n"+
			"Converts a store of the previous engine into a paged store, offline and crash-safely.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	if fs.NArg() > 0 {
		return cfg, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if cfg.store == "" {
		return cfg, errors.New("-store is required")
	}
	if cfg.memoryMiB < migrate.MinMemoryBytes>>20 || cfg.memoryMiB > 1<<30 {
		return cfg, fmt.Errorf("-memory-mib must be between %d and %d", migrate.MinMemoryBytes>>20, 1<<30)
	}
	return cfg, nil
}
