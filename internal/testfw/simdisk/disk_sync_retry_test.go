package simdisk

// disk_sync_retry_test.go — a failed fsync loses its pages, and a retry is a lie
// (rmp #2540, audit finding F6).
//
// Sync used to inject a one-shot fault and touch no data on either path, so a
// failed fsync left the bytes intact and a retry simply succeeded. Real systems
// do not behave that way: a failed write-back marks the affected pages CLEAN and
// reports the error to exactly one caller, so a retried fsync returns success
// over data that is already gone.
//
// There is no live defect this protects against. No current caller retries — the
// WAL poisons fail-stop, and RocksDB's equivalent is structural. What the model
// could not express was the consequence of INTRODUCING a retry, and that is what
// these tests make expressible.
//
// Sources, per the audit's insistence that no man page actually warns against
// retrying fsync: Rebello et al., "Can Applications Recover from fsync
// Failures?" (USENIX ATC 2020), and PostgreSQL's response to fsyncgate, which
// was to PANIC rather than retry.

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// syncRetryFixture writes payload, then fsyncs with the given attempt count,
// arming the FIRST fsync on the disk to fail. It returns the errors each attempt
// produced.
func syncRetryFixture(t *testing.T, d *Disk, payload []byte, attempts int) []error {
	t.Helper()
	h, err := d.OpenFile("/data", os.O_CREATE|os.O_RDWR|os.O_APPEND)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	defer func() { _ = h.Close() }()

	d.ArmSyncFaultAt(1)
	if _, err := h.Write(payload); err != nil {
		t.Fatalf("Write: %v", err)
	}
	out := make([]error, 0, attempts)
	for i := 0; i < attempts; i++ {
		out = append(out, h.Sync())
	}
	return out
}

// TestSyncRetryAfterFailureLosesData is the acceptance criterion: the retry
// SUCCEEDS and the data is gone anyway.
func TestSyncRetryAfterFailureLosesData(t *testing.T) {
	env := testfw.Begin(t)
	d := NewDisk(env.Rand().Uint64(), 0)
	payload := []byte("committed-and-acknowledged")

	errs := syncRetryFixture(t, d, payload, 2)

	if !errors.Is(errs[0], ErrFault) {
		t.Fatalf("the first fsync returned %v, want ErrFault; the fault arm did not fire and "+
			"this test is not driving the branch it exists for", errs[0])
	}
	if errs[1] != nil {
		t.Fatalf("the retried fsync returned %v, want SUCCESS. The whole hazard is that a retry "+
			"looks like it worked", errs[1])
	}

	// The retry reported success, so a caller that trusted it would have
	// acknowledged the write. The crash shows what that acknowledgement was worth.
	d.CrashHost()

	got, err := d.ReadFile("/data")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadFile: %v", err)
	}
	if bytes.Contains(got, payload) {
		t.Errorf("the data survived a crash after a FAILED fsync whose retry returned success. " +
			"A failed write-back marks the pages clean and drops them, so the retry granted " +
			"nothing; if this passes, a retry-before-poison optimisation would look safe under " +
			"simulation and lose data in production (#2540)")
	}
}

// TestSyncSucceedsAndKeepsDataWithoutAFault is the CONTROL. Without it, the test
// above is satisfied by a disk on which no fsync ever grants durability.
func TestSyncSucceedsAndKeepsDataWithoutAFault(t *testing.T) {
	env := testfw.Begin(t)
	d := NewDisk(env.Rand().Uint64(), 0)
	payload := []byte("committed-and-acknowledged")

	h, err := d.OpenFile("/data", os.O_CREATE|os.O_RDWR|os.O_APPEND)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if _, err := h.Write(payload); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := h.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	_ = h.Close()
	d.CrashHost()

	got, err := d.ReadFile("/data")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("an UNFAULTED fsync did not make the data durable: got %q, want %q. Without "+
			"this control, TestSyncRetryAfterFailureLosesData would pass on a disk where fsync "+
			"never grants anything", got, payload)
	}
}

