package cypher_test

// The store of the tests that make a page read fail (rmp #4065, #4072).

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// readFaultFS fails one page read, the one that brings left below zero, and with all set every
// read after it. With all set, the reads of the store itself ([readOfTheStore]) neither fail nor count.
// For the reads ahead see [readAhead].
type readFaultFS struct {
	pagefile.FS
	left  *atomic.Int64 // reads until the failing one; negative: none fails
	reads *atomic.Int64
	hits  *atomic.Int64
	all   *atomic.Bool
	who   *failedReaders
	watch *atomic.Pointer[func(callers []string)] // called before each read, when set
}

// failedReaders keeps the callers of the failed reads.
type failedReaders struct {
	mu    sync.Mutex
	calls [][]string // guarded by mu
}

type readFaultFile struct {
	pagefile.File
	fs readFaultFS
}

func (f readFaultFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	file, err := f.FS.OpenFile(path, flag, mode)
	if err != nil || filepath.Ext(path) != ".bin" {
		return file, err
	}
	return &readFaultFile{file, f}, nil
}

func (f *readFaultFile) ReadAt(p []byte, off int64) (int, error) {
	f.fs.reads.Add(1)
	if w := f.fs.watch.Load(); w != nil && !readOfTheStore() {
		(*w)(readers())
	}
	if f.fs.all.Load() && readOfTheStore() {
		return f.File.ReadAt(p, off)
	}
	if readAhead() {
		if f.fs.all.Load() && f.fs.hits.Load() > 0 {
			return 0, &fs.PathError{Op: "read", Path: "page", Err: syscall.EIO}
		}
		return f.File.ReadAt(p, off)
	}
	if f.fs.left.Load() >= 0 && f.fs.left.Add(-1) == -1 || f.fs.all.Load() && f.fs.hits.Load() > 0 {
		f.fs.hits.Add(1)
		f.fs.who.mu.Lock()
		if len(f.fs.who.calls) < 40 {
			f.fs.who.calls = append(f.fs.who.calls, readers())
		}
		f.fs.who.mu.Unlock()
		return 0, &fs.PathError{Op: "read", Path: "page", Err: syscall.EIO}
	}
	return f.File.ReadAt(p, off)
}

// readOfTheStore reports whether the read that calls it is made for the store and not for a
// statement: by the purger, or by the pool that ends the rollback of an earlier statement.
func readOfTheStore() bool {
	return slices.ContainsFunc(readers(), func(f string) bool {
		return strings.HasSuffix(f, "/undo.(*Purger).run") || strings.HasSuffix(f, "/undo.(*RollbackPool).work")
	})
}

// readAhead reports whether the read that calls it is one of the prefetcher, or one of neighbouring pages
// (store/pagecache, run.go): a statement may end without the page, and reads it again itself when it needs it. Such a read is never the one that
// begins the failures. While all reads fail it fails too, and is not counted.
func readAhead() bool {
	return slices.ContainsFunc(readers(), func(f string) bool {
		return strings.HasSuffix(f, "/pagecache.(*Prefetcher).loop") || strings.HasSuffix(f, "/pagecache.readRun")
	})
}

// readers returns the functions of the module that wait for the read that calls it, innermost first.
func readers() (names []string) {
	var pcs [96]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		f, more := frames.Next()
		if strings.Contains(f.Function, "/GoGraph/") {
			names = append(names, f.Function)
		}
		if !more {
			return names
		}
	}
}

type readFaultStore struct {
	g   *lpg.Graph[string, float64]
	eng *cypher.Engine
	fs  readFaultFS
}

// failedReads names, for each failed read since it was last called, who made it, and counts them.
func (s *readFaultStore) failedReads() (who string, needed int) {
	s.fs.who.mu.Lock()
	defer s.fs.who.mu.Unlock()
	var b strings.Builder
	for _, fs := range s.fs.who.calls {
		needed++
		b.WriteString("\n\t")
		for _, f := range fs {
			f = f[strings.LastIndex(f, "/GoGraph/")+len("/GoGraph/"):]
			if !strings.HasPrefix(f, "store/page") && !strings.HasPrefix(f, "cypher_test.") {
				b.WriteString(" < " + f)
			}
		}
	}
	s.fs.who.calls = nil
	return b.String(), needed
}

func openReadFault(t *testing.T, dir string, cache int64, o *cypher.EngineOptions) *readFaultStore {
	t.Helper()
	s := &readFaultStore{fs: readFaultFS{pagefile.NewOSFS(nil), new(atomic.Int64), new(atomic.Int64), new(atomic.Int64), new(atomic.Bool), new(failedReaders), new(atomic.Pointer[func([]string)])}}
	s.fs.left.Store(-1)
	db, err := store.OpenPaged(dir, store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()},
		&paged.Options{NoSync: true, FS: s.fs, PageCacheBytes: cache})
	if err != nil {
		t.Fatal(err)
	}
	s.g = db.Graph()
	s.eng = cypher.NewEngineWithOptions(s.g, *o)
	t.Cleanup(func() {
		s.fs.left.Store(-1)
		s.fs.all.Store(false)
		_ = s.eng.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := db.CloseCtx(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return s
}

// The nodes and relationships fill more pages than the cache has frames, so every statement
// reads pages; the texts are long enough for pages of their own.
func fillReadFault(t *testing.T, s *readFaultStore) {
	t.Helper()
	for _, q := range []string{
		"CREATE INDEX FOR (n:N) ON (n.i)",
		"UNWIND range(1, 120) AS i CREATE (:N {i: i, z: i % 7, t: reduce(s = toString(i), x IN range(1, 9) | s + s)})",
		"UNWIND range(1, 40) AS i CREATE (:M {i: i, t: reduce(s = toString(i), x IN range(1, 11) | s + s)})",
		"MATCH (a:N), (b:N) WHERE b.i = a.i + 1 OR b.i = a.i + 5 CREATE (a)-[:R {w: a.i * 1000 + b.i, t: reduce(s = toString(b.i), x IN range(1, 8) | s + s)}]->(b)",
		"UNWIND range(1, 90) AS i CREATE (:F {t: reduce(s = toString(i + 10), x IN range(1, 13) | s + s)})",
		"MATCH (a:N), (b:M) WHERE b.i * 3 = a.i CREATE (a)-[:S {w: a.i}]->(b)",
	} {
		if _, _, err := drainFault(s.eng.RunInTx(t.Context(), q, nil)); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// chill fills the cache with pages no statement under test needs, so that it reads its own.
func (s *readFaultStore) chill(t *testing.T) {
	t.Helper()
	if _, _, err := drainFault(s.eng.Run(t.Context(), "MATCH (f:F) RETURN count(f.t + 'x')", nil)); err != nil {
		t.Fatal(err)
	}
}

func drainFault(r *cypher.Result, err error) (rows []string, complete bool, _ error) {
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = r.Close() }()
	for r.Next() {
		rows = append(rows, faultRow(r))
	}
	return rows, r.Err() == nil, r.Err()
}

func faultRow(r *cypher.Result) string {
	var b strings.Builder
	for i := range r.Columns() {
		fmt.Fprintf(&b, "|%#v", r.ValueAt(i))
	}
	return b.String()
}
