package lifecycle_test

// The format gate of store.OpenPagedCtx (docs/storage-format-v1.md §3.3,
// sprint 384 task 3663): one row per directory state, opened through the
// faultfs wrappers over the operating system. A refusal must carry its
// documented error and write nothing.
//
// Layer: short.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// legacyFixture is a store of the previous engine, committed under
// internal/migrate (task 3487).
var legacyFixture = filepath.Join("..", "..", "..", "migrate", "testdata", "legacy", "snapshot-only")

// writeKinds are the operations that change a filesystem's content or names
// (a created file or directory is caught by the directory digest).
var writeKinds = []faultfs.Kind{
	faultfs.KindWrite, faultfs.KindTruncate, faultfs.KindRename, faultfs.KindRemove,
}

// barrierKinds change no content: a file or directory fsync and MkdirAll of
// an existing directory. A refusal that issues them is reported in the log
// (sprint 384 task 3663 FINDING) and not counted as a write.
var barrierKinds = []faultfs.Kind{faultfs.KindSync, faultfs.KindSyncDir, faultfs.KindMkdirAll}

// gateRow is one directory state.
type gateRow struct {
	name string
	// prepare builds the state in dir (absent on entry; its parent exists).
	prepare func(ctx context.Context, t *testing.T, dir string)
	// refused checks a refusal; nil for a state the gate opens.
	refused func(t *testing.T, dir string, err error)
	// nodes is the node count of an opened store.
	nodes uint64
}

// TestFormatGate runs every row: an opened state must hold its content, and
// a refused state must return its documented error with zero write-class
// operations, an unchanged directory tree and no file handle left open.
func TestFormatGate(t *testing.T) {
	testfw.Begin(t)
	walOf := func(dir string) string { return filepath.Join(dir, paged.WALFileName) }
	rows := []gateRow{
		{name: "absent", prepare: func(context.Context, *testing.T, string) {}},
		{name: "empty", prepare: func(_ context.Context, t *testing.T, dir string) { mkdir(t, dir) }},
		{name: "paged", prepare: makePaged, nodes: 1},
		{name: "legacy-control", prepare: func(_ context.Context, t *testing.T, dir string) { copyTree(t, legacyFixture, dir) },
			refused: func(t *testing.T, dir string, err error) {
				ctl, ok, rerr := wal.ReadControl(walOf(dir))
				if rerr != nil || !ok {
					t.Fatalf("read the fixture's control file: ok=%t %v", ok, rerr)
				}
				requireLegacy(t, err, ctl.Version)
			}},
		{name: "legacy-wal-file", prepare: func(_ context.Context, t *testing.T, dir string) {
			mkdir(t, dir)
			b, err := os.ReadFile(frozenWAL)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, walOf(dir), b)
		}, refused: func(t *testing.T, _ string, err error) { requireLegacy(t, err, 0) }},
		{name: "segments-without-control", prepare: func(_ context.Context, t *testing.T, dir string) {
			mkdir(t, wal.SegmentDir(walOf(dir)))
			writeFile(t, wal.SegmentPath(walOf(dir), 1), []byte("legacy segment"))
		}, refused: requireLostControl},
		{name: "data-without-control", prepare: func(ctx context.Context, t *testing.T, dir string) {
			makePaged(ctx, t, dir)
			remove(t, wal.ControlPath(walOf(dir)))
		}, refused: requireLostControl},
		{name: "pages-tmp", prepare: func(_ context.Context, t *testing.T, dir string) {
			mkdir(t, filepath.Join(dir, pagefile.PagesTmpDir))
		}, refused: requireUncommitted},
		{name: "staging", prepare: func(_ context.Context, t *testing.T, dir string) {
			mkdir(t, filepath.Join(dir, bulk.StagingDirName))
		}, refused: requireUncommitted},
		{name: "control-without-pages", prepare: func(ctx context.Context, t *testing.T, dir string) {
			makePaged(ctx, t, dir)
			if err := os.RemoveAll(filepath.Join(dir, pagefile.PagesDir)); err != nil {
				t.Fatalf("remove pages/: %v", err)
			}
		}, refused: func(t *testing.T, _ string, err error) {
			if !errors.Is(err, store.ErrCorruption) {
				t.Fatalf("open = %v, want store.ErrCorruption", err)
			}
		}},
		{name: "foreign-content", prepare: func(_ context.Context, t *testing.T, dir string) {
			mkdir(t, dir)
			writeFile(t, filepath.Join(dir, "notes.txt"), []byte("not a store"))
		}, refused: func(t *testing.T, _ string, err error) {
			if !errors.Is(err, bulk.ErrTargetNotEmpty) {
				t.Fatalf("open = %v, want bulk.ErrTargetNotEmpty", err)
			}
		}},
		{name: "unclean-wal-tail", prepare: func(ctx context.Context, t *testing.T, dir string) {
			makePaged(ctx, t, dir)
			corruptFirstFrame(t, walOf(dir))
		}, refused: func(t *testing.T, _ string, err error) {
			var unclean *store.UncleanPagedError
			if !errors.As(err, &unclean) {
				t.Fatalf("open = %v, want *store.UncleanPagedError", err)
			}
		}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			env := testfw.Begin(t)
			env.Parallel()
			ctx := ctxFor(t)
			dir := filepath.Join(env.TempDir(), "store")
			row.prepare(ctx, t, dir)
			before := treeDigest(t, dir)
			ctl := faultfs.NewController(faultfs.Config{Rand: env.Fork(), LogSize: 4096})
			popts := &paged.Options{FS: ctl.PageFS(pagefile.NewOSFS(nil)), WALFS: ctl.WALFS(faultfs.OSWALFS{})}
			o, err := store.OpenPagedCtx(ctx, dir, storeOpts(), popts)
			if row.refused == nil {
				if err != nil {
					t.Fatalf("open of the %s state: %v", row.name, err)
				}
				n, oerr := o.Paged().Order(ctx)
				cerr := o.CloseCtx(ctx)
				if oerr != nil || n != row.nodes {
					t.Fatalf("opened %s state holds %d nodes (%v), want %d", row.name, n, oerr, row.nodes)
				}
				if cerr != nil {
					t.Fatalf("close: %v", cerr)
				}
				requireNoHandles(t, ctl)
				return
			}
			if err == nil {
				_ = o.CloseCtx(ctx) // the test fails on the open that should have been refused
				t.Fatalf("the %s state opened, want a refusal", row.name)
			}
			row.refused(t, dir, err)
			for _, k := range writeKinds {
				if n := ctl.Count(k); n != 0 {
					t.Errorf("the refused open performed %d %s operations, want none: %v", n, k, opsOf(ctl, k))
				}
			}
			for _, k := range barrierKinds {
				if ops := opsOf(ctl, k); len(ops) != 0 {
					t.Logf("the refused open issued %d %s operations (no content change): %v", len(ops), k, ops)
				}
			}
			requireNoHandles(t, ctl)
			requireSameTree(t, "refused open", dir, before)
		})
	}
}

