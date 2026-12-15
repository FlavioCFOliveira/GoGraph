package main

// Tests of the gograph-migrate command (task 3487): the command line, and an
// end-to-end run over a store written by the previous engine with a WAL tail.
//
// Layer: short.

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/legacystore"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestMain runs the suite under goleak: a migration starts and stops the
// paged engine's goroutines.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestParseFlags(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
		want    config
	}{
		{name: "store only", args: []string{"-store", "d"}, want: config{store: "d", memoryMiB: migrate.DefaultMemoryBytes >> 20}},
		{name: "all flags", args: []string{"-store", "d", "-scratch", "s", "-memory-mib", "64"}, want: config{store: "d", scratch: "s", memoryMiB: 64}},
		{name: "no store", args: nil, wantErr: "-store is required"},
		{name: "positional argument", args: []string{"-store", "d", "extra"}, wantErr: "unexpected arguments"},
		{name: "memory below minimum", args: []string{"-store", "d", "-memory-mib", "1"}, wantErr: "-memory-mib must be between"},
		{name: "memory above maximum", args: []string{"-store", "d", "-memory-mib", "1073741825"}, wantErr: "-memory-mib must be between"},
		{name: "unknown flag", args: []string{"-bogus"}, wantErr: "flag provided but not defined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var logw bytes.Buffer
			got, err := parseFlags(tc.args, &logw)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("parseFlags(%q) = %v, want an error containing %q", tc.args, err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("parseFlags(%q) = %+v, %v; want %+v", tc.args, got, err, tc.want)
			}
		})
	}
}

func TestRunHelp(t *testing.T) {
	t.Parallel()
	var out, logw bytes.Buffer
	if err := run(context.Background(), []string{"-h"}, &out, &logw); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("run(-h) = %v, want flag.ErrHelp", err)
	}
	if !strings.Contains(logw.String(), "Usage: gograph-migrate -store DIR") {
		t.Fatalf("usage not printed: %q", logw.String())
	}
}

func TestRunMissingStore(t *testing.T) {
	t.Parallel()
	var out, logw bytes.Buffer
	err := run(context.Background(), []string{"-store", filepath.Join(t.TempDir(), "absent"), "-memory-mib", "64"}, &out, &logw)
	if !errors.Is(err, migrate.ErrNotFound) {
		t.Fatalf("run over an absent store = %v, want migrate.ErrNotFound", err)
	}
}

// writeLegacyStore writes, with the previous engine, a store holding three
// nodes and two relationships under a snapshot, then a WAL tail adding a
// node and a relationship and updating a property.
func writeLegacyStore(t *testing.T, dir string) {
	t.Helper()
	ctx := context.Background()
	codec, wcodec := txn.NewStringCodec(), txn.NewFloat64WeightCodec()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	o, err := legacystore.OpenCtx(ctx, dir, legacystore.Options[string, float64]{Codec: codec, WeightCodec: wcodec})
	if err != nil {
		t.Fatalf("open legacy store: %v", err)
	}
	commit := func(fn func(tx *txn.Tx[string, float64]) error) {
		t.Helper()
		tx := o.Store().Begin()
		if err := fn(tx); err != nil {
			t.Fatalf("legacy op: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("legacy commit: %v", err)
		}
	}
	rel := func(tx *txn.Tx[string, float64], src, dst, typ string, w float64) error {
		h := o.Graph().NextEdgeHandle()
		return errors.Join(tx.AddEdgeWithHandle(src, dst, w, h), tx.SetEdgeLabelByHandle(src, dst, h, typ))
	}
	commit(func(tx *txn.Tx[string, float64]) error {
		return errors.Join(
			tx.AddNode("a"), tx.SetNodeLabel("a", "Person"), tx.SetNodeProperty("a", "n", lpg.Int64Value(1)),
			tx.AddNode("b"), tx.SetNodeLabel("b", "Person"),
			tx.AddNode("c"),
			rel(tx, "a", "b", "KNOWS", 1.5), rel(tx, "b", "c", "OWNS", 2))
	})
	var unused sync.Mutex
	cp := checkpoint.New[string, float64](checkpoint.Config{Dir: dir}, o.Graph(), o.WAL(), &unused,
		checkpoint.WithCommitSerialiser[string, float64](o.Store().RunUnderCommitLock),
		checkpoint.WithMapperCodec[string, float64](codec),
		checkpoint.WithWeightCodec[string, float64](wcodec))
	if err := cp.RunCheckpoint(); err != nil {
		t.Fatalf("legacy checkpoint: %v", err)
	}
	commit(func(tx *txn.Tx[string, float64]) error {
		return errors.Join(tx.AddNode("d"), rel(tx, "d", "a", "KNOWS", 3), tx.SetNodeProperty("a", "n", lpg.Int64Value(2)))
	})
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatalf("close legacy store: %v", err)
	}
}

func TestRunMigratesStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "store")
	writeLegacyStore(t, dir)
	scratch := filepath.Join(t.TempDir(), "scratch")
	var out, logw bytes.Buffer
	if err := run(ctx, []string{"-store", dir, "-scratch", scratch, "-memory-mib", "64"}, &out, &logw); err != nil {
		t.Fatalf("run: %v (log %s)", err, logw.String())
	}
	report := out.String()
	for _, want := range []string{"migrated " + dir, "1 tail transactions replayed", "backup " + dir + migrate.BackupSuffix} {
		if !strings.Contains(report, want) {
			t.Fatalf("report %q lacks %q", report, want)
		}
	}
	if !strings.Contains(logw.String(), "migrate: published") {
		t.Fatalf("step log lacks the publication: %q", logw.String())
	}

	o, err := store.OpenPagedCtx(ctx, dir, store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()},
		&paged.Options{PageCacheBytes: 8 << 20, CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40})
	if err != nil {
		t.Fatalf("open the migrated store: %v", err)
	}
	g := o.Paged()
	order, oerr := g.Order(ctx)
	size, serr := g.Size(ctx)
	ad, herr := g.HasEdge(ctx, "d", "a")
	if cerr := o.CloseCtx(ctx); cerr != nil {
		t.Fatalf("close the migrated store: %v", cerr)
	}
	if oerr != nil || serr != nil || herr != nil || order != 4 || size != 3 || !ad {
		t.Fatalf("migrated store: order %d (%v), size %d (%v), d->a %v (%v); want 4 nodes, 3 relationships, d->a",
			order, oerr, size, serr, ad, herr)
	}

	out.Reset()
	if err := run(ctx, []string{"-store", dir, "-scratch", scratch, "-memory-mib", "64"}, &out, &logw); !errors.Is(err, migrate.ErrAlreadyMigrated) {
		t.Fatalf("second run = %v, want migrate.ErrAlreadyMigrated", err)
	}
}
