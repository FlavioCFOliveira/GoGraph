package wal

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// leavingBackend ends the goroutine of the leader of a group commit.
type leavingBackend struct{}

func (leavingBackend) IncCounter(name string, _ uint64) {
	if name == "store.wal.SyncGroup.leader" {
		runtime.Goexit()
	}
}
func (leavingBackend) ObserveLatency(string, time.Duration) {}
func (leavingBackend) SetGauge(string, float64)             {}

// TestLeaderLeaves_4147: the metrics backend ends the goroutine that leads a group commit, behind the
// fsync. The commits that wait for that fsync are released, with both kinds of writer.
func TestLeaderLeaves_4147(t *testing.T) {
	testfw.Begin(t)
	metrics.SetBackend(leavingBackend{})
	defer metrics.SetBackend(nil)
	for name, open := range map[string]func(fsys *syncSeamFS) *Writer{
		"paged": func(fsys *syncSeamFS) *Writer { return openSeamWriter(t, fsys, v5Path(t)) },
		"one file": func(fsys *syncSeamFS) *Writer {
			f, err := fsys.OpenFile(filepath.Join(t.TempDir(), "log.wal"), os.O_RDWR|os.O_CREATE)
			if err != nil {
				t.Fatal(err)
			}
			w, err := OpenWith(f)
			if err != nil {
				t.Fatal(err)
			}
			return w
		},
	} {
		fsys := newSyncSeamFS()
		w := open(fsys)
		var mark int64
		if name == "paged" {
			mark = appendSys(t, w, 1)
		} else {
			var err error
			if mark, err = w.AppendRun(func(emit func([]byte) error) error { return emit([]byte("frame")) }); err != nil {
				t.Fatal(err)
			}
		}
		entered, release := make(chan struct{}, 8), make(chan struct{})
		fsys.setHook(func() error { entered <- struct{}{}; <-release; return nil })
		const followers = 4
		ended := make(chan struct{}, 1+followers)
		sync := func() {
			defer func() { ended <- struct{}{} }()
			if err := w.SyncGroup(mark); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
		go sync()
		<-entered
		for range followers {
			go sync()
		}
		time.Sleep(50 * time.Millisecond) // the followers wait by now
		close(release)
		for range 1 + followers {
			select {
			case <-ended:
			case <-time.After(10 * time.Second):
				t.Fatalf("%s: a follower waits for a leader that is gone", name)
			}
		}
		fsys.setHook(nil)
		if err := w.Close(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
