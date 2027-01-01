package wal_test

// Tests of the end of a paged log after an fsync that failed (rmp #4050): the next process
// reads bytes from the cache of the operating system that the disk does not hold and that no
// fsync will write. What it opens and what it acknowledges must survive a power failure.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

const recs4050 = 14 // two rollovers

func size4050(n uint64) int {
	if n%4 == 3 {
		return 10 // shares its pages with its neighbours
	}
	return 200 << 10
}

// add4050 logs record n and makes it durable.
func add4050(w *wal.Writer, n uint64) error {
	lsn, err := logRecord(w, payload(n, size4050(n)))
	if err != nil {
		return err
	}
	return w.SyncGroup(lsn)
}

// numbers4050 reads the log and returns the numbers of its records.
func numbers4050(t *testing.T, d *simdisk.Disk) []uint64 {
	t.Helper()
	frames, _, err := readLog(d)
	if err != nil && !errors.Is(err, wal.ErrTornFrame) {
		t.Fatalf("the log is refused: %v", err)
	}
	got := make([]uint64, 0, len(frames))
	for _, f := range frames {
		n := binary.LittleEndian.Uint64(f.Payload)
		if n <= recs4050 && !bytes.Equal(f.Payload, payload(n, size4050(n))) {
			t.Fatalf("record %d has other content", n)
		}
		got = append(got, n)
	}
	return got
}

// lose4050 writes a log on a new disk until its nth fsync of a segment, or of the directory
// for the name of one, fails. The process dies in it when kill is set, else it sees the error and closes the log. It
// returns the acknowledged records and whether an fsync failed.
func lose4050(t *testing.T, r *rand.Rand, n int, kill bool) (d *simdisk.Disk, acked []uint64, failed bool) {
	t.Helper()
	d = tailDisk(t, r.Uint64())
	c := faultfs.NewController(faultfs.Config{Rand: rand.New(rand.NewPCG(r.Uint64(), 0))}) //nolint:gosec // G404: test data
	dead := false
	c.FailOnSerial(func(op faultfs.Op) error {
		if dead {
			return errors.New("the process died")
		}
		if (op.Kind == faultfs.KindSync || op.Kind == faultfs.KindSyncDir) && filepath.Ext(op.Path) == ".wal" {
			n--
			if n == 0 {
				if op.Kind == faultfs.KindSync {
					d.ArmSyncFaultForPath(op.Path)
				} else {
					d.ArmParentDirSyncFaultForPath(op.Path)
				}
				failed, dead = true, kill
			}
		}
		return nil
	})
	w, err := wal.OpenFSWithOptions(c.WALFS(d.WALFS()), tailDir+"/wal", tailOpts)
	if err != nil {
		if !failed {
			t.Fatal(err)
		}
		return d, nil, true
	}
	d.SetDirSyncFaultLoses(true)
	for i := uint64(1); i <= recs4050; i++ {
		if add4050(w, i) != nil {
			break
		}
		acked = append(acked, i)
	}
	_ = w.Close() // it fails when the log has failed
	d.CrashProcess()
	return d, acked, failed
}

