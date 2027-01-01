package simdisk

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// This file pins the FAULT half of the Disk directory-fsync model (rmp
// #2537). Until it was written, [Disk.DirSync] ended in an unconditional
// return nil while its sibling [Disk.ParentDirSync] already consulted an arm:
// the two primitives had silently diverged. (The snapshot directory-fsync
// branches audit finding F3 named were retired with the snapshot engine,
// sprint 382 task 3476.)
//
// Every oracle here follows the project's three-gate pattern: an UNCONDITIONAL
// verdict gate, a SEPARATE shape-only non-vacuity gate proving the fault really
// fired (read from [Disk.DirSyncFaultCount], never asserted), and witnesses
// through t.Logf only. Several gates additionally carry a CONTROL arm on a
// second disk, because "the file is gone after the crash" is also what a harness
// that drops everything would report.

// -----------------------------------------------------------------------------
// The primitive
// -----------------------------------------------------------------------------

// TestSimDisk_ArmDirSyncFaultForPath_OneShotSelectiveDisarmable pins the arm's
// contract: path-selective,
// one-shot, and disarmed by an empty path.
func TestSimDisk_ArmDirSyncFaultForPath_OneShotSelectiveDisarmable(t *testing.T) {
	env := testfw.Begin(t)
	d := NewDisk(env.Rand().Uint64(), 0)
	writeFile(t, d, "db/f", []byte("x"))
	writeFile(t, d, "other/f", []byte("x"))

	d.ArmDirSyncFaultForPath("db")

	// Verdict: a non-matching directory is untouched by the arm.
	if err := d.DirSync("other"); err != nil {
		t.Fatalf("non-matching DirSync faulted: %v", err)
	}
	// Verdict: the armed directory faults with ErrFault.
	if err := d.DirSync("db"); !errors.Is(err, ErrFault) {
		t.Fatalf("matching DirSync err=%v, want ErrFault", err)
	}
	// Verdict: ONE-SHOT — the arm cleared itself, so the retry succeeds.
	if err := d.DirSync("db"); err != nil {
		t.Fatalf("DirSync still faulting after the one-shot fire: %v", err)
	}
	// Verdict: an empty path disarms.
	d.ArmDirSyncFaultForPath("db")
	d.ArmDirSyncFaultForPath("")
	if err := d.DirSync("db"); err != nil {
		t.Fatalf("DirSync faulted after ArmDirSyncFaultForPath(\"\") disarmed it: %v", err)
	}

	// Non-vacuity (shape only): exactly ONE fault fired across the five calls
	// above. A DirSync that can never fail satisfies every "did not fault" gate
	// here, so without this count the test would report success for the exact
	// defect it exists to catch.
	if got := d.DirSyncFaultCount(); got != 1 {
		t.Fatalf("DirSyncFaultCount=%d, want exactly 1: the arm never bit (0) or bit more than once (>1)", got)
	}
	t.Logf("witness: 5 directory fsyncs issued, 1 faulted, arm disarmed by both the one-shot fire and the empty path")
}

// TestSimDisk_DirSyncFault_MakesNoDirentDurable is the durability verdict: a
// directory fsync that FAILED must leave every dirent in that directory
// non-durable, so a host crash drops the file. POSIX states that on fsync
// failure "outstanding I/O operations are not guaranteed to have been
// completed"; the harness must therefore assume nothing reached the platter.
func TestSimDisk_DirSyncFault_MakesNoDirentDurable(t *testing.T) {
	env := testfw.Begin(t)
	d := NewDisk(env.Rand().Uint64(), 0)
	d.SetOutcome(OutcomeNamesSurvive, false)
	writeFile(t, d, "db/f", []byte("hello"))
	// One non-matching directory fsync first, so the fire count below can tell
	// "one fsync faulted" from "one fsync was issued".
	if err := d.DirSync("other"); err != nil {
		t.Fatalf("unarmed DirSync of another directory: %v", err)
	}
	d.ArmDirSyncFaultForPath("db")

	if err := d.DirSync("db"); !errors.Is(err, ErrFault) {
		t.Fatalf("armed DirSync err=%v, want ErrFault", err)
	}
	d.CrashHost()

	// Verdict: the name never became durable, so the crash took it.
	if d.Exists("db/f") {
		t.Fatal("a file whose only directory fsync FAILED survived a host crash: the failed fsync durabilised the dirent anyway")
	}
	// Non-vacuity (shape only): the fault fired.
	if got := d.DirSyncFaultCount(); got != 1 {
		t.Fatalf("DirSyncFaultCount=%d, want 1: the verdict above passed without the fault ever firing", got)
	}

	// Control, on a second disk: the SAME sequence with a SUCCESSFUL DirSync
	// keeps the file. Without it, a harness that dropped every file on every
	// crash would pass the verdict gate.
	c := NewDisk(env.Rand().Uint64(), 0)
	c.SetOutcome(OutcomeNamesSurvive, false)
	writeFile(t, c, "db/f", []byte("hello"))
	if err := c.DirSync("db"); err != nil {
		t.Fatalf("control DirSync: %v", err)
	}
	c.CrashHost()
	if !c.Exists("db/f") {
		t.Fatal("control: a SUCCESSFUL directory fsync did not make the dirent durable, so the verdict gate above proves nothing")
	}
	t.Logf("witness: failed fsync -> file dropped by the crash; successful fsync -> file survived")
}

