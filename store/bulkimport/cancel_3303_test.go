package bulkimport_test

// cancel_3303_test.go — rmp #3303.
//
// A publish used to check its context once before the CSR build and then
// serialise the whole snapshot into memory without looking at it again, so a
// SIGINT waited for the whole capture (minutes on a large import). The publish
// now polls the context inside the CSR build, inside every component walk and
// on every staging-buffer flush. This test cancels the context from inside the
// write of each component in turn and requires context.Canceled within one
// second, with nothing left in the store directory.
//
// Layer: short.

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/bulkimport"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
)

// cancelFS is the operating system behind the publish seam. The first Write to
// the component named target cancels the publish's context and records when.
type cancelFS struct {
	target string
	cancel context.CancelFunc
	once   sync.Once
	at     time.Time
}

// cancelFile is an *os.File (so the publish keeps every capability it uses on
// the operating system) whose Write first fires the cancellation.
type cancelFile struct {
	*os.File
	fs *cancelFS
}

func (f cancelFile) Write(b []byte) (int, error) {
	f.fs.once.Do(func() {
		f.fs.at = time.Now()
		f.fs.cancel()
	})
	return f.File.Write(b)
}

func (c *cancelFS) ReadDir(dir string) ([]fs.DirEntry, error)   { return os.ReadDir(dir) }
func (c *cancelFS) MkdirAll(dir string, perm fs.FileMode) error { return os.MkdirAll(dir, perm) }

func (c *cancelFS) Create(path string) (snapshot.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // test temp dir
	if err != nil || filepath.Base(path) != c.target {
		return f, err
	}
	return cancelFile{File: f, fs: c}, nil
}

func (c *cancelFS) OpenComponent(path string) (snapshot.ReadFile, error) {
	return os.Open(path) //nolint:gosec // test temp dir
}

func (c *cancelFS) Open(path string) (snapshot.ReadFile, error) {
	return os.Open(path) //nolint:gosec // test temp dir
}

func (c *cancelFS) Rename(oldPath, newPath string) error  { return os.Rename(oldPath, newPath) }
func (c *cancelFS) Remove(path string) error              { return os.Remove(path) }
func (c *cancelFS) RemoveAll(path string) error           { return os.RemoveAll(path) }
func (c *cancelFS) Stat(path string) (fs.FileInfo, error) { return os.Stat(path) }
func (c *cancelFS) DirSync(string) error                  { return nil }
func (c *cancelFS) ParentDirSync(string) error            { return nil }

// TestPublish_CancelMidCaptureReturnsPromptly cancels inside the write of each
// snapshot component. The graph is large enough that every component spans
// several staging-buffer flushes and every walk several polls.
func TestPublish_CancelMidCaptureReturnsPromptly(t *testing.T) {
	t.Parallel()
	const n = 20000
	b := bulkimport.New[int64](bulkimport.Options{ExpectNodes: n})
	for i := range n {
		k := "n" + strconv.Itoa(i)
		if err := b.AddNode(bulkimport.Node{Key: k, Labels: []string{"N"}, Properties: map[string]lpg.PropertyValue{
			"id": lpg.Int64Value(int64(i)), "name": lpg.StringValue("name-" + k),
		}}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range n {
		e := bulkimport.Edge[int64]{Src: "n" + strconv.Itoa(i), Dst: "n" + strconv.Itoa((i*7+3)%n), Weight: 1, Type: "R",
			Properties: map[string]lpg.PropertyValue{"since": lpg.Int64Value(int64(i))}}
		if err := b.AddEdges([]bulkimport.Edge[int64]{e, e}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{
		snapshot.CSRFile, snapshot.LabelsFile, snapshot.PropertiesFile,
		snapshot.MapperFile, snapshot.EdgeHandlesFile,
	} {
		t.Run(target, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c := &cancelFS{target: target, cancel: cancel}
			dir := filepath.Join(t.TempDir(), "store")
			_, err := bulkimport.PublishFS[int64](ctx, c, dir, b, nil)
			done := time.Now()
			if c.at.IsZero() {
				t.Fatalf("the publish never wrote %s", target)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("PublishFS cancelled during %s = %v, want context.Canceled", target, err)
			}
			if lag := done.Sub(c.at); lag > time.Second {
				t.Fatalf("PublishFS returned %v after the cancellation, want within 1s", lag)
			}
			entries, rerr := os.ReadDir(dir)
			if rerr != nil {
				t.Fatal(rerr)
			}
			if len(entries) != 0 {
				t.Fatalf("a cancelled publish left %d entries in the store directory (first %q)", len(entries), entries[0].Name())
			}
		})
	}
}