// TestLogEndAfterFailedFsync lets every fsync of a segment and of the name of a segment fail in
// turn, of the first segment and of later ones. The pages it lost stay in the cache, or some or all have left it. The
// power fails at every change of the next open, or after a commit.
func TestLogEndAfterFailedFsync(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	runs, rewritten := 0, 0
	for n, more := 1, true; more; n++ {
		for _, evict := range []int{0, 2, 4} { // quarters of the lost pages
			kill := r.IntN(4) > 0
			for at := 1; ; at++ {
				d, acked, failed := lose4050(t, r, n, kill)
				if more = failed; !failed {
					break
				}
				runs++
				d.EvictLost(func(string, int64) bool { return r.IntN(4) < evict })
				where := fmt.Sprintf("fsync %d failed, kill=%t, evict %d/4, power fails at change %d of the open", n, kill, evict, at)
				if d.LostPages() > 0 {
					rewritten++
				}
				c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
				left, dead := at, false
				c.FailOnSerial(func(op faultfs.Op) error {
					switch op.Kind {
					case faultfs.KindOpen, faultfs.KindRead, faultfs.KindStat, faultfs.KindSeek, faultfs.KindClose:
						return nil
					}
					left--
					if left == 0 {
						dead = true
						if op.Kind == faultfs.KindSync {
							d.SyncBegun(op.Path)
						}
						d.CrashHost()
					}
					if dead {
						return errors.New("the machine is off")
					}
					return nil
				})
				want := acked
				w, err := wal.OpenFSWithOptions(c.WALFS(d.WALFS()), tailDir+"/wal", tailOpts)
				if err != nil && !dead {
					t.Fatalf("%s: open: %v", where, err)
				}
				if err == nil {
					if !dead {
						want = numbers4050(t, d) // shown by an open: they must stay
					}
					if add4050(w, 100) == nil && !dead {
						want = append(want, 100)
					}
					if !dead {
						d.CrashHost()
					}
					_ = w.Close() // the dead machine
				}
				got := numbers4050(t, d)
				if len(got) < len(want) || !slices.Equal(got[:len(want)], want) || !slices.IsSorted(got) {
					t.Fatalf("%s: the log holds %v, want %v first", where, got, want)
				}
				if w, err = wal.OpenFSWithOptions(d.WALFS(), tailDir+"/wal", tailOpts); err != nil {
					t.Fatalf("%s: open after the power failure: %v", where, err)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				if !dead { // the open made fewer changes
					break
				}
				if testfw.Layer() == testfw.Short {
					at += r.IntN(3)
				}
			}
		}
	}
	if runs < 50 || rewritten < 20 {
		t.Fatalf("%d runs, %d with lost pages at the open: too few to prove anything", runs, rewritten)
	}
}

// TestLogEndEvictedDuringOpen takes the lost pages out of the cache between the scan of the
// log and the moment when its end is read again: the open must not write what it reads then,
// nor trust the end it found.
func TestLogEndEvictedDuringOpen(t *testing.T) {
	env := testfw.Begin(t)
	// The open of a segment to write the end again follows the one to read it again.
	reread := 0
	for _, evictAt := range []*int{nil, &reread} {
		d, acked, _ := lose4050(t, env.Rand(), 4, true)
		c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
		opens, evicted, wrote := 0, 0, false
		c.FailOnSerial(func(op faultfs.Op) error {
			if filepath.Ext(op.Path) != ".wal" || wrote {
				return nil
			}
			switch op.Kind {
			case faultfs.KindOpen:
				opens++
				if evictAt != nil && opens == *evictAt {
					evicted = d.EvictLost(func(string, int64) bool { return true })
				}
			case faultfs.KindWrite:
				wrote = true
			}
			return nil
		})
		w, err := wal.OpenFSWithOptions(c.WALFS(d.WALFS()), tailDir+"/wal", tailOpts)
		if err != nil {
			t.Fatal(err)
		}
		if evictAt == nil {
			reread = opens - 1
			_ = w.Close()
			continue
		}
		if evicted == 0 {
			t.Fatalf("no page was evicted at open %d of a segment", reread)
		}
		if err := add4050(w, 100); err != nil {
			t.Fatal(err)
		}
		d.CrashHost()
		_ = w.Close() // the dead machine
		want := append(slices.Clone(acked), 100)
		if got := numbers4050(t, d); !slices.Equal(got, want) {
			t.Fatalf("the log holds %v, want %v", got, want)
		}
	}
}

// TestLogEndRewriteDiskFull: writing the end of the log again needs room that the disk may not
// have. The open fails, changes nothing, and works when there is room.
func TestLogEndRewriteDiskFull(t *testing.T) {
	env := testfw.Begin(t)
	d, _, _ := lose4050(t, env.Rand(), 4, true)
	before := numbers4050(t, d)
	image := d.Snapshot()
	c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
	c.FailOn(func(op faultfs.Op) error {
		if op.Kind == faultfs.KindWrite {
			return syscall.ENOSPC
		}
		return nil
	})
	if w, err := wal.OpenFSWithOptions(c.WALFS(d.WALFS()), tailDir+"/wal", tailOpts); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("open on a full disk: %v, %v, want ENOSPC", w, err)
	}
	for p, b := range d.Snapshot() {
		if filepath.Ext(p) == ".wal" && !bytes.Equal(b, image[p]) {
			t.Errorf("the failed open changed %s", p)
		}
	}
	d.CrashProcess()
	w, err := wal.OpenFSWithOptions(d.WALFS(), tailDir+"/wal", tailOpts)
	if err != nil {
		t.Fatal(err)
	}
	d.CrashHost()
	_ = w.Close() // the dead machine
	if got := numbers4050(t, d); !slices.Equal(got, before) {
		t.Fatalf("the log holds %v, want %v", got, before)
	}
}

