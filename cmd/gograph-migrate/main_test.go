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
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// TestMain runs the suite under goleak (testfw.Main): a migration starts and stops the
// paged engine's goroutines.
func TestMain(m *testing.M) {
	testfw.Main(m)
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
		{name: "accept a torn tail", args: []string{"-store", "d", "-accept-torn-tail"}, want: config{store: "d", memoryMiB: migrate.DefaultMemoryBytes >> 20, acceptTorn: true}},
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

// writeLegacyStore copies into dir the committed store of the previous engine
// under testdata/legacy: three nodes and two relationships under a snapshot,
// then a WAL tail adding a node and a relationship and updating a property.
// It was written once by the previous engine (the release at commit
// 70a5c5ac), which is no longer part of the module (D641, D642).
func writeLegacyStore(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(filepath.Join("testdata", "legacy"), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(filepath.Join("testdata", "legacy"), p)
		if err != nil {
			return err
		}
		target := filepath.Join(dir, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: a committed fixture file
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o600) //nolint:gosec // G703: a copy under t.TempDir
	})
	if err != nil {
		t.Fatalf("copy the legacy fixture: %v", err)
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
	for _, want := range []string{"migrated " + dir, "1 tail transactions replayed", "backup " + dir + migrate.BackupSuffix, "the new store holds 4 nodes, 3 relationships (0 without a type), "} {
		if !strings.Contains(report, want) {
			t.Fatalf("report %q lacks %q", report, want)
		}
	}
	if !strings.Contains(logw.String(), "migrate: published") {
		t.Fatalf("step log lacks the publication: %q", logw.String())
	}

	o, err := store.OpenPagedCtx(ctx, dir, store.Options[string, float64]{Codec: codec.String(), WeightCodec: codec.Float64Weight()},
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

// TestRunTornTail: a store whose log ends inside a record is refused, with the way out;
// with the flag it migrates, and the report says what is missing (rmp #4024).
func TestRunTornTail(t *testing.T) {
	testfw.Begin(t)
	dir := filepath.Join(t.TempDir(), "store")
	writeLegacyStore(t, dir)
	seg := filepath.Join(dir, "wal.d", "0000000000000001.wal")
	fi, err := os.Stat(seg)
	if err != nil {
		t.Fatal(err)
	}
	// 343 bytes from the end lies inside the commit record of the one tail transaction.
	if err := os.Truncate(seg, fi.Size()-343); err != nil {
		t.Fatal(err)
	}
	var out, logw bytes.Buffer
	err = run(t.Context(), []string{"-store", dir, "-memory-mib", "64"}, &out, &logw)
	if !errors.Is(err, migrate.ErrTornTail) || !strings.Contains(err.Error(), "-accept-torn-tail") || !strings.Contains(err.Error(), seg) || out.Len() != 0 {
		t.Fatalf("run = %v, output %q; want ErrTornTail naming the file and the flag", err, out.String())
	}
	if err := run(t.Context(), []string{"-store", dir, "-memory-mib", "64", "-accept-torn-tail"}, &out, &logw); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{" 0 tail transactions replayed", "WARNING: the new store may lack the last commits", "wal.d/0000000000000001.wal"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report lacks %q:\n%s", want, out.String())
		}
	}
}