// TestSimDisk_DirSyncFault_LeavesRenameUndoPending pins the composition with the
// rename undo log (rmp #2514): pruning the log is the act of declaring a rename
// durable, so a directory fsync that FAILED must not prune it. Were it pruned, a
// later crash would be obliged to KEEP a publish rename whose staging tree was
// never made durable — the precise state the snapshot writer's staging-fsync
// branch exists to prevent.
func TestSimDisk_DirSyncFault_LeavesRenameUndoPending(t *testing.T) {
	env := testfw.Begin(t)
	d := NewDisk(env.Rand().Uint64(), 0)
	writeFile(t, d, "db/snapshot.tmp/manifest.json", []byte("m"))
	if err := d.DirSync("db/snapshot.tmp"); err != nil {
		t.Fatalf("staging DirSync: %v", err)
	}
	if err := d.Rename("db/snapshot.tmp", "db/snapshot"); err != nil {
		t.Fatalf("publish rename: %v", err)
	}
	if got := d.PendingRenameCount(); got != 1 {
		t.Fatalf("PendingRenameCount=%d after the publish rename, want 1 (precondition)", got)
	}

	d.ArmDirSyncFaultForPath("db")
	if err := d.ParentDirSync("db/snapshot"); !errors.Is(err, ErrFault) {
		t.Fatalf("armed parent fsync err=%v, want ErrFault", err)
	}

	// Verdict: the undo record survives a FAILED fsync.
	if got := d.PendingRenameCount(); got != 1 {
		t.Fatalf("PendingRenameCount=%d after a FAILED parent fsync, want 1: the failed fsync pruned the undo log, so a crash can no longer roll the publish back", got)
	}
	// Non-vacuity (shape only): the fault fired.
	if got := d.DirSyncFaultCount(); got != 1 {
		t.Fatalf("DirSyncFaultCount=%d, want 1: the verdict above passed without the fault ever firing", got)
	}
	// Control: the SUCCESS path really does prune, so "still 1" is a decision the
	// failed fsync took and not simply what the log always holds.
	if err := d.ParentDirSync("db/snapshot"); err != nil {
		t.Fatalf("control parent fsync: %v", err)
	}
	if got := d.PendingRenameCount(); got != 0 {
		t.Fatalf("control: a SUCCESSFUL parent fsync left PendingRenameCount=%d, want 0 — the pruning this gate measures never happens, so the verdict proves nothing", got)
	}
	t.Logf("witness: failed parent fsync kept 1 pending rename; the successful retry pruned it to 0")
}

