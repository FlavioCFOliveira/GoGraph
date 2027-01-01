package paged_test

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// beginsWithChange4252 returns the end of the log of dir, and how many transactions begin at or after from
// with an undo record, without a TX_BEGIN record. A build that does not know the feature flag cannot read those.
func beginsWithChange4252(t *testing.T, d *simdisk.Disk, dir string, from uint64) (end uint64, n int) {
	t.Helper()
	lg, err := wal.OpenLogFSCtx(t.Context(), d.LogFS(), filepath.Join(dir, paged.WALFileName), wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lg.Close() }() // it only read
	known := map[uint64]bool{}
	for f := range lg.Frames() {
		rv, err := wal.DecodeRecord(f.Payload)
		if err != nil {
			t.Fatal(err)
		}
		end = f.Pos + 1
		if rv.TxID() < mvcc.TxIDBase {
			continue
		}
		switch rv.Type() {
		case wal.RecTxBegin:
			known[rv.TxID()] = true
		case wal.RecWrite, wal.RecSys:
			if !known[rv.TxID()] && f.Pos >= from {
				n++
			}
			known[rv.TxID()] = true
		}
	}
	return end, n
}

// unflag4252 takes the feature flags out of the control file of the store in dir, as an earlier build wrote it. Without
// keepTime the file looks like that of a copy.
func unflag4252(t *testing.T, d *simdisk.Disk, dir string, keepTime bool) {
	t.Helper()
	path := wal.ControlPath(filepath.Join(dir, paged.WALFileName))
	was, _, err := d.WALFS().Identity(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := d.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	clear(b[32:40])
	binary.LittleEndian.PutUint32(b[252:], crc32.Checksum(b[:252], crc32.MakeTable(crc32.Castagnoli)))
	f, err := d.OpenFile(path, os.O_RDWR)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(b); err != nil {
		t.Fatal(err)
	}
	if keepTime {
		if err := d.SetModTime(path, time.Unix(was.ModSec, int64(was.ModNsec))); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil { // the time is durable with the content
		t.Fatal(err)
	}
}

// TestFlagIsDurableBeforeANewRecord: the first open of a store of an earlier build, closed or crashed with an unfinished
// transaction, or copied, and its first commits, with a power failure before each change of the disk. Whenever
// the log holds a transaction that begins with its first change, the control file refuses the store to a build that
// would take that for damage.
func TestFlagIsDurableBeforeANewRecord(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, how := range []string{"closed", "crashed", "copied"} {
		t.Run(how, func(t *testing.T) {
			ctx, dir := t.Context(), "/sim/s"
			unflagged, begun, runs := 0, 0, 0
			for n := int64(1); ; n += 1 + r.Int64N(5) {
				d := simdisk.NewDisk(r.Uint64(), 0)
				simRoot(t, d, dir)
				o, err := store.OpenPagedCtx(ctx, dir, intStoreOptions(), initOptions(d))
				if err != nil {
					t.Fatal(err)
				}
				commitKeyed(t, o.Paged(), 1)
				if how != "closed" {
					loser, err := o.Paged().Begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					if _, _, err := loser.CreateKeyedNode(ctx, 2, []string{"L"}, nil); err != nil {
						t.Fatal(err)
					}
					commitKeyed(t, o.Paged(), 3) // the log is durable to its end
					d.CrashHost()
					_ = loser.Rollback(ctx) // of the dead process
					bury3992(o)
				} else if err := o.CloseCtx(ctx); err != nil {
					t.Fatal(err)
				}
				unflag4252(t, d, dir, how != "copied")
				from, _ := beginsWithChange4252(t, d, dir, 0)

				l := newLife3992(env.Fork(), n, d.CrashHost)
				o, err = l.open(ctx, d, dir)
				for k := 10; err == nil && k < 13; k++ {
					err = o.Paged().Update(ctx, func(tx *paged.Tx[int, int64]) error {
						_, _, err := tx.CreateKeyedNode(ctx, k, []string{"L"}, nil)
						return err
					})
				}
				died := l.dead.Load()
				if !died {
					if err != nil {
						t.Fatal(err)
					}
					l.dead.Store(true) // the sweep has passed the last change
					d.CrashHost()
				}
				if o != nil {
					if out := o.PagedRecovery(); out != nil && (out.CopyCheck != "") != (how == "copied") {
						t.Fatalf("the open takes the store for a copy by %q", out.CopyCheck)
					}
					bury3992(o)
				}
				b, err := d.DurableImage(wal.ControlPath(filepath.Join(dir, paged.WALFileName)))
				if err != nil {
					t.Fatal(err)
				}
				flagged := b[32]&1 != 0
				_, news := beginsWithChange4252(t, d, dir, from)
				if news > 0 && !flagged {
					t.Fatalf("power failure before change %d (%s): the log holds %d transactions of the new form and the control file has no flag", n, l, news)
				}
				runs++
				if !flagged {
					unflagged++
				}
				if news > 0 {
					begun++
				}
				if !died {
					break
				}
			}
			if unflagged == 0 || begun == 0 {
				t.Errorf("%d failures, %d before the flag and %d after a new record: the test proves nothing", runs, unflagged, begun)
			}
			t.Logf("%d failures, %d before the flag, %d after a new record", runs, unflagged, begun)
		})
	}
}
