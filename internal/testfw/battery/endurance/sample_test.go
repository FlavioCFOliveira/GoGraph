package endurance_test

// The samples of a life, one CSV line each.

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"math/bits"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// The columns of samples.csv. The time is the seconds since the run started;
// sizes are bytes, latencies microseconds, rates per second. Resident memory is 0
// where the system has no /proc.
const (
	colTime = iota
	colLife
	colHeap
	colRSS
	colGoroutines
	colFiles
	colPages
	colWAL
	colUndoLive
	colPurgeHistory
	colPurgeLag
	colRedoDistance
	colCheckpoints
	colRevoked
	colConflicts
	colWrites
	colWriteP50
	colWriteP99
	colReads
	colReadP50
	colReadP99
	columns
)

var columnNames = [columns]string{
	"seconds", "life", "heap", "rss", "goroutines", "files", "store_bytes", "wal_bytes", "undo_live_bytes",
	"purge_history", "purge_lag_ts", "redo_distance", "checkpoints", "revoked", "conflicts",
	"writes_s", "write_p50_us", "write_p99_us", "reads_s", "read_p50_us", "read_p99_us",
}

// histogram counts latencies in buckets of an eighth of a power of two.
type histogram struct{ n [64 * 8]atomic.Uint64 }

func (h *histogram) observe(d time.Duration) {
	v := uint64(max(d.Microseconds(), 8))
	e := bits.Len64(v) - 4
	h.n[e*8+int(v>>e)-8].Add(1)
}

// take empties h and returns its count and the lower bounds of two quantiles.
func (h *histogram) take() (n uint64, p50, p99 float64) {
	var c [len(h.n)]uint64
	for i := range h.n {
		c[i] = h.n[i].Swap(0)
		n += c[i]
	}
	at := func(q float64) float64 {
		left := int64(q * float64(n))
		for i := range c {
			if left -= int64(c[i]); left < 0 {
				return float64(uint64(8+i%8) << (i / 8))
			}
		}
		return 0
	}
	return n, at(0.5), at(0.99)
}

// sampler writes the samples of a life. The load feeds the histograms; one
// goroutine samples.
type sampler struct {
	l             *life
	f             *os.File
	parent        int
	last          time.Time
	taken         int
	writes, reads histogram
}

func newSampler(l *life) (*sampler, error) {
	f, err := os.OpenFile(filepath.Join(l.cfg.Out, "samples.csv"), os.O_APPEND|os.O_WRONLY, 0o600)
	return &sampler{l: l, f: f, parent: os.Getppid(), last: time.Now()}, err
}

func (s *sampler) close() error { return s.f.Close() }

// sample writes one line. It fails when the store outgrows its limit or the
// parent is gone.
func (s *sampler) sample() error {
	if os.Getppid() != s.parent {
		return errors.New("the parent process ended")
	}
	if err := s.l.leaks.leak(s.l.cfg.Fault); err != nil {
		return err
	}
	var v [columns]float64
	l, c := s.l, s.l.o.Paged().Components()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	now := time.Now()
	window := max(now.Sub(s.last).Seconds(), 1e-3)
	s.last = now
	v[colTime], v[colLife] = now.Sub(l.cfg.Start).Seconds(), float64(l.cfg.Life)
	v[colHeap], v[colRSS], v[colGoroutines] = float64(m.HeapAlloc), residentBytes(), float64(runtime.NumGoroutine())
	files, err := os.ReadDir("/dev/fd")
	if err != nil {
		return err
	}
	v[colFiles] = float64(len(files))
	if v[colPages], v[colWAL], err = diskBytes(l.cfg.Dir); err != nil {
		return err
	}
	undo, purge, cp := c.Undo.SpaceStats(), c.Purger.Stats(), c.Checkpoint.Stats()
	v[colUndoLive], v[colPurgeHistory], v[colPurgeLag] = float64(undo.LiveBytes), float64(purge.History), float64(purge.LagTS)
	v[colRedoDistance], v[colCheckpoints] = float64(cp.RedoDistance), float64(cp.Checkpoints)
	v[colRevoked], v[colConflicts] = float64(c.Retention.Stats().Revoked), float64(l.conflicts.Load())
	n, p50, p99 := s.writes.take()
	v[colWrites], v[colWriteP50], v[colWriteP99] = float64(n)/window, p50, p99
	n, p50, p99 = s.reads.take()
	v[colReads], v[colReadP50], v[colReadP99] = float64(n)/window, p50, p99

	var b []byte
	for i := range v {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendFloat(b, v[i], 'f', -1, 64)
	}
	if _, err := s.f.Write(append(b, '\n')); err != nil {
		return err
	}
	s.taken++
	if cp.Failures > 0 {
		return fmt.Errorf("%d checkpoints failed: %s", cp.Failures, cp.LastError)
	}
	if used := int64(v[colPages] + v[colWAL]); used > l.cfg.MaxDisk {
		return fmt.Errorf("the store uses %d bytes, the limit is %d", used, l.cfg.MaxDisk)
	}
	return nil
}

// diskBytes returns the sizes of the store files and of the WAL. A segment that
// a checkpoint removes meanwhile counts as nothing.
func diskBytes(dir string) (pages, log float64, err error) {
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if rel := strings.TrimPrefix(path, dir+string(filepath.Separator)); strings.HasPrefix(rel, "wal") {
			log += float64(info.Size())
		} else {
			pages += float64(info.Size())
		}
		return nil
	})
	return pages, log, err
}

// residentBytes returns the resident memory of the process, 0 without /proc.
func residentBytes() float64 {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	f := bytes.Fields(b)
	if len(f) < 2 {
		return 0
	}
	n, err := strconv.ParseFloat(string(f[1]), 64)
	if err != nil {
		return 0
	}
	return n * float64(os.Getpagesize())
}