// opsOf returns the logged operations of kind k.
func opsOf(ctl *faultfs.Controller, k faultfs.Kind) []string {
	var out []string
	for _, op := range ctl.Log() {
		if op.Kind == k {
			out = append(out, op.String())
		}
	}
	return out
}

// requireNoHandles fails t for every handle the wrappers still hold open.
func requireNoHandles(t *testing.T, ctl *faultfs.Controller) {
	t.Helper()
	for _, h := range ctl.OpenHandles() {
		t.Errorf("file handle leak: %s is still open; opened at:\n%s", h.Path, h.Stack)
	}
}

// requireLegacy requires a *store.LegacyFormatError carrying version and
// naming cmd/gograph-migrate.
func requireLegacy(t *testing.T, err error, version uint16) {
	t.Helper()
	var lf *store.LegacyFormatError
	switch {
	case !errors.As(err, &lf):
		t.Fatalf("open = %v, want *store.LegacyFormatError", err)
	case lf.ControlVersion != version:
		t.Fatalf("LegacyFormatError.ControlVersion = %d, want %d", lf.ControlVersion, version)
	case !strings.Contains(err.Error(), "cmd/gograph-migrate"):
		t.Fatalf("legacy refusal %q does not name cmd/gograph-migrate", err)
	}
}

// requireUncommitted requires a *store.UncommittedStoreError.
func requireUncommitted(t *testing.T, _ string, err error) {
	t.Helper()
	var uc *store.UncommittedStoreError
	if !errors.As(err, &uc) {
		t.Fatalf("open = %v, want *store.UncommittedStoreError", err)
	}
}

// makePaged creates a paged store in dir holding one keyed node and closes it.
func makePaged(ctx context.Context, t *testing.T, dir string) {
	t.Helper()
	o, err := store.OpenPagedCtx(ctx, dir, storeOpts(), nil)
	if err != nil {
		t.Fatalf("create a paged store: %v", err)
	}
	err = o.Paged().Update(ctx, func(tx *paged.Tx[string, int64]) error {
		_, _, err := tx.CreateKeyedNode(ctx, "gate", []string{"G"}, nil)
		return err
	})
	if cerr := o.CloseCtx(ctx); err != nil || cerr != nil {
		t.Fatalf("write and close the paged store: %v, %v", err, cerr)
	}
}

// corruptFirstFrame flips one payload byte of the first frame of the oldest
// WAL segment that holds one (store/wal FORMAT.md: a 32-byte segment header
// and a frame header; the byte lies in the payload with the header of either family).
func corruptFirstFrame(t *testing.T, walPath string) {
	t.Helper()
	const segHeader, frameHeader = 32, wal.PagedHeaderSize
	segDir := wal.SegmentDir(walPath)
	ents, err := os.ReadDir(segDir)
	if err != nil {
		t.Fatalf("read %s: %v", segDir, err)
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	for _, name := range names {
		p := filepath.Join(segDir, name)
		b, err := os.ReadFile(p) //nolint:gosec // G304: p is a segment of the test's own store
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		const off = segHeader + frameHeader + 4
		if !strings.HasSuffix(name, ".wal") || len(b) <= off+4 || allZero(b[segHeader:off]) {
			continue
		}
		b[off] ^= 0xFF
		writeFile(t, p, b)
		return
	}
	t.Fatalf("no WAL segment under %s holds a frame", segDir)
}

// allZero reports whether b holds only zero bytes.
func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// mkdir creates dir and its parents.
func mkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
}

// writeFile writes b to p, creating p's directory.
func writeFile(t *testing.T, p string, b []byte) {
	t.Helper()
	mkdir(t, filepath.Dir(p))
	if err := os.WriteFile(p, b, 0o600); err != nil { //nolint:gosec // G703: p is under the test's own temporary directory
		t.Fatalf("write %s: %v", p, err)
	}
}

// remove deletes p.
func remove(t *testing.T, p string) {
	t.Helper()
	if err := os.Remove(p); err != nil {
		t.Fatalf("remove %s: %v", p, err)
	}
}

// requireLostControl: a log in segments always had a control file, of whatever version,
// and a creation that never committed still has its staging directory (rmp #3995).
func requireLostControl(t *testing.T, _ string, err error) {
	t.Helper()
	if !errors.Is(err, store.ErrCorruption) || errors.Is(err, store.ErrUncommittedStore) || errors.Is(err, store.ErrLegacyFormat) {
		t.Fatalf("open = %v, want store.ErrCorruption alone", err)
	}
}
