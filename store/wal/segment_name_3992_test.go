package wal_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// append3992 logs record n, of 200 KiB, and makes it durable.
func append3992(w *wal.Writer, n uint64) error {
	lsn, err := w.AppendRecordFPIWith(nil, func(int64) ([]byte, error) {
		return binary.LittleEndian.AppendUint64(bytes.Repeat([]byte{byte(n)}, 200<<10), n), nil
	})
	if err != nil {
		return err
	}
	return w.SyncGroup(lsn)
}

// records3992 returns the numbers of the records in the log.
func records3992(t *testing.T, d *simdisk.Disk, path string) (got []uint64) {
	t.Helper()
	log, err := wal.OpenLogFSWithOptions(d.LogFS(), path, wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	for f := range log.Frames() {
		got = append(got, binary.LittleEndian.Uint64(f.Payload[len(f.Payload)-8:]))
	}
	if err := log.TailError(); err != nil && !errors.Is(err, wal.ErrTornFrame) {
		t.Fatal(err)
	}
	return got
}

// TestSegmentNameDurableAfterKill kills the process at every change of a log that
// moves through its segments, the creation of the log included. The next writer uses
// the segments it finds and syncs a record into them; then the power fails. The record
// must stay: a segment whose name no fsync covered took it away (rmp #3992).
func TestSegmentNameDurableAfterKill(t *testing.T) {
	env := testfw.Begin(t)
	opts := wal.Options{FrameVersion: wal.PagedVersion, SegmentSize: wal.MinSegmentSize, BufferBytes: wal.MinBufferBytes, StoreID: 7}
	died := errors.New("the process died")
	for n, end := 1, false; !end; n++ {
		d := simdisk.NewDisk(env.Rand().Uint64(), 0)
		dir := filepath.Join(string(filepath.Separator)+"sim", "store")
		if err := errors.Join(d.MkdirAll(dir, 0), d.DirSync(filepath.Dir(dir)), d.DirSync(filepath.Dir(filepath.Dir(dir)))); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "wal")
		c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
		changes, at := 0, ""
		c.FailOnSerial(func(op faultfs.Op) error {
			switch op.Kind {
			case faultfs.KindOpen, faultfs.KindRead, faultfs.KindStat, faultfs.KindSeek, faultfs.KindClose:
				return nil
			}
			changes++
			if changes == n {
				d.CrashProcess()
				at = op.String()
			}
			if changes >= n {
				return died
			}
			return nil
		})
		var synced []uint64
		if w, err := wal.OpenFSWithOptions(c.WALFS(d.WALFS()), path, opts); err == nil {
			for i := uint64(1); i <= 14; i++ { // two rollovers
				if append3992(w, i) != nil {
					break
				}
				synced = append(synced, i)
			}
			end = len(synced) == 14
			_ = w.Close() // the dead process
		}
		w, err := wal.OpenFSWithOptions(d.WALFS(), path, opts)
		if err != nil {
			t.Fatalf("open after a death at %s: %v", at, err)
		}
		if err := append3992(w, 100); err != nil {
			t.Fatalf("append after a death at %s: %v", at, err)
		}
		d.CrashHost()
		_ = w.Close() // the dead process
		got := records3992(t, d, path)
		if len(got) == 0 || got[len(got)-1] != 100 {
			t.Fatalf("after a death at %s the log holds %v, want it to end with the synced record 100", at, got)
		}
		for i, want := range synced {
			if i >= len(got) || got[i] != want {
				t.Fatalf("after a death at %s the log holds %v, want the synced records %v first", at, got, synced)
			}
		}
	}
}
