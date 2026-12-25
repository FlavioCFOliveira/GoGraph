package check_test

// What the review of Verify left (rmp #4055): the recovery in memory is no event of the process,
// and a system that has no file descriptor left says nothing about the store.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// seen4055 is a metrics backend that keeps what it was told.
type seen4055 struct {
	mu       sync.Mutex
	counters map[string]uint64
	gauges   map[string]float64
}

func (s *seen4055) IncCounter(name string, d uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counters[name] += d
}

func (s *seen4055) SetGauge(name string, v float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gauges[name] = v
}

func (*seen4055) ObserveLatency(string, time.Duration) {}

// recovery returns the counters of a recovery and all gauges, and forgets everything.
func (s *seen4055) recovery() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for name, n := range s.counters {
		if strings.HasPrefix(name, "store.recovery.") && n > 0 {
			out = append(out, name)
		}
	}
	for name := range s.gauges {
		// The close of any store sets these; the next publication of an open one sets
		// them again (godoc of Verify).
		if !strings.HasPrefix(name, "paged.admission.") && name != "store.pagecache.goroutines" {
			out = append(out, name)
		}
	}
	clear(s.counters)
	clear(s.gauges)
	slices.Sort(out)
	return out
}

// TestVerifyLeavesTheMetricsAlone: the counters of a recovery, one of which an operator is told
// to raise an alert for, and the gauges stay as they are when Verify recovers a store in memory,
// except the few that its documentation names.
// An open of the same store moves them.
func TestVerifyLeavesTheMetricsAlone(t *testing.T) {
	testfw.Begin(t)
	live := filepath.Join(t.TempDir(), "live")
	o := openVerify(t, live)
	putNodes(t, o, 0, 400)
	dir := cutOff(t, live)
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	// An end of the log that an open cuts off and counts: the last record is torn.
	_, seg, end := frames(t, dir)
	if err := os.Truncate(seg, end-3); err != nil {
		t.Fatal(err)
	}

	backend := &seen4055{counters: map[string]uint64{}, gauges: map[string]float64{}}
	metrics.SetBackend(backend)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	rep, err := check.Verify(t.Context(), dir, check.VerifyOptions{CrossReferences: true})
	if err != nil || !rep.OK() || rep.StaleIndexEntries != 0 || !rep.Recovered {
		t.Fatalf("Verify = %+v, %v; want a store that its recovery puts right", rep, err)
	}
	if got := backend.recovery(); len(got) > 0 {
		t.Errorf("Verify moved %q", got)
	}
	x := openVerify(t, dir)
	if err := x.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := backend.recovery(); !slices.Contains(got, "store.recovery.paged.tail_discarded") || !slices.Contains(got, "store.pagecache.size") {
		t.Errorf("the open moved only %q: the case proves nothing", got)
	}
}

// fullTable fails the open number at of the files it opens, and every later one, as a process
// without a free file descriptor does.
type fullTable struct{ n, at atomic.Int64 }

func (f *fullTable) open(path string) error {
	if f.n.Add(1) >= f.at.Load() {
		return &fs.PathError{Op: "open", Path: path, Err: syscall.EMFILE}
	}
	return nil
}

type fullPageFS struct {
	*pagefile.OSFS
	*fullTable
}

func (f fullPageFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	if err := f.open(path); err != nil {
		return nil, err
	}
	return f.OSFS.OpenFile(path, flag, mode)
}

type fullWALFS struct {
	faultfs.OSWALFS
	*fullTable
}

func (f fullWALFS) OpenFile(path string, flag int) (wal.WALFile, error) {
	if err := f.open(path); err != nil {
		return nil, err
	}
	return f.OSWALFS.OpenFile(path, flag)
}

// TestVerifyWithoutFileDescriptors: wherever the process runs out of file descriptors, Verify
// says so, and never that the store is damaged.
func TestVerifyWithoutFileDescriptors(t *testing.T) {
	testfw.Begin(t)
	live := filepath.Join(t.TempDir(), "live")
	o := openVerify(t, live)
	putNodes(t, o, 0, 400)
	dir := cutOff(t, live)
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	refused := 0
	for at := int64(1); ; at++ {
		table := &fullTable{}
		table.at.Store(at)
		rep, _, err := check.VerifyOn(t.Context(), fullPageFS{pagefile.NewOSFS(nil), table}, fullWALFS{fullTable: table}, dir, false)
		if table.n.Load() < at {
			if err != nil || !rep.OK() {
				t.Errorf("with all files: %+v, %v", rep, err)
			}
			break
		}
		refused++
		if !errors.Is(err, syscall.EMFILE) {
			t.Errorf("no descriptor from open %d on: report %+v, error %v; want EMFILE", at, rep, err)
		}
	}
	t.Logf("%d opens refused", refused)
	if refused < 10 {
		t.Errorf("only %d opens refused: the recovery was not reached", refused)
	}
}