// TestSimDisk_DirSyncFault_DurableDataUnreachableWithoutName pins the
// composition with the per-file durable shadow (rmp #2535). A directory fsync
// never advances a file's durable watermark — on either path, because fsync(2)
// on a directory hardens metadata and not contents — so a failed one leaves a
// component holding durable DATA under a name that is not durable. The host
// crash then deletes it outright, which is what makes the staging-fsync gate
// meaningful: blocks on the platter no directory entry points at are lost.
func TestSimDisk_DirSyncFault_DurableDataUnreachableWithoutName(t *testing.T) {
	env := testfw.Begin(t)
	d := NewDisk(env.Rand().Uint64(), 0)
	d.SetOutcome(OutcomeNamesSurvive, false)
	writeFile(t, d, "db/f", []byte("payload")) // Write + Sync: the DATA is durable.

	before, ok := d.DurableSize("db/f")
	if !ok || before != int64(len("payload")) {
		t.Fatalf("DurableSize before = (%d, %v), want (%d, true) (precondition)", before, ok, len("payload"))
	}

	// One non-matching directory fsync first, so the fire count below can tell
	// "one fsync faulted" from "one fsync was issued".
	if err := d.DirSync("other"); err != nil {
		t.Fatalf("unarmed DirSync of another directory: %v", err)
	}
	d.ArmDirSyncFaultForPath("db")
	if err := d.DirSync("db"); !errors.Is(err, ErrFault) {
		t.Fatalf("armed DirSync err=%v, want ErrFault", err)
	}

	// Verdict 1: the failed directory fsync moved no file's durable watermark.
	after, ok := d.DurableSize("db/f")
	if !ok || after != before {
		t.Fatalf("DurableSize after the failed dir fsync = (%d, %v), want (%d, true): a directory fsync must not touch file data durability", after, ok, before)
	}
	// Verdict 2: durable data under a non-durable name is unreachable after a
	// host crash.
	d.CrashHost()
	if d.Exists("db/f") {
		t.Fatal("a file with durable data but a never-durable name survived a host crash")
	}
	// Non-vacuity (shape only): the fault fired.
	if got := d.DirSyncFaultCount(); got != 1 {
		t.Fatalf("DirSyncFaultCount=%d, want 1: the verdicts above passed without the fault ever firing", got)
	}
	t.Logf("witness: durable bytes before=%d after=%d, name never durable, file dropped by the crash", before, after)
}

// TestSimDisk_DirSyncFault_SharedByBothEntryPoints is the anti-drift gate. The
// two entry points are ONE primitive behind one body, so a directory-keyed arm
// also fires for a ParentDirSync of a child of that directory (that call IS an
// fsync of the directory), both feed the SAME fire count, and the child-keyed
// arm keeps its exact key so a scenario can still target one specific fsync
// among several of the same parent directory.
func TestSimDisk_DirSyncFault_SharedByBothEntryPoints(t *testing.T) {
	env := testfw.Begin(t)
	// (a) The directory-keyed arm reaches the ParentDirSync entry point.
	d := NewDisk(env.Rand().Uint64(), 0)
	writeFile(t, d, "db/wal", []byte("w"))
	d.ArmDirSyncFaultForPath("db")
	if err := d.ParentDirSync("db/wal"); !errors.Is(err, ErrFault) {
		t.Fatalf("ParentDirSync under a DIRECTORY-keyed arm err=%v, want ErrFault: the two entry points no longer share one body", err)
	}
	if got := d.DirSyncFaultCount(); got != 1 {
		t.Fatalf("DirSyncFaultCount=%d after the directory-keyed arm fired through ParentDirSync, want 1", got)
	}

	// (b) The child-keyed arm keeps its exact key: neither a plain DirSync of the
	// parent nor a ParentDirSync of a DIFFERENT child consumes it.
	e := NewDisk(env.Rand().Uint64(), 0)
	writeFile(t, e, "db/wal", []byte("w"))
	writeFile(t, e, "db/snapshot", []byte("s"))
	e.ArmParentDirSyncFaultForPath("db/wal")
	if err := e.DirSync("db"); err != nil {
		t.Fatalf("a plain DirSync consumed the CHILD-keyed arm: %v", err)
	}
	if err := e.ParentDirSync("db/snapshot"); err != nil {
		t.Fatalf("a ParentDirSync of a different child consumed the CHILD-keyed arm: %v", err)
	}
	if err := e.ParentDirSync("db/wal"); !errors.Is(err, ErrFault) {
		t.Fatalf("the child-keyed arm did not fire on its own path: err=%v, want ErrFault", err)
	}
	// Non-vacuity (shape only): both entry points feed ONE counter.
	if got := e.DirSyncFaultCount(); got != 1 {
		t.Fatalf("DirSyncFaultCount=%d on the child-keyed disk, want exactly 1", got)
	}
	t.Logf("witness: directory-keyed arm fired through ParentDirSync; child-keyed arm survived 2 non-matching directory fsyncs and fired on its own")
}