// TestOpenRewritesOnlyWhatIsNotProved: an open after a clean close writes nothing into the log,
// one after a kill writes at most the records of the last fsync, and one of a copy writes the
// last segment.
func TestOpenRewritesOnlyWhatIsNotProved(t *testing.T) {
	env := testfw.Begin(t)
	for _, tc := range []struct {
		name          string
		clean, copied bool
		min, max      int64
	}{
		{"clean close", true, false, 0, 0},
		{"kill", false, false, 200 << 10, 201 << 10},
		{"copy", true, true, 401 << 10, wal.MinSegmentSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := tailDisk(t, env.Rand().Uint64())
			w, err := wal.OpenFSWithOptions(d.WALFS(), tailDir+"/wal", tailOpts)
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range []uint64{1, 2, 4} {
				if err := add4050(w, n); err != nil {
					t.Fatal(err)
				}
			}
			if tc.clean {
				p0, err := w.BeginCheckpoint()
				if err != nil {
					t.Fatal(err)
				}
				if err := w.MarkCheckpoint(p0, p0); err != nil {
					t.Fatal(err)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				d.CrashProcess()
				_ = w.Close() // the dead process
			}
			c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
			var syncs int64
			c.FailOnSerial(func(op faultfs.Op) error {
				if op.Path == wal.SegmentPath(tailDir+"/wal", 1) && op.Kind == faultfs.KindSync {
					syncs++
				}
				return nil
			})
			o := tailOpts
			o.Copied = tc.copied
			if w, err = wal.OpenFSWithOptions(c.WALFS(d.WALFS()), tailDir+"/wal", o); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = w.Close() }()
			if wrote := c.BytesWritten(); wrote < tc.min || wrote > tc.max || syncs != 1 {
				t.Errorf("the open wrote %d bytes and synced the segment %d times, want %d to %d bytes and once", wrote, syncs, tc.min, tc.max)
			}
		})
	}
}

// logBytes4054 returns the size of all segments.
func logBytes4054(d *simdisk.Disk) (n int) {
	for p, b := range d.Snapshot() {
		if filepath.Ext(p) == ".wal" {
			n += len(b)
		}
	}
	return n
}

