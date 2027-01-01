package index_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// Indexes and constraints across a restart of the paged engine (task 3502,
// proving tasks 3444 and 3441 with task 3448's open path): the open path
// registers ONLINE indexes complete for every snapshot and loads the
// constraint catalogue from the schema store, with no backfill — entries of
// commits after the last checkpoint come back by redo, and an entry of a
// transaction in flight at the crash is not visible.

// openDisk opens (creating) the paged store in dir with the checkpointer
// held off, so a copy taken while it is open is a crash image.
func openDisk(t *testing.T, dir string) *store.Opened[int, float64] {
	t.Helper()
	o, err := store.OpenPagedCtx(context.Background(), dir, store.Options[int, float64]{Codec: txn.NewIntCodec()},
		&paged.Options{PageCacheBytes: 16 << 20, CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40, Streams: 16})
	if err != nil {
		t.Fatalf("open %s: %v", dir, err)
	}
	return o
}

// closeDisk closes o, failing t on error.
func closeDisk(t *testing.T, o *store.Opened[int, float64]) {
	t.Helper()
	if err := o.CloseCtx(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// crashImage copies the open store directory src to dst as a kill -9 image
// (store/recovery's crash model): the WAL is synced, then the data files
// under pages/ are copied first and the WAL and control files after them.
func crashImage(t *testing.T, o *store.Opened[int, float64], src, dst string) {
	t.Helper()
	if err := o.Paged().Components().WAL.Sync(); err != nil {
		t.Fatal(err)
	}
	var data, rest []string
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if strings.HasPrefix(rel, pagefile.PagesDir+string(filepath.Separator)) {
			data = append(data, rel)
		} else {
			rest = append(rest, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range append(data, rest...) {
		b, err := os.ReadFile(filepath.Join(src, rel)) //nolint:gosec // G304: a file of the test's own t.TempDir store
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dst, rel)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, rel), b, 0o600); err != nil { //nolint:gosec // G703: rel is relative to the test's own t.TempDir store
			t.Fatal(err)
		}
	}
}

// TestIndexesAcrossRestart builds an index and a UNIQUE constraint, commits
// values before and after a checkpoint, leaves one transaction in flight,
// and takes a crash image; both the image and a clean restart reopen with
// the index registered ONLINE for every snapshot, every committed value
// found, the in-flight value absent, and UNIQUE still enforced.
func TestIndexesAcrossRestart(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	dir := filepath.Join(base, "db")
	o := openDisk(t, dir)
	g := o.Paged()
	createIndex(ctx, t, g, "ri", "RI", "p", record.SchemaNodes, kindBTree)
	createConstraint(ctx, t, g, "ru", "RU", "k", index.ConstraintUnique, "")
	ids := map[int64]uint64{}
	put := func(v int64) {
		update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
			id, err := tx.CreateNode(ctx, []string{"RI", "RU"}, []paged.Property{{Key: "p", Value: iv(v)}, {Key: "k", Value: iv(v)}})
			ids[v] = id
			return err
		})
	}
	put(1)
	put(2)
	if err := g.Components().Checkpoint.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	put(3) // after the checkpoint: recovered by redo
	inflight, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inflight.CreateNode(ctx, []string{"RI", "RU"}, []paged.Property{{Key: "p", Value: iv(4)}, {Key: "k", Value: iv(4)}}); err != nil {
		t.Fatal(err)
	}
	crash := filepath.Join(base, "crash")
	crashImage(t, o, dir, crash)
	if err := inflight.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	closeDisk(t, o)

	for _, tc := range []struct{ name, dir string }{{"crash image", crash}, {"clean restart", dir}} {
		t.Run(tc.name, func(t *testing.T) {
			r := openDisk(t, tc.dir)
			defer closeDisk(t, r)
			rg := r.Paged()
			ps := rg.Components().Indexes.Indexed(index.EntityNode, labelToken(ctx, t, rg, "RI"))
			if len(ps) != 1 {
				t.Fatalf("%d indexes registered on RI, want 1", len(ps))
			}
			p := ps[0]
			if p.Populating() || p.OnlineTS() != 0 || !p.UsableAt(1) {
				t.Fatalf("reopened index: populating %v, online ts %d", p.Populating(), p.OnlineTS())
			}
			s, done := newestSnapshot(ctx, t, rg)
			for v := int64(1); v <= 4; v++ {
				want := []uint64(nil)
				if v <= 3 {
					want = []uint64{ids[v]}
				}
				if got := mustSeek(ctx, t, p, iv(v), s); !slices.Equal(got, want) {
					t.Errorf("value %d: %v, want %v", v, got, want)
				}
			}
			done()
			k := rg.Constraints().For(index.EntityNode, labelToken(ctx, t, rg, "RU"))
			if len(k) != 1 || k[0].Kind != index.ConstraintUnique {
				t.Fatalf("constraint catalogue after open: %+v", k)
			}
			if ce := violation(createWith(ctx, rg, "RU", "k", iv(3))); ce == nil {
				t.Fatal("UNIQUE not enforced after the restart")
			}
			if err := createWith(ctx, rg, "RU", "k", iv(4)); err != nil {
				t.Fatalf("the in-flight value blocks after the restart: %v", err)
			}
		})
	}
}
