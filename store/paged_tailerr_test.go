package store_test

// paged_tailerr_test.go — regression test of the coordinator decision on the
// task 3488 findings: recovery.PagedOutcome.TailErr reports a benign torn WAL
// tail that the open discarded, on the store.OpenPaged path, as its godoc
// states. Before the fix the paged WAL writer, opened before recovery,
// truncated the torn frame, so recovery's own scan found a clean end and
// TailErr stayed nil.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

func TestPagedOutcomeTailErrReportsDiscardedTornTail(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	live := filepath.Join(root, "live")
	o, err := t3489Open(ctx, t, live)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Paged().Update(ctx, func(tx *paged.Tx[string, int64]) error {
		_, err := tx.CreateNode(ctx, []string{"N"}, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Two crash images: the commit made the WAL durable through its record,
	// and the copies hold no later checkpoint.
	clean, torn := filepath.Join(root, "clean"), filepath.Join(root, "torn")
	tailErrCopy(t, live, clean)
	tailErrCopy(t, live, torn)
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}

	t.Run("clean log", func(t *testing.T) {
		r, err := t3489Open(ctx, t, clean)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		if rec := r.PagedRecovery(); rec != nil && rec.TailErr != nil {
			t.Fatalf("TailErr of a clean log = %v, want nil", rec.TailErr)
		}
	})

	t.Run("torn tail", func(t *testing.T) {
		// Cut one byte off the active segment: its last frame is torn.
		seg := activeSegment(t, filepath.Join(torn, paged.WALFileName))
		fi, err := os.Stat(seg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(seg, fi.Size()-1); err != nil {
			t.Fatal(err)
		}
		r, err := t3489Open(ctx, t, torn)
		if err != nil {
			t.Fatalf("open after a torn tail: %v", err)
		}
		defer func() { _ = r.Close() }()
		rec := r.PagedRecovery()
		if rec == nil {
			t.Fatal("no recovery outcome")
		}
		if !errors.Is(rec.TailErr, wal.ErrTornFrame) {
			t.Fatalf("TailErr = %v, want the discarded torn frame (wal.ErrTornFrame)", rec.TailErr)
		}
		if !rec.IsClean() {
			t.Fatal("a benign torn tail made the outcome unclean")
		}
	})
}

// tailErrCopy copies the open store directory src to dst, data files first
// and the WAL last: what a crash at that moment could leave.
func tailErrCopy(t *testing.T, src, dst string) {
	t.Helper()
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
		b, err := os.ReadFile(filepath.Join(src, rel)) //nolint:gosec // G304: a path under the test's own t.TempDir
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dst, rel)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, rel), b, 0o600); err != nil { //nolint:gosec // G703: rel comes from walking the test's own t.TempDir
			t.Fatal(err)
		}
	}
}

// activeSegment returns the segment of the WAL at walPath that holds its last
// frame: the highest-numbered segment longer than an empty spare.
func activeSegment(t *testing.T, walPath string) string {
	t.Helper()
	entries, err := os.ReadDir(wal.SegmentDir(walPath))
	if err != nil {
		t.Fatal(err)
	}
	type seg struct {
		path string
		size int64
	}
	var segs []seg
	minSize := int64(-1)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		segs = append(segs, seg{filepath.Join(wal.SegmentDir(walPath), e.Name()), fi.Size()})
		if minSize < 0 || fi.Size() < minSize {
			minSize = fi.Size()
		}
	}
	slices.SortFunc(segs, func(a, b seg) int {
		if a.path < b.path {
			return -1
		}
		return 1
	})
	for i := len(segs) - 1; i >= 0; i-- {
		if segs[i].size > minSize || len(segs) == 1 {
			return segs[i].path
		}
	}
	t.Fatalf("no WAL segment holds a frame: %v", segs)
	return ""
}