// TestLeftoverThatStaysDoesNotKeepTheLog: a segment that an earlier process left and that cannot
// be removed is reported, and the segments of this writer go all the same (rmp #4054).
func TestLeftoverThatStaysDoesNotKeepTheLog(t *testing.T) {
	env := testfw.Begin(t)
	path := tailDir + "/wal"
	d, _, _ := lose4050(t, env.Rand(), 0, false)
	c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
	stays := true
	c.FailOn(func(op faultfs.Op) error {
		if stays && op.Kind == faultfs.KindRemove && op.Path == wal.SegmentPath(path, 1) {
			return syscall.EACCES
		}
		return nil
	})
	checkpoint := func(w *wal.Writer) error {
		t.Helper()
		p0, err := w.BeginCheckpoint()
		if err != nil {
			t.Fatal(err)
		}
		if err := w.MarkCheckpoint(p0, p0); err != nil {
			t.Fatal(err)
		}
		_, err = w.ReclaimSegments()
		return err
	}
	w, err := wal.OpenFSWithOptions(c.WALFS(d.WALFS()), path, tailOpts)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkpoint(w); !errors.Is(err, syscall.EACCES) { // segment 1 is its own here
		t.Fatalf("reclaim = %v, want EACCES", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if w, err = wal.OpenFSWithOptions(c.WALFS(d.WALFS()), path, tailOpts); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	for i := uint64(100); i < 100+recs4050; i++ { // two more rollovers
		if err := add4050(w, i); err != nil {
			t.Fatal(err)
		}
	}
	first := logBytes4054(d)
	if err := checkpoint(w); !errors.Is(err, syscall.EACCES) {
		t.Errorf("reclaim = %v, want the error of the leftover", err)
	}
	if n := logBytes4054(d); n >= first || d.Exists(wal.SegmentPath(path, 3)) {
		t.Errorf("the log holds %d bytes after the checkpoint and %d before: its own segments stay", n, first)
	}
	stays = false
	if err := checkpoint(w); err != nil {
		t.Errorf("reclaim once the leftover can be removed: %v", err)
	}
	if d.Exists(wal.SegmentPath(path, 1)) {
		t.Error("the leftover is still there")
	}
}

// TestSegmentsStayAfterLostControlFile: the directory fsync that should have made a new control
// file durable fails, and a power failure will bring the old one back, whose log begins earlier.
// The next writer reads the new one, yet it keeps the segments that the old one needs until it
// has published a control file of its own.
func TestSegmentsStayAfterLostControlFile(t *testing.T) {
	env := testfw.Begin(t)
	path := tailDir + "/wal"
	for _, checkpoint := range []bool{false, true} { // by the second writer
		d, want, _ := lose4050(t, env.Rand(), 0, false)
		mark := func(w *wal.Writer) error {
			p0, err := w.BeginCheckpoint()
			if err != nil {
				t.Fatal(err)
			}
			return w.MarkCheckpoint(p0, p0)
		}
		w, err := wal.OpenFSWithOptions(d.WALFS(), path, tailOpts)
		if err != nil {
			t.Fatal(err)
		}
		d.ArmDirSyncFaultForPath(tailDir)
		if err := mark(w); err == nil || d.DirSyncFaultCount() != 1 {
			t.Fatalf("the checkpoint did not meet the fault: %v", err)
		}
		_ = w.Close() // the writer has failed
		d.CrashProcess()
		if w, err = wal.OpenFSWithOptions(d.WALFS(), path, tailOpts); err != nil {
			t.Fatal(err)
		}
		if err := add4050(w, 100); err != nil {
			t.Fatal(err)
		}
		want = append(want, 100)
		if checkpoint {
			if err := mark(w); err != nil {
				t.Fatal(err)
			}
			want = want[len(want):]
		}
		if _, err := w.ReclaimSegments(); err != nil {
			t.Fatal(err)
		}
		if checkpoint == d.Exists(wal.SegmentPath(path, 1)) {
			t.Errorf("checkpoint=%t: segment 1 is there: %t", checkpoint, !checkpoint)
		}
		if err := add4050(w, 101); err != nil {
			t.Fatal(err)
		}
		want = append(want, 101)
		d.CrashHost()
		_ = w.Close() // the dead machine
		if got := numbers4050(t, d); len(got) < len(want) || !slices.Equal(got[len(got)-len(want):], want) {
			t.Fatalf("checkpoint=%t: the log holds %v, want %v last", checkpoint, got, want)
		}
	}
}
