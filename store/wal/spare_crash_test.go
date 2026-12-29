package wal

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// copyCrashImage copies every file under src except the flock sentinel into
// dst, preserving the tree. Copied while the writer is still open, it is the
// state a kill -9 leaves: every acknowledged byte has been fsynced, and a
// process kill loses no page cache.
func copyCrashImage(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		if strings.HasSuffix(p, ".lock") {
			return nil
		}
		in, err := os.Open(p) //nolint:gosec // test path
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // test path
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	})
	if err != nil {
		t.Fatalf("copy crash image: %v", err)
	}
}

// TestOpen_CrashWithUnusedSpareRecovers: a crash leaves the active segment at
// its target size and the background preparer's spare segment created but
// unused. The log must read exactly the acknowledged commits, the next open
// must adopt the spare (and delete a surplus empty segment behind it), and the
// rollover that follows must append into the adopted spare, keeping every
// acknowledged commit.
func TestOpen_CrashWithUnusedSpareRecovers(t *testing.T) {
	t.Parallel()
	for _, surplus := range []bool{false, true} {
		name := "spare"
		if surplus {
			name = "spare+surplus"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			live := t.TempDir()
			walPath := filepath.Join(live, "wal")
			w, err := OpenWithOptions(walPath, Options{SegmentSize: MinSegmentSize})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { // close before the directory is removed (rmp #3095)
				if err := w.Close(); err != nil && !errors.Is(err, ErrWriterClosed) {
					t.Errorf("wal.Close: %v", err)
				}
			})
			acked := make([][]byte, 0, 17)
			for i := range 16 { // segment 1 reaches MinSegmentSize; the rollover is pending
				p := faultPayload(i, 64<<10)
				if err := commitOne(w, p); err != nil {
					t.Fatal(err)
				}
				acked = append(acked, p)
			}
			w.prepWG.Wait() // the background preparer has finished segment 2
			fi, err := os.Stat(SegmentPath(walPath, 2))
			if err != nil || fi.Size() != segHeaderSize {
				t.Fatalf("spare segment 2: %v (size %d), want a header-only spare", err, sizeOf(fi))
			}
			storeID := w.StoreID()

			img := filepath.Join(t.TempDir(), "img")
			copyCrashImage(t, live, img)
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			imgWAL := filepath.Join(img, "wal")
			if surplus {
				hdr := encodeSegmentHeader(familyCurrent, storeID, 3)
				if err := os.WriteFile(SegmentPath(imgWAL, 3), hdr[:], 0o600); err != nil {
					t.Fatal(err)
				}
			}
			assertPayloads(t, imgWAL, acked)

			w2, err := OpenWithOptions(imgWAL, Options{SegmentSize: MinSegmentSize})
			if err != nil {
				t.Fatalf("open the crash image: %v", err)
			}
			t.Cleanup(func() {
				if err := w2.Close(); err != nil && !errors.Is(err, ErrWriterClosed) {
					t.Errorf("wal.Close: %v", err)
				}
			})
			// The adopted spare suppresses the preparer until the next rollover, so
			// the directory now holds exactly segments 1 and 2.
			w2.prepWG.Wait()
			if got, want := segmentNames(t, imgWAL), []string{segmentName(1), segmentName(2)}; !slices.Equal(got, want) {
				t.Fatalf("segments after the open = %v, want %v (spare adopted, surplus deleted)", got, want)
			}
			p := faultPayload(100, 64)
			if err := commitOne(w2, p); err != nil { // crosses the boundary into the adopted spare
				t.Fatalf("commit across the boundary: %v", err)
			}
			acked = append(acked, p)
			if fi, err := os.Stat(SegmentPath(imgWAL, 2)); err != nil || fi.Size() <= segHeaderSize {
				t.Fatalf("the boundary commit did not land in the adopted spare: %v (size %d)", err, sizeOf(fi))
			}
			if err := w2.Close(); err != nil {
				t.Fatal(err)
			}
			assertPayloads(t, imgWAL, acked)
		})
	}
}

func sizeOf(fi os.FileInfo) int64 {
	if fi == nil {
		return -1
	}
	return fi.Size()
}

// segmentNames returns the base names of the segments of the log at walPath.
func segmentNames(t *testing.T, walPath string) []string {
	t.Helper()
	paths := segmentPaths(t, walPath)
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		out = append(out, filepath.Base(p))
	}
	return out
}