// TestLostPagesStayLostUntilWrittenAgain: after a failed fsync the pages written later become
// durable, the lost ones do not however often the file is synced, and a lost page that is
// written again does.
func TestLostPagesStayLostUntilWrittenAgain(t *testing.T) {
	testfw.Begin(t)
	page := func(b byte) []byte { return bytes.Repeat([]byte{b}, osPageSize) }
	for _, tc := range []struct {
		name             string
		rewrite, evict   bool
		want1            byte // the first page after a power failure
		wantLiveAfterEvt byte
	}{
		{"kept in the cache", false, false, 0, 'l'},
		{"evicted", false, true, 0, 0},
		{"written again", true, false, 'l', 'l'},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			d := NewDisk(env.Rand().Uint64(), 0)
			h, err := d.OpenFile("/data", os.O_CREATE|os.O_RDWR)
			if err != nil {
				t.Fatal(err)
			}
			write := func(b []byte, off int64) {
				t.Helper()
				if _, err := h.Seek(off, io.SeekStart); err != nil {
					t.Fatal(err)
				}
				if _, err := h.Write(b); err != nil {
					t.Fatal(err)
				}
			}
			d.ArmSyncFaultForPath("/data")
			write(page('l'), 0)
			if err := h.Sync(); !errors.Is(err, ErrFault) {
				t.Fatalf("first Sync = %v, want ErrFault", err)
			}
			if n := d.LostPages(); n != 1 {
				t.Fatalf("%d lost pages, want 1", n)
			}
			if tc.evict {
				if n := d.EvictLost(func(string, int64) bool { return true }); n != 1 {
					t.Fatalf("%d pages evicted, want 1", n)
				}
			}
			if live, _ := d.ReadFile("/data"); live[0] != tc.wantLiveAfterEvt {
				t.Fatalf("the page reads %q, want %q", live[0], tc.wantLiveAfterEvt)
			}
			if tc.rewrite {
				write([]byte("l"), 7) // one byte makes the whole page dirty
			}
			for i := range 3 {
				write(page('a'), int64(i+1)*osPageSize)
				if err := h.Sync(); err != nil {
					t.Fatalf("later Sync %d = %v, want success", i, err)
				}
			}
			_ = h.Close()
			d.CrashHost()
			want := append(page(tc.want1), page('a')...)
			want = append(want, append(page('a'), page('a')...)...)
			if got, err := d.ReadFile("/data"); err != nil || !bytes.Equal(got, want) {
				t.Errorf("after the crash: %v, %d bytes, first %q, want %d bytes, first %q", err, len(got), got[:1], len(want), tc.want1)
			}
		})
	}
}

// TestDirSyncFaultLosesNames: under [Disk.SetDirSyncFaultLoses] a rename, a creation and a
// removal whose directory fsync failed are undone by a power failure although a later fsync of
// the directory succeeded; a name made anew since then stays.
func TestDirSyncFaultLosesNames(t *testing.T) {
	env := testfw.Begin(t)
	for _, again := range []bool{false, true} {
		d := NewDisk(env.Rand().Uint64(), 0)
		d.SetDirSyncFaultLoses(true)
		writeFile(t, d, "db/ctl", []byte("1"))
		writeFile(t, d, "db/gone", []byte("g"))
		if err := d.DirSync("db"); err != nil {
			t.Fatal(err)
		}
		publish := func(v string) {
			writeFile(t, d, "db/tmp", []byte(v))
			if err := d.Rename("db/tmp", "db/ctl"); err != nil {
				t.Fatal(err)
			}
		}
		publish("2")
		writeFile(t, d, "db/new", []byte("n"))
		if err := d.Remove("db/gone"); err != nil {
			t.Fatal(err)
		}
		d.ArmDirSyncFaultForPath("db")
		if err := d.DirSync("db"); !errors.Is(err, ErrFault) {
			t.Fatalf("DirSync = %v, want ErrFault", err)
		}
		if again {
			publish("3")
		}
		if err := d.DirSync("db"); err != nil {
			t.Fatal(err)
		}
		d.CrashProcess()
		if d.Exists("db/gone") || !d.Exists("db/new") {
			t.Error("a process kill undid a change of a name")
		}
		d.CrashHost()
		want := "1"
		if again {
			want = "3"
		}
		if got, err := d.ReadFile("db/ctl"); string(got) != want || err != nil {
			t.Errorf("again=%t: ctl = %q, %v, want %q", again, got, err, want)
		}
		if !d.Exists("db/gone") || d.Exists("db/new") {
			t.Errorf("again=%t: gone is back: %t, new is there: %t, want true, false", again, d.Exists("db/gone"), d.Exists("db/new"))
		}
	}
}

// TestRetryBeforePoisonOptimisationIsCaught is acceptance criterion 2. It writes
// the optimisation the audit warned about — retry the fsync once, and treat
// success as success — and requires the simulator to catch it.
//
// This is the whole point of the finding. Before #2540 the retry genuinely
// worked in simulation, so this writer would have passed every durability
// assertion in the suite while losing data on a real kernel.
func TestRetryBeforePoisonOptimisationIsCaught(t *testing.T) {
	env := testfw.Begin(t)
	// syncWithOneRetry is the tempting optimisation: an fsync failure is often
	// transient, so try once more before giving up and poisoning the writer.
	syncWithOneRetry := func(h *FileHandle) error {
		if err := h.Sync(); err != nil {
			return h.Sync() // "it was probably transient"
		}
		return nil
	}

	d := NewDisk(env.Rand().Uint64(), 0)
	h, err := d.OpenFile("/wal", os.O_CREATE|os.O_RDWR|os.O_APPEND)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	payload := []byte("txn-1")
	d.ArmSyncFaultAt(1)
	if _, err := h.Write(payload); err != nil {
		t.Fatalf("Write: %v", err)
	}

	// The optimisation reports success, so this commit is ACKNOWLEDGED.
	if err := syncWithOneRetry(h); err != nil {
		t.Fatalf("the retry-before-poison writer reported %v; for this test to mean anything it "+
			"must believe the commit succeeded", err)
	}
	_ = h.Close()
	d.CrashHost()

	got, _ := d.ReadFile("/wal")
	if bytes.Contains(got, payload) {
		t.Fatalf("the acknowledged commit survived, so the simulator did NOT catch a " +
			"retry-before-poison writer. That writer is a data-loss bug on a real kernel and the " +
			"model exists to make it fail here first (#2540)")
	}
	t.Logf("the retry-before-poison writer acknowledged a commit that the crash lost — caught, " +
		"which is what this model is for")
}
