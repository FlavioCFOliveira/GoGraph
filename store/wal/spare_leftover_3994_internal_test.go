package wal

// Regression tests of rmp #3994: a segment that could not be prepared left its file
// behind, and the rollover that needed the segment later stopped the store with "file
// exists", although the cause was gone.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// spareFS fails one step in the creation of segment 2, once.
type spareFS struct {
	osWALFS
	step     string // "write", "sync" or "dirsync"
	noRemove bool   // the removal of the file fails too
	failed   atomic.Bool
}

type spareFile struct {
	WALFile
	fs *spareFS
}

func (s *spareFS) fail(step string) bool {
	return s.step == step && s.failed.CompareAndSwap(false, true)
}

func (s *spareFS) OpenFile(p string, flag int) (WALFile, error) {
	f, err := s.osWALFS.OpenFile(p, flag)
	if err == nil && flag&os.O_EXCL != 0 && strings.HasSuffix(p, "02.wal") {
		return spareFile{f, s}, nil
	}
	return f, err
}

func (s *spareFS) Remove(p string) error {
	if s.noRemove && strings.HasSuffix(p, "02.wal") {
		s.noRemove = false
		return syscall.EIO
	}
	return s.osWALFS.Remove(p)
}

func (f spareFile) Write(p []byte) (int, error) {
	if f.fs.fail("write") {
		return 0, syscall.ENOSPC
	}
	return f.WALFile.Write(p)
}

func (f spareFile) Sync() error {
	if f.fs.fail("sync") {
		return syscall.EIO
	}
	return f.WALFile.Sync()
}

func TestSegmentPreparationFailureIsRepaired(t *testing.T) {
	for _, tc := range []struct {
		step             string
		noRemove, reopen bool
	}{
		{"write", false, false}, {"write", true, false}, {"write", true, true},
		{"sync", false, false}, {"sync", true, false}, {"sync", true, true},
		{"dirsync", false, false}, {"dirsync", true, false}, {"dirsync", true, true},
	} {
		name := tc.step
		if tc.noRemove {
			name += ", file left"
		}
		if tc.reopen {
			name += ", reopened"
		}
		t.Run(name, func(t *testing.T) {
			env := testfw.Begin(t)
			fsys := &spareFS{step: tc.step, noRemove: tc.noRemove}
			dirFsync := func(p string) error {
				if strings.HasSuffix(p, "02.wal") && fsys.fail("dirsync") {
					return syscall.EIO
				}
				return parentDirFsync(p)
			}
			path := filepath.Join(env.TempDir(), "wal")
			open := func() *Writer {
				w, err := openSegmented(t.Context(), path, fsys, dirFsync, nil, MinSegmentSize, true, PagedVersion, MinBufferBytes, 7, &Options{RefuseUncleanTail: true})
				if err != nil {
					t.Fatal(err)
				}
				return w
			}
			w := open()
			w.prepWG.Wait()
			if !fsys.failed.Load() {
				t.Fatal("the preparation did not fail")
			}
			if tc.reopen {
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				w = open()
			}
			defer func() {
				if err := w.Close(); err != nil {
					t.Error(err)
				}
			}()
			rec := make([]byte, 128<<10)
			for i := range 20 { // two rollovers
				lsn, err := w.pl.appendRun(func(emit func([]byte) (int64, error)) error { _, err := emit(rec); return err })
				if err == nil {
					err = w.SyncGroup(lsn)
				}
				if err != nil {
					t.Fatalf("append %d: %v", i, err)
				}
			}
			if w.segNo < 3 {
				t.Fatalf("the log is in segment %d: no rollover", w.segNo)
			}
		})
	}
}

// TestUnusedSegmentWithDataIsKept: a file in the place of the next segment that holds
// more than a header is never removed.
func TestUnusedSegmentWithDataIsKept(t *testing.T) {
	env := testfw.Begin(t)
	path := filepath.Join(env.TempDir(), "wal")
	w, err := openSegmented(t.Context(), path, osWALFS{}, parentDirFsync, nil, MinSegmentSize, false, PagedVersion, MinBufferBytes, 7, &Options{RefuseUncleanTail: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }() // nothing was logged
	p := SegmentPath(path, 5)
	if err := os.WriteFile(p, make([]byte, segHeaderSize+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := w.createSegment(5); !errors.Is(err, os.ErrExist) {
		t.Errorf("createSegment over a used file = %v, want ErrExist", err)
	}
	if fi, err := os.Stat(p); err != nil || fi.Size() != segHeaderSize+1 {
		t.Errorf("the file changed: %v, %v", fi, err)
	}
}
