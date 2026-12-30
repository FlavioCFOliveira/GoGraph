package simdisk

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	pathpkg "path"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// sectorSize is the granularity of the fault bitmap. Each 512-byte sector can
// be independently marked faulted; a write into a faulted sector is corrupted
// deterministically.
const sectorSize = 512

// ErrFault is the sentinel returned by a simulated file operation that the
// seed-driven fault injector chose to fail. Callers match it with
// [errors.Is]. It models a durability fault: data the caller believed it was
// flushing did not reach stable storage.
var ErrFault = errors.New("simdisk: injected disk fault")

// Disk is an in-memory filesystem with a POSIX crash model and seed-driven
// fault injection. Files live entirely in memory; each file carries a live
// image (what the process reads) and a durable image (what survives a power
// loss), the changes of names that are not durable are kept apart (names.go),
// and a per-sector fault bitmap plus a per-Sync fault probability
// reproduce torn writes and failed flushes. The package documentation lists the
// guarantees and the fidelity limits of the model.
//
// # Concurrency contract
//
// Disk is safe for concurrent use: every operation, every [FileHandle] method
// and every adapter serialises on the disk's internal mutex, and crashes
// exclude the incarnation-bound adapters through a second lock. The fault
// sequence is a pure function of the seed and of the ORDER of the operations
// that draw from it (writes, Syncs and host crashes); when several goroutines
// drive the disk, that order — and therefore which operation a fault hits — is
// decided by the scheduler. The arm methods are deterministic regardless of
// interleaving, because they draw nothing from the seed.
type Disk struct {
	files map[string]*simFile
	ticks uint64 // drives the times and numbers of files (identity.go)
	seed  *source
	// dirs holds every directory by its path. A directory exists once MkdirAll or a rename made
	// it, or once a file was made in it; one of the last kind is durable at once (names.go).
	dirs map[string]*directory
	// dirSyncFault / parentDirSyncFault are the two ONE-SHOT arms of the SAME
	// primitive — a directory fsync that fails — and they differ only in the KEY
	// each is matched against. dirSyncFault is keyed on the directory being
	// fsync'd ([Disk.DirSync]); parentDirSyncFault is keyed on the CHILD path
	// whose parent is being fsync'd ([Disk.ParentDirSync]). Both are consulted
	// by the one shared body, [Disk.dirSyncLocked], which is what stops them
	// from drifting apart: DirSync used to have no arm at all and ended in an
	// unconditional return nil, leaving four snapshot directory-fsync error
	// branches unreachable (rmp #2537).
	//
	// The two keys are deliberately NOT unified. ParentDirSync is keyed on the
	// exact childPath because a full-stack checkpoint issues a variable number of
	// parent fsyncs of the SAME directory ("db/snapshot" then "db/wal", both
	// children of "db"), so a directory-keyed arm would fire on whichever came
	// first rather than on the one the scenario means. Arming the directory key
	// is nonetheless the stronger statement — "every fsync of this directory
	// fails" — and it therefore also fires for a ParentDirSync whose parent is
	// that directory, because that call IS an fsync of it.
	dirSyncFault dirSyncArm
	// dirFaultLoses is [Disk.SetDirSyncFaultLoses].
	dirFaultLoses bool
	// syncFaultPath is the arm of [Disk.ArmSyncFaultForPath].
	syncFaultPath      string
	parentDirSyncFault dirSyncArm
	// dirSyncFaults counts how many times a directory-fsync fault actually FIRED,
	// through EITHER entry point — they are one primitive, so they share one
	// reachability observable ([Disk.DirSyncFaultCount]). An arm whose key
	// never matched is a silent no-op, and a scenario that depends on one firing
	// must be able to tell "the fault fired" from "the arm was ignored" rather
	// than diagnosing the resulting durable image as an engine defect. Mutated
	// only under d.mu.
	dirSyncFaults int64
	// capacityBytes, when > 0, bounds the total number of bytes the in-memory
	// filesystem may hold across all files. It models a finite disk so the DST
	// can drive the engine through a disk-full (ENOSPC) condition. Zero (the
	// default) means unbounded, so every pre-existing caller is byte-for-byte
	// unaffected. The budget check is a PURE function of the current byte total
	// and the requested growth — it draws NOTHING from the seed — so turning a
	// capacity on never perturbs the reproducible torn-write/Sync fault stream.
	capacityBytes int64
	// syncCount counts every [FileHandle.Sync] call across all handles of
	// this disk. It is the ordinal a deterministic Sync-fault is armed against
	// ([Disk.ArmSyncFaultAt]) and is exposed via [Disk.SyncCount] so a
	// concurrent scenario can gate an action (e.g. a teardown) on durable
	// progress rather than on wall-clock time. It is mutated only under d.mu.
	syncCount   int64
	syncFaultAt int64
	// tornAppendArmed / tornAppendAt / tornAppendKeep implement a ONE-SHOT torn
	// append: the tornAppendAt-th GROWING write on this disk is marked so that
	// the next crash leaves only its first tornAppendKeep bytes intact, with the
	// remainder garbled. appendCount counts growing writes since the arm was set.
	tornAppendArmed bool
	tornAppendAt    int64
	tornAppendKeep  int64
	appendCount     int64
	faultRate       float64
	mu              sync.Mutex
	// syncFaultArmed / syncFaultAt implement a ONE-SHOT deterministic Sync
	// fault: when armed, the syncFaultAt-th Sync call returns [ErrFault]
	// exactly once (then disarms). Unlike the probabilistic faultRate path it
	// draws NOTHING from the seed — the trigger is a pure function of the Sync
	// ordinal — so arming it never perturbs the reproducible torn-write/Sync
	// fault stream, exactly like [Disk.SetCapacity]. It models a fsync failure
	// on a CHOSEN commit (the WAL writer then poisons and discards the un-synced
	// suffix, store/wal/writer.go poison), which is the mid-flight durability
	// fault the durable-commit crash scenario needs. WHICH commit ends up being
	// the syncFaultAt-th is non-deterministic under concurrency (interleaving),
	// but that a fault fires at that ordinal is deterministic (the hybrid model).
	syncFaultArmed bool
	// enospcOnSync selects WHERE the out-of-space condition surfaces:
	//
	//   - false (eager mode, the default): a Write / Truncate / TruncatePath
	//     that would grow the total past capacityBytes returns an ENOSPC
	//     [os.PathError] and grows nothing — modelling allocate-on-write.
	//   - true (delayed-allocation mode): growth is buffered in memory and
	//     succeeds, but Sync returns ENOSPC whenever the total exceeds
	//     capacityBytes — modelling the common case where a full disk only
	//     surfaces at fsync. This is the harder path for the WAL commit contract.
	//
	// It has no effect when capacityBytes is 0.
	enospcOnSync bool
	// renameFaultPath / renameWritebackPath are the DESTINATION paths the two
	// one-shot Rename arms below are keyed on. Both are keyed on the destination
	// rather than a call ordinal for the same reason
	// [Disk.ArmParentDirSyncFaultForPath] is: one snapshot publish issues a
	// variable number of renames (every component writes through a sibling .tmp
	// and renames it into place) before the two renames of the publish protocol
	// itself, so an ordinal would be fragile against that count whereas the
	// destinations ("<dir>/snapshot", "<dir>/snapshot.bak") are stable.
	renameFaultPath     string
	renameWritebackPath string
	// renameFaults / renameWritebacks count how many times each armed Rename arm
	// actually FIRED. They are the reachability observable: an arm whose path
	// never matched is a silent no-op, and a scenario that depends on one firing
	// must be able to tell "the primitive fired" from "the primitive was ignored"
	// rather than diagnosing the resulting durable image as an engine defect.
	// Mutated only under d.mu.
	renameFaults     int64
	renameWritebacks int64
	// renameFaultArmed / renameFaultPath implement a ONE-SHOT deterministic fault
	// on [Disk.Rename]: when armed, the next Rename onto renameFaultPath
	// returns [ErrFault] and moves NOTHING, then disarms. See
	// [Disk.ArmRenameFaultForPath].
	renameFaultArmed bool
	// renameWritebackArmed / renameWritebackPath implement a ONE-SHOT selection
	// of the OTHER branch of the crash-window non-determinism a rename has: see
	// [Disk.ArmRenameWritebackForPath].
	renameWritebackArmed bool
	// names holds the changes of names that are not durable yet, oldest first (names.go).
	names []*nameOp
	// roots are the directories "." and "/".
	roots map[string]*directory
	// lostRenames are the renames that a failed fsync dropped (names.go).
	lostRenames []*nameOp
	// outcomes are the things a power failure may leave (outcomes.go).
	outcomes outcomeSet
	// freed holds blocks of removed files, for [OutcomeStaleBlocks].
	freed [][]byte
	// direntSeed draws which changes of names a host crash keeps. It is derived from the seed of
	// the disk and separate from d.seed, so it does not move the stream of faults.
	direntSeed *source
	// renameRollbackPath / renameRevokePath are the DESTINATION paths of the two
	// crash-outcome arms that pin a rename's crash outcome instead of letting
	// the seed choose it; renameRollbacks / renameRevokes are their fire counts,
	// the same reachability observable the other arms expose. See
	// [Disk.ArmRenameRollbackForPath] and
	// [Disk.ArmRenameRevokeBothForPath].
	renameRollbackPath  string
	renameRevokePath    string
	renameRollbacks     int64
	renameRevokes       int64
	renameRollbackArmed bool
	renameRevokeArmed   bool
	// removeWritebackPath / removeRollbackPath are the paths the two one-shot
	// unlink arms are keyed on, and removeWritebacks / removeRollbacks are their
	// fire counts — the same reachability observable every other arm here
	// exposes. They pin the two outcomes a crash immediately after unlink(2) can
	// produce, exactly as [Disk.ArmRenameWritebackForPath] and
	// [Disk.ArmRenameRollbackForPath] pin a rename's two. There is
	// deliberately no third, impossible-outcome arm: unlike a rename, BOTH of an
	// unlink's outcomes are legal, so there is no illegal one to reproduce.
	removeWritebackPath  string
	removeRollbackPath   string
	removeWritebacks     int64
	removeRollbacks      int64
	removeWritebackArmed bool
	removeRollbackArmed  bool
	// removeHits counts the removals that actually unlinked at least one existing
	// name, in total and per path. It answers a question no other observable can:
	// whether a TOLERANT cleanup — recovery's best-effort RemoveAll of a stale
	// staging directory, the publish path's RemoveAll of a stale backup — really
	// found something to clean, or ran as a no-op. A test that makes a removal
	// fail to stick and then asserts recovery "handled" the leftover proves
	// nothing unless the cleanup is known to have deleted it. Mutated only under
	// d.mu.
	//
	// removeHitsByPath is keyed on the paths a caller actually removes, which for
	// the store are the fixed names of its on-disk layout (wal.tmp,
	// snapshot.tmp, snapshot.bak and the staged component files), so its size is
	// bounded by that layout and not by the length of the run.
	removeHits       int64
	removeHitsByPath map[string]int64
	// crashPendingRenames / crashRolledBackRenames record what the LAST
	// [Disk.Crash] adjudicated about RENAMES: how many not-yet-durable ones
	// were in the log, and how many of them it rolled back.
	// crashPendingRemoves / crashRestoredRemoves are the same two numbers for
	// UNLINKS. They are the shape observable a non-vacuity gate reads to prove
	// the crash really landed inside a metadata window rather than after it, and
	// which of the legal branches it took. They are counted per kind even though
	// the log and the draw are shared, because a scenario asserts about the
	// operation it issued.
	crashPendingRenames    int
	crashRolledBackRenames int
	crashPendingRemoves    int
	crashRestoredRemoves   int
	// syncGate, when non-nil, is a ONE-SHOT rendezvous armed on a Sync ordinal by
	// [Disk.ArmSyncGateAt]: the syncGateAt-th Sync blocks inside the call until
	// the controlling goroutine releases it. It is the only primitive here that
	// controls sync TIMING rather than sync OUTCOME, and it exists because the WAL
	// group-commit leader is only a leader for as long as its fsync runs — against
	// an in-memory disk that window is far too short for another committer to
	// reach the follower path, so a multi-member group cannot otherwise be
	// constructed deterministically. Like every other arm here it draws NOTHING
	// from the seed. See [Disk.ArmSyncGateAt] for the ordering rule against
	// [Disk.ArmSyncFaultAt].
	syncGate   *SyncGate
	syncGateAt int64
	// dirSyncGate, when non-nil, is a ONE-SHOT rendezvous armed by
	// [Disk.ArmDirSyncGateForPath] on the next SUCCESSFUL [Disk.DirSync]
	// of dirSyncGatePath. It parks the caller AFTER the directory fsync has made
	// its dirents durable, with d.mu released, so a scenario can crash the host
	// in the window between the snapshot publish's staging fsync and its renames
	// — a window no [Disk.ArmSyncGateAt] ordinal reaches, because the renames
	// and the directory fsyncs issue no file Sync (rmp #3064).
	dirSyncGate     *SyncGate
	dirSyncGatePath string
	// hostCrashGen counts [Disk.CrashHost] calls. A Sync captures it when the
	// fsync is ISSUED and re-checks it when the fsync COMPLETES: a host crash
	// landing in that window — which is exactly what [Disk.ArmSyncGateAt]
	// constructs — means the fsync never completed, so its durability effect is
	// dropped instead of being applied to an image the crash has already rolled
	// back. [Disk.CrashProcess] deliberately does NOT bump it: SIGKILL does
	// not abort an fsync already issued to the kernel, which owns the writeback.
	hostCrashGen uint64
	// crashGen counts crashes of EITHER kind, and is what invalidates an open
	// [FileHandle]. It is deliberately separate from hostCrashGen, which
	// models in-flight fsync invalidation and is bumped only by CrashHost: a
	// file descriptor does not survive its process, so a handle must die on a
	// CrashProcess too, while an fsync already handed to the kernel does not
	// (rmp #2544).
	crashGen uint64
	// lastCrashKind / lastCrashDiscardedBytes are the shape observables of the
	// most recent crash: which primitive ran, and how many
	// written-but-never-synced bytes [Disk.CrashHost] discarded from the files
	// that survived it. A non-vacuity gate reads the byte count to prove the
	// crash really landed on unsynced data rather than after a quiet fsync —
	// the difference between an oracle that can fail and one that cannot.
	lastCrashKind           CrashKind
	lastCrashDiscardedBytes int64
	// lastCrashTornSectors is the number of sectors the most recent crash
	// kept from written-but-unsynced bytes ([Disk.CrashHostTorn]); zero
	// after any other crash. Mutated only under d.mu.
	lastCrashTornSectors int64
	// incarnation orders a crash against the path operations of a
	// process-bound filesystem view ([Disk.PageFS], the paged WAL view):
	// such an operation holds it shared while it checks that its process is
	// alive (crashGen unchanged) and runs, and a crash holds it exclusively,
	// so a dead process can never create, rename, remove or fsync a name on
	// the image the crash left. It is always taken before d.mu.
	incarnation sync.RWMutex
}

// CrashKind identifies which crash primitive a [Disk] last ran. It is the
// observable that lets a scenario state — and a gate check — which of the two
// physically distinct events it intended to model.
type CrashKind uint8

const (
	// CrashKindNone means no crash has been issued on this disk yet.
	CrashKindNone CrashKind = iota
	// CrashKindHost is a power failure: [Disk.CrashHost].
	CrashKindHost
	// CrashKindProcess is a SIGKILL of the process: [Disk.CrashProcess].
	CrashKindProcess
)

// String renders the crash kind for test output and reports.
func (k CrashKind) String() string {
	switch k {
	case CrashKindHost:
		return "host"
	case CrashKindProcess:
		return "process"
	default:
		return "none"
	}
}

// LastCrashKind reports which crash primitive this disk last ran, or
// [CrashKindNone] if it has not crashed. It is the observable a scenario asserts
// to prove it exercised the model it intended.
func (d *Disk) LastCrashKind() CrashKind {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastCrashKind
}

// LastCrashDiscardedBytes reports how many written-but-never-synced bytes the
// last [Disk.CrashHost] discarded, counted across the files that SURVIVED the
// crash (bytes lost with a revoked dirent are a name loss, not a data loss, and
// are not counted here). [Disk.CrashProcess] always leaves it at zero,
// because a process crash discards nothing.
//
// It is the non-vacuity observable for every durability oracle: a scenario that
// asserts "the unsynced tail is gone" must also be able to prove there WAS an
// unsynced tail, or it is asserting nothing.
func (d *Disk) LastCrashDiscardedBytes() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastCrashDiscardedBytes
}

// DurableSize reports how many leading bytes of the file at path are on stable
// storage — the length [Disk.CrashHost] would leave it at — and whether the
// file exists at all. It is the direct read of the durable watermark that lets a
// test distinguish "the engine fsync'd" from "the bytes merely exist".
func (d *Disk) DurableSize(path string) (int64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f, ok := d.files[path]
	if !ok {
		return 0, false
	}
	return f.durableSize(), true
}

// DurableImage returns a copy of the bytes the file at path would hold after a
// [Disk.CrashHost] — the durable image, as opposed to [Disk.ReadFile]'s
// live image, which includes writes the process has issued but never fsync'd. It
// returns an error wrapping fs.ErrNotExist when the file is absent.
func (d *Disk) DurableImage(path string) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f, ok := d.files[path]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
	}
	img := f.durableImage()
	out := make([]byte, len(img))
	copy(out, img)
	return out, nil
}

// SyncGate is a one-shot rendezvous on a chosen [FileHandle.Sync] call,
// returned by [Disk.ArmSyncGateAt]. The gated Sync blocks inside the call —
// with the disk lock RELEASED, so the rest of the disk stays usable — until
// [SyncGate.Release] is called, which is what lets a scenario hold the WAL
// group-commit leader inside its fsync while other committers arrive and become
// followers.
//
// # Concurrency contract
//
// SyncGate is safe for concurrent use. [SyncGate.Reached] may be received from
// any goroutine and [SyncGate.Release] may be called from any goroutine and more
// than once; the gated Sync itself runs on whichever goroutine issued it.
type SyncGate struct {
	reached   chan struct{}
	release   chan struct{}
	reachOnce sync.Once
	once      sync.Once
	fired     atomic.Bool
}

// reach marks the gate entered and wakes whoever is waiting on
// [SyncGate.Reached]. The one-shot claim in [Disk.syncOutcome] already
// guarantees a single caller; the Once makes that independent of it.
func (g *SyncGate) reach() {
	g.reachOnce.Do(func() {
		g.fired.Store(true)
		close(g.reached)
	})
}

// Reached returns a channel closed when the gated Sync has been entered and is
// blocked. Receiving from it is how a controlling goroutine learns the leader is
// parked inside its fsync, rather than guessing with a sleep.
func (g *SyncGate) Reached() <-chan struct{} { return g.reached }

// Release unblocks the gated Sync, which then returns whatever outcome the other
// arms selected for it (a [Disk.ArmSyncFaultAt] fault, an ENOSPC, or success).
// It is idempotent and safe to call even if the gate was never reached.
func (g *SyncGate) Release() { g.once.Do(func() { close(g.release) }) }

// Fired reports whether the gated Sync was actually entered. It is the
// reachability observable the rename arms established (rmp #2465): an ordinal
// that never matched is a silent no-op, and a scenario that depends on the gate
// firing must be able to tell "the gate held the leader" from "the gate was
// never reached" rather than misreading the resulting timing as an engine
// property.
func (g *SyncGate) Fired() bool { return g.fired.Load() }

// ArmSyncGateAt arms a ONE-SHOT rendezvous on the at-th [FileHandle.Sync]
// call on this disk, counted from the current [Disk.SyncCount]+1, and returns
// the gate. That Sync blocks — outside the disk lock — until
// [SyncGate.Release]; every other Sync is unaffected and the arm clears once it
// fires. A non-positive at disarms and returns nil.
//
// # Ordering against ArmSyncFaultAt
//
// Unlike [Disk.ArmSyncFaultAt] this does NOT reset the Sync counter, so that
// arming a gate never moves a fault ordinal already in place. To gate and fail
// the SAME Sync, arm the fault FIRST (it resets the counter) and the gate
// second, with the same ordinal.
//
// It draws nothing from the seed, so arming never perturbs the reproducible
// fault stream, and must be called from the controlling goroutine before the
// work that will trigger it begins.
func (d *Disk) ArmSyncGateAt(at int64) *SyncGate {
	d.mu.Lock()
	defer d.mu.Unlock()
	if at <= 0 {
		d.syncGate = nil
		d.syncGateAt = 0
		return nil
	}
	g := &SyncGate{reached: make(chan struct{}), release: make(chan struct{})}
	d.syncGate = g
	d.syncGateAt = d.syncCount + at
	return g
}

// simFile is the in-memory backing store for one path. data holds the file
// bytes; faulted marks, per sector index, whether writes into that sector are
// corrupted.
// The name of a file is no part of it: names belong to directories (names.go).
type simFile struct {
	// allocated is the end of the space that [FileHandle.Preallocate] took for the file; it
	// counts against the capacity of the disk until the file is truncated.
	allocated int64
	faulted   map[int]bool
	data      []byte
	// durableData is the EXPLICIT durable image, materialised lazily and nil in
	// the common case. While it is nil the durable image is data[:durableLen] —
	// the O(1) watermark representation that costs an append-only writer such as
	// the WAL nothing per fsync. It is materialised (copy-on-write) the moment a
	// mutation would rewrite a byte the last successful Sync already placed on
	// stable storage, because from that instant the platter and the page cache
	// disagree and a watermark can no longer describe both.
	durableData []byte
	// durableLen is the number of leading bytes of data that a successful
	// [FileHandle.Sync] has placed on stable storage. It is meaningful only
	// while durableData is nil; use [simFile.durableSize] rather than reading it
	// directly. It advances ONLY when a Sync returns nil (rmp #2535).
	durableLen int64
	// tornTail* describe a PARTIAL trailing append that reached the platter
	// without a completed fsync: the write-back was in flight when the power
	// went. tornTailSet arms it; the record occupies [tornTailStart, tornTailEnd)
	// and only its first tornTailKeep bytes landed intact. See
	// [Disk.ArmTornAppendAt] for why this cannot emerge from the durable
	// shadow alone.
	// truncPending / truncPendingTo record a truncation that is VISIBLE but not
	// yet DURABLE: the durable image still holds the longer prior content until
	// the next successful Sync. See [simFile.truncatePendingTo].
	truncPending   bool
	truncPendingTo int64
	// lost holds the pages that a failed fsync marked clean without writing them
	// (disk_lost.go).
	lost          map[int64]struct{}
	tornTailSet   bool
	tornTailStart int64
	tornTailKeep  int64
	tornTailEnd   int64
	// dirty has a bit for each sector written since the last fsync, older what such a sector
	// held in between, and begun says that an fsync was in flight when its process died
	// (outcomes.go). syncing counts the fsyncs in flight.
	dirty   []uint64
	older   map[int64]*versions
	begun   bool
	syncing int

	// The identity of the file (wal.IdentityFS). mod advances with every change of the
	// content; durableMod is what a host crash leaves of it.
	ino, birth      uint64
	mod, durableMod time.Time
}

// durableSize returns the length of this file's durable image — the number of
// bytes a [Disk.CrashHost] would leave behind.
func (f *simFile) durableSize() int64 {
	if f.durableData != nil {
		return int64(len(f.durableData))
	}
	if f.durableLen > int64(len(f.data)) {
		return int64(len(f.data))
	}
	return f.durableLen
}

// durableImage returns the bytes a [Disk.CrashHost] would leave in this file.
// The returned slice may ALIAS f.data (the watermark representation), so callers
// that keep it must copy.
func (f *simFile) durableImage() []byte {
	if f.durableData != nil {
		return f.durableData
	}
	return f.data[:f.durableSize()]
}

// preserveDurableBelow pins an explicit copy of the durable image when a
// mutation at byte offset off would otherwise rewrite bytes the last successful
// Sync already placed on stable storage.
//
// It is the copy-on-write half of the watermark representation, and it is what
// makes the cheap representation exact rather than merely append-only-correct:
// an append (off at or beyond the watermark) costs nothing, and only a write
// back into already-durable bytes pays for one copy, which is then reset to the
// watermark form by the next successful Sync.
func (f *simFile) preserveDurableBelow(off int64) {
	if f.durableData != nil || off >= f.durableSize() {
		return
	}
	n := f.durableSize()
	buf := make([]byte, n)
	copy(buf, f.data[:n])
	f.durableData = buf
}

// growTo extends data to size bytes, every byte past the old length zero, as a
// fresh make-and-copy would leave them (rmp #3175).
//
// It grows the backing array geometrically, through append, rather than to the
// exact size: an append-only writer such as the WAL used to copy the whole file
// on every growing Write, quadratic in the file's length. Spare capacity is
// invisible to the model — file size, the disk-space budget, the durable
// watermark and every reader use len(data), never cap(data) — and it is never
// aliased: the watermark image data[:durableLen] lies below len, and every
// shrink that leaves durable bytes beyond the new length first pins them in
// durableData ([simFile.truncatePendingTo]). Bytes a shrink left between len and
// cap are stale, so they are cleared before they become visible again.
//
// The caller must hold the disk lock and must have checked size > len(data).
func (f *simFile) growTo(size int64) {
	oldLen := int64(len(f.data))
	if size <= int64(cap(f.data)) {
		f.data = f.data[:size]
		clear(f.data[oldLen:])
		return
	}
	f.data = append(f.data, make([]byte, size-oldLen)...)
}

// truncatePendingTo records a truncation to size that is VISIBLE IMMEDIATELY
// but NOT YET DURABLE.
//
// A truncation is a metadata-and-data change like any other: it does not reach
// stable storage until an fsync, so a crash in between legitimately restores the
// longer prior image — "the .tmp I truncated still holds a previous generation's
// bytes, and my new shorter content sits in front of them". That state was
// unreachable while all three truncation sites shortened the durable image on
// the spot (audit finding F8, rmp #2542), and it is not hypothetical for this
// codebase: both staging-file creators open with O_TRUNC
// (store/snapshot/safe_create.go, store/csrfile/fs.go), as does the WAL suffix
// temporary (store/wal/writer.go). A reader that trusted a length header over
// the real file length would be exposed in production and could not be caught
// here.
//
// The caller shortens f.data itself, so read-your-writes is preserved: the
// truncation is visible to this process at once. Only the DURABLE image lags,
// and [simFile.markSyncedTo] applies the pending truncation on the next
// successful fsync.
//
// All three sites — O_TRUNC, [FileHandle.Truncate] and [Disk.TruncatePath]
// — go through here, which is the point: three sites with one rule cannot drift.
func (f *simFile) truncatePendingTo(size int64) {
	// Pin the longer image BEFORE the caller shortens f.data, or the watermark
	// representation would clamp to the new length and the prior bytes would be
	// lost. preserveDurableBelow is a no-op when nothing durable lies beyond
	// size, which is the common case and costs nothing.
	f.preserveDurableBelow(size)
	f.truncPending = true
	f.truncPendingTo = size
	f.dropLostAbove(size)
	for s := (size + sectorSize - 1) / sectorSize; s < int64(len(f.dirty))*64; s++ {
		f.dirty[s/64] &^= 1 << (s % 64)
		delete(f.older, s)
	}
}

// applyDurableTruncate shortens the durable image to size. It is called when a
// successful fsync makes a pending truncation durable, and on the O_TRUNC path
// for a file with no durable content to lose.
func (f *simFile) applyDurableTruncate(size int64) {
	if f.durableData != nil {
		if int64(len(f.durableData)) > size {
			f.durableData = f.durableData[:size]
		}
		return
	}
	if f.durableLen > size {
		f.durableLen = size
	}
}

// markSyncedTo records that an fsync covering the first n bytes completed
// successfully, so those bytes are now on stable storage.
//
// n is the length captured when the fsync was ISSUED, not the length now: an
// fsync makes durable what the file held when it started, and frames a
// concurrent committer appended while it ran belong to the next round. That is
// the same watermark discipline [github.com/FlavioCFOliveira/GoGraph/store/wal.Writer]
// applies when leadGroupSyncLocked snapshots appendedSize before its own fsync.
//
// The watermark never moves backwards: with a gate armed, fsyncs can complete
// out of order, and an earlier, smaller round completing last must not un-harden
// what a later one already made durable.
func (f *simFile) markSyncedTo(n int64) {
	f.durableMod = f.mod
	// A successful fsync flushes metadata, so it is what makes a pending
	// truncation durable. Applied FIRST, so the watermark logic below sees the
	// shortened image (#2542).
	if f.truncPending {
		f.truncPending = false
		f.applyDurableTruncate(f.truncPendingTo)
	}
	if n > int64(len(f.data)) {
		n = int64(len(f.data))
	}
	if n < 0 {
		n = 0
	}
	f.clean(0, n)
	f.begun = false
	if n <= f.durableSize() {
		// The fsync covered a prefix already deemed durable. It still REFRESHES
		// that prefix's content — a durable byte rewritten in place and then
		// fsync'd is durable again — so the explicit image, if there is one,
		// takes the new bytes.
		if f.durableData != nil {
			copy(f.durableData[:n], f.data[:n])
		}
		return
	}
	// Everything up to n is now both durable and current, so the explicit image
	// is redundant and the file returns to the cheap watermark representation.
	f.durableData = nil
	f.durableLen = n
}

// revertToDurable replaces the live bytes with the durable image and returns how
// many written-but-never-synced bytes that discarded. It is what
// [Disk.CrashHost] applies to every file that survives the crash.
//
// The per-sector fault bitmap is deliberately NOT touched: it models the
// device's bad sectors, which a power failure does not repair, and leaving it
// alone keeps a host crash's effect confined to the byte image. (That
// [FileHandle.Truncate] does clear marks for vanished sectors is a separate,
// pre-existing modelling choice — audit finding F13.)
func (f *simFile) revertToDurable() int64 {
	f.lost, f.dirty, f.older = nil, nil, nil
	f.begun, f.syncing = false, 0
	f.mod = f.durableMod
	img := f.durableImage()
	buf := make([]byte, len(img))
	copy(buf, img)

	// A TORN APPEND survives the revert, because it describes bytes that reached
	// the platter without a completed fsync — which is more than the durable
	// image holds, not less. The record's first tornTailKeep bytes are the real
	// payload; the remainder is GARBAGE rather than zeroes, because zero-fill is
	// an unrealistically benign model of an interrupted write-back (ALICE,
	// Pillai et al., OSDI '14) and a reader that only ever sees zeros can pass
	// while mishandling the bytes a real platter would hold.
	//
	// It is applied only when it would EXTEND the durable image. A torn tail
	// below the durable watermark would mean discarding bytes an fsync already
	// hardened, which is not what an interrupted write-back does.
	if f.tornTailSet {
		if head := f.tornTailStart + f.tornTailKeep; head >= int64(len(buf)) &&
			f.tornTailEnd <= int64(len(f.data)) {
			out := make([]byte, f.tornTailEnd)
			copy(out, f.data[:head])
			fillGarbage(out[head:f.tornTailEnd], head)
			buf = out
		}
		f.tornTailSet = false
	}

	discarded := int64(len(f.data)) - int64(len(buf))
	f.data = buf
	f.allocated = 0
	f.durableData = nil
	f.durableLen = int64(len(buf))
	// A truncation that never reached stable storage did not happen (#2542).
	f.truncPending = false
	f.truncPendingTo = 0
	return discarded
}

// fillGarbage writes deterministic non-zero bytes into dst, as the residue of an
// interrupted write-back. off is the file offset dst starts at, so the pattern is
// a pure function of position and a run is reproducible without drawing from the
// disk's fault stream — the same rule [Disk.SetCapacity] follows.
//
// It never produces a zero byte: a zero is exactly the value a benign model would
// leave, and the point of this residue is to be the value a benign model would
// not.
func fillGarbage(dst []byte, off int64) {
	// off is a non-negative file offset; the conversion only seeds a hash.
	x := uint64(off)*0x9E3779B97F4A7C15 + 0xDEAD_BEEF_CAFE_F00D //nolint:gosec // G115: hash seed, wrap-around intended
	for i := range dst {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		b := byte(x >> 24) //nolint:gosec // G115: truncation to one byte is the point
		if b == 0 {
			b = 0xA5
		}
		dst[i] = b
	}
}

// direntCrashSeedMix decorrelates the dirent crash-outcome sub-stream from the
// disk's own fault stream, so the two draw independently from the same run seed.
//
// Its VALUE is unchanged from when the sub-stream carried renames alone (rmp
// #2514), so a seed that drew a given sequence of crash outcomes still draws that
// same sequence; what changed with rmp #2536 is only how many records a given
// crash has to adjudicate.
const direntCrashSeedMix uint64 = 0x2514_A70D_5E11_C0DE

// NewDisk returns an empty in-memory filesystem. faultRate is the
// probability (clamped to [0,1]) that any individual Sync fails with
// [ErrFault] and that a freshly written sector is marked faulted. seed drives
// every probabilistic decision — the fault stream and, through an independent
// derived stream, the crash-outcome choice over pending directory-entry
// mutations — so the same seed and the same sequence of operations give the
// same faults and the same crash outcomes.
func NewDisk(seed uint64, faultRate float64) *Disk {
	if faultRate < 0 {
		faultRate = 0
	}
	if faultRate > 1 {
		faultRate = 1
	}
	roots := map[string]*directory{".": {disk: map[string]entry{}}, "/": {disk: map[string]entry{}}}
	return &Disk{
		files:            make(map[string]*simFile),
		faultRate:        faultRate,
		seed:             newSource(seed),
		roots:            roots,
		dirs:             maps.Clone(roots),
		removeHitsByPath: make(map[string]int64),
		// Derived sub-stream for the dirent crash-outcome choice: a pure
		// function of the same seed value, drawn independently of the fault
		// stream (see the direntSeed field docs).
		direntSeed: newSource(seed ^ direntCrashSeedMix),
		outcomes:   newOutcomes(seed),
	}
}

// FaultedSectorCount returns how many sectors of the file at path currently
// carry a fault mark. It exists so a test can observe the marks being dropped by
// a truncation (F13, rmp #2542) without reaching into simFile.
func (d *Disk) FaultedSectorCount(path string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	f, ok := d.files[path]
	if !ok {
		return 0
	}
	return len(f.faulted)
}

// FaultRate returns the per-sector / per-Sync fault probability the disk was
// constructed with (see [NewDisk]), after clamping. faultRate is immutable
// after construction, so it reads it without the mutex and mutates nothing.
func (d *Disk) FaultRate() float64 { return d.faultRate }

// CorruptRange deterministically corrupts n bytes of the ALREADY-DURABLE image
// of the file at path, starting at byte offset off, by flipping every byte
// (XOR 0xFF). It is the direct sector-corruption injector for bytes that are
// already on stable storage — the [FileHandle.Write] fault path only
// corrupts sectors as they are written, so it cannot damage a frame that was
// durably committed in an earlier session. Flipping a byte inside a committed
// WAL frame's header or payload makes that frame fail its CRC32C check on the
// next replay, modelling a bad disk sector under a durable frame.
//
// It draws NOTHING from the seed and holds only [Disk]'s own mutex, so it
// never perturbs the reproducible fault stream. It returns an error wrapping
// fs.ErrNotExist when the file is absent and a range error when [off, off+n)
// does not lie wholly within the file. It must be called from the controlling
// goroutine while no handle is mid-write.
func (d *Disk) CorruptRange(path string, off int64, n int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	f, ok := d.files[path]
	if !ok {
		return &fs.PathError{Op: "corrupt", Path: path, Err: fs.ErrNotExist}
	}
	if off < 0 || n <= 0 || off+int64(n) > int64(len(f.data)) {
		return fmt.Errorf("simdisk: CorruptRange out of range: off=%d n=%d len=%d", off, n, len(f.data))
	}
	// Corrupt the DURABLE image as well as the live one. Without this the
	// injector would be silently undone by the next [Disk.CrashHost], which
	// restores the durable image over the live bytes — turning a bad-sector
	// scenario into a no-op. When durableData is nil the durable image aliases
	// data, so the loop below has already covered it; only the materialised
	// representation needs the second pass.
	for i := int64(0); i < int64(n); i++ {
		f.data[off+i] ^= 0xFF
	}
	if f.durableData != nil {
		for i := int64(0); i < int64(n) && off+i < int64(len(f.durableData)); i++ {
			f.durableData[off+i] ^= 0xFF
		}
	}
	return nil
}

// MarkDataDurable declares the CURRENT contents of the file at path to be on
// stable storage, advancing its durable watermark to the live length without
// issuing a Sync. It returns an error wrapping fs.ErrNotExist when the file is
// absent.
//
// It is the counterpart of [Disk.CorruptRange]: a harness primitive that
// edits the durable image directly, for a scenario that SUBSTITUTES a crafted
// component for a published one and needs the substitution to be what a crash
// leaves behind. Going through [FileHandle.Sync] instead would draw from the
// seed — perturbing the reproducible fault stream — and could itself be failed
// by the injector, turning a fixture step into a spurious error.
//
// It is NOT a way for engine code to obtain durability it did not fsync for.
// Nothing outside a test fixture should call it; the durability an engine has is
// the durability its Syncs earned.
//
// It draws NOTHING from the seed and holds only [Disk]'s own mutex, so it
// never perturbs the reproducible fault stream.
func (d *Disk) MarkDataDurable(path string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	f, ok := d.files[path]
	if !ok {
		return &fs.PathError{Op: "markdurable", Path: path, Err: fs.ErrNotExist}
	}
	f.markSyncedTo(int64(len(f.data)))
	return nil
}

// SetCapacity bounds the disk to capacityBytes total bytes across all files,
// modelling a finite disk. When enospcOnSync is false the out-of-space
// condition surfaces eagerly at the growing Write/Truncate; when true it
// surfaces at Sync (delayed allocation). A capacityBytes of 0 removes the bound
// (the default). It should be called before the store is driven; it draws nothing from the
// seed, so it never perturbs the reproducible fault stream. See the field docs on [Disk] for the model.
func (d *Disk) SetCapacity(capacityBytes int64, enospcOnSync bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if capacityBytes < 0 {
		capacityBytes = 0
	}
	d.capacityBytes = capacityBytes
	d.enospcOnSync = enospcOnSync
}

// Bytes returns the space that the files take now, what [Disk.SetCapacity] bounds.
func (d *Disk) Bytes() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.totalBytesLocked()
}

// ArmSyncFaultAt schedules a ONE-SHOT durability fault: the at-th
// [FileHandle.Sync] call on this disk (counting from the current
// [Disk.SyncCount]+1) returns [ErrFault], then the arm clears so no
// further Sync is affected. It resets the Sync counter to zero so `at` is
// counted from the moment of arming, letting a scenario arm "the K-th commit's
// fsync" right before it starts issuing. A non-positive at disarms.
//
// It models an fsync failure on a chosen durable commit: the faulted Sync
// poisons the WAL writer, which discards its un-synced suffix and fails the
// commit (the client sees a wire FAILURE, never an ack) while every earlier
// acked commit stays durable.
//
// The faulted commit is not necessarily the ONLY one that fails. A commit's WAL
// fsync is a [wal.Writer.SyncGroup] round, and through the engine that round may
// carry followers (measured — see the group-commit note in
// durable_scenarios.go), in which case the poison fails every member of the
// group by design. This doc claimed the round was "always a solo leader" until
// rmp #2471; it is not, and a scenario must therefore treat the set of failed
// commits as a set rather than a singleton. It draws nothing from the seed, so arming never
// perturbs the reproducible fault stream. It must be called from the controlling
// goroutine before the workload that will trigger it begins.
func (d *Disk) ArmSyncFaultAt(at int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.syncCount = 0
	if at <= 0 {
		d.syncFaultArmed = false
		return
	}
	d.syncFaultArmed = true
	d.syncFaultAt = at
}

// ArmTornAppendAt schedules a ONE-SHOT TORN APPEND: the at-th growing write on
// this disk (counting from the current append total) is marked so that the next
// crash leaves only its first keepBytes intact, with the remainder of that
// record filled with garbage. A non-positive at disarms.
//
// # Why this cannot emerge from the durable shadow
//
// A truncated trailing frame is the single most important crash state a
// write-ahead log must survive, and before this the simulator could not produce
// one by any route (audit finding F7, rmp #2541). The durable shadow added for
// F1 does not deliver it: [Disk.CrashHost] reverts each file to
// data[:durableLen], and durableLen moves only on a SUCCESSFUL Sync — so a crash
// truncates a file at its last sync boundary, which for a WAL is a FRAME
// boundary. That is a cleanly LOST trailing frame, never a partial one, and the
// two exercise different branches of recovery: a reader that handles a clean
// truncation can still mishandle a frame whose header declares one length and
// whose body stops short.
//
// The short-count contract in [FileHandle.Write] makes a partial record
// emergent under a full disk; this arm makes one reachable at any capacity and
// at a chosen record, which is what a targeted recovery scenario needs.
//
// The kept bytes are the real payload and the remainder is GARBAGE rather than
// zeroes, per the ALICE finding that zero-fill is an unrealistically benign
// model of an interrupted write-back. It draws nothing from the seed, so it
// never perturbs the reproducible fault stream.
func (d *Disk) ArmTornAppendAt(at, keepBytes int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.appendCount = 0
	if at <= 0 {
		d.tornAppendArmed = false
		return
	}
	if keepBytes < 0 {
		keepBytes = 0
	}
	d.tornAppendArmed = true
	d.tornAppendAt = at
	d.tornAppendKeep = keepBytes
}

// AppendCount returns the number of growing writes performed across every handle
// of this disk since the last [Disk.ArmTornAppendAt] reset (or since
// construction). A scenario reads it to choose which append to tear.
func (d *Disk) AppendCount() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.appendCount
}

// SyncCount returns the number of [FileHandle.Sync] calls performed across
// every handle of this disk since the last [Disk.ArmSyncFaultAt] reset (or
// since construction). A concurrent scenario reads it to gate a teardown on
// durable progress (a bounded condition wait) rather than on wall-clock time.
func (d *Disk) SyncCount() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.syncCount
}

// totalBytesLocked returns the sum of every file's data length. The caller must
// hold d.mu. It is O(files); the simulated store holds only a handful of files
// (the WAL plus the checkpoint components), so the linear scan is negligible and
// avoids the bookkeeping-drift risk of a running counter.
func (d *Disk) totalBytesLocked() int64 {
	var total int64
	for _, f := range d.files {
		total += f.held()
	}
	return total
}

// held returns the space the file takes from the disk.
func (f *simFile) held() int64 { return max(int64(len(f.data)), f.allocated) }

// enospc builds the ENOSPC [os.PathError] the eager and delayed paths return.
// It matches the shape internal/testfs uses, so both errors.Is(err,
// syscall.ENOSPC) and the WAL's errno classifier recognise it.
func enospc(op, path string) error {
	return &os.PathError{Op: op, Path: path, Err: syscall.ENOSPC}
}

// wouldExceedLocked reports whether growing a file from oldLen to newLen bytes
// would push the disk's total past its capacity. It is a pure function of the
// current byte total (no seed draw). With no capacity, or in delayed-allocation
// mode (where growth is always buffered and Sync enforces the budget), it never
// blocks a write. The caller must hold d.mu.
func (d *Disk) wouldExceedLocked(oldLen, newLen int64) bool {
	if d.capacityBytes <= 0 || d.enospcOnSync {
		return false
	}
	if newLen <= oldLen {
		return false
	}
	return d.totalBytesLocked()-oldLen+newLen > d.capacityBytes
}

// OpenFile opens (creating when os.O_CREATE is set) the file at path and
// returns a handle positioned per the flags: at end when os.O_APPEND is set, at
// zero otherwise. When os.O_TRUNC is set the file's contents are discarded. It
// returns an error wrapping fs.ErrNotExist when the file is absent and
// os.O_CREATE is not set, and one wrapping fs.ErrExist when os.O_CREATE and
// os.O_EXCL are both set and the file exists — the open(2) EEXIST case.
//
// The access mode is honoured for writes: a handle opened with neither
// os.O_WRONLY nor os.O_RDWR (that is, os.O_RDONLY) rejects [FileHandle.Write]
// with EBADF, as os.File.Write does on a real disk (rmp #2546).
func (d *Disk) OpenFile(path string, flag int) (*FileHandle, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	f, ok := d.files[path]
	if ok && flag&os.O_CREATE != 0 && flag&os.O_EXCL != 0 {
		return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrExist}
	}
	if !ok {
		if flag&os.O_CREATE == 0 {
			return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
		}
		f = d.newFileLocked()
		in := d.dirLocked(pathpkg.Dir(path))
		d.files[path] = f
		// A name at the root is durable at once (see [isRootLevel]).
		d.changeNamesLocked(&nameOp{kind: nameMade, changes: []nameChange{{in, pathpkg.Base(path), entry{file: f}}}}, isRootLevel(path))
	}
	if flag&os.O_TRUNC != 0 {
		// Visible at once, durable only at the next successful fsync — the same
		// rule the other two truncation sites take (#2542).
		f.truncatePendingTo(0)
		f.data = f.data[:0]
		f.mod = d.tickLocked()
		f.faulted = make(map[int]bool)
	}
	h := &FileHandle{
		disk:     d,
		file:     f,
		path:     path,
		crashGen: d.crashGen,
		readOnly: flag&(os.O_WRONLY|os.O_RDWR) == 0,
	}
	if flag&os.O_APPEND != 0 {
		h.pos = int64(len(f.data))
	}
	return h, nil
}

// ArmRenameFaultForPath arms a ONE-SHOT fault on [Disk.Rename]: the next
// rename whose DESTINATION equals newPath returns [ErrFault] and moves
// nothing, then the arm clears so no further rename is affected. An empty
// newPath disarms. [Disk.RenameFaultCount] reports how many times it fired.
//
// It is the rename analogue of [Disk.ArmSyncFaultAt] and
// [Disk.ArmParentDirSyncFaultForPath], and closes the last gap in the
// snapshot publish protocol's fault surface: every other step of
//
//	write+fsync components -> fsync staging dir -> archive rename -> publish
//	rename -> fsync parent
//
// could already be made to fail under simulation, but the two renames could
// not, so the publish path's own archive-restore branch (store/snapshot, the
// best-effort Rename(bak, dir) after a failed publish rename) was unreachable.
// Arming the publish destination ("<dir>/snapshot") exercises that restore;
// arming the archive destination ("<dir>/snapshot.bak") aborts the publish
// before the live snapshot is touched at all.
//
// The fault fires before the source path is looked up, so it models the
// rename(2) call failing (EIO), not a missing source. It draws nothing from the
// seed, so arming never perturbs the reproducible fault stream, and it must be
// called from the controlling goroutine before the operation that will trigger
// it. It defaults disarmed: a [Disk] that never arms it behaves exactly as
// before.
func (d *Disk) ArmRenameFaultForPath(newPath string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if newPath == "" {
		d.renameFaultArmed = false
		d.renameFaultPath = ""
		return
	}
	d.renameFaultArmed = true
	d.renameFaultPath = newPath
}

// ArmRenameWritebackForPath arms a ONE-SHOT dirent WRITE-BACK on
// [Disk.Rename]: the next rename whose DESTINATION equals newPath links that
// destination with an ALREADY-DURABLE directory entry, as if the kernel had
// written the rename back to stable storage before the crash. The arm then
// clears. An empty newPath disarms. [Disk.RenameWritebackCount] reports how
// many times it fired.
//
// It exists because a crash immediately after a rename has TWO legal outcomes on
// a real filesystem — the rename reached stable storage, or it did not — and
// [Disk.Crash] models only the second (every not-yet-fsync'd dirent is
// revoked). That is sound but incomplete, and the incompleteness is
// load-bearing: the snapshot publish protocol issues two renames back to back
// with no fsync between them, so under the revoke-everything model a crash in
// the publish window drops BOTH the archived backup and the newly published
// snapshot. No real filesystem produces that outcome, and it is precisely the
// outcome recovery's interrupted-publish repair (store/recovery, promoting a
// stranded "<dir>/snapshot.bak" back to the live name) exists to handle — so
// without this arm that repair path is unreachable under simulation.
//
// Arming it on the archive destination therefore selects the "the archive
// rename reached disk, the publish rename did not" branch of the window, which
// is what strands a backup for recovery to promote.
//
// Firing it also declares the mutations that this one needs durable
// (see [nameOp]), because metadata reaches the journal in
// order. Without that, arming the LATER rename of a pair — the publish rather
// than the archive — left the crash free to roll the earlier one back while
// keeping this one, a durable prefix with a hole in it that no filesystem
// produces. Arming the later step is therefore no longer a way to construct an
// impossible interleaving; it simply pins more of the window than intended, which
// [Disk.PendingRenameCount] makes visible.
//
// It draws nothing from the seed, so arming never perturbs the reproducible
// fault stream, and it must be called from the controlling goroutine before the
// rename it targets. It defaults disarmed: a [Disk] that never arms it
// behaves exactly as before.
func (d *Disk) ArmRenameWritebackForPath(newPath string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if newPath == "" {
		d.renameWritebackArmed = false
		d.renameWritebackPath = ""
		return
	}
	d.renameWritebackArmed = true
	d.renameWritebackPath = newPath
}

// RenameFaultCount returns how many armed rename faults actually fired since
// construction (see [Disk.ArmRenameFaultForPath]). A scenario reads it to
// prove the fault it armed was really reached rather than silently ignored
// because the destination never matched.
func (d *Disk) RenameFaultCount() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.renameFaults
}

// RenameWritebackCount returns how many armed rename write-backs actually fired
// since construction (see [Disk.ArmRenameWritebackForPath]). A scenario reads
// it to prove the crash window it selected was really entered.
func (d *Disk) RenameWritebackCount() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.renameWritebacks
}

// ArmRenameRollbackForPath arms a ONE-SHOT selection of the ROLLED-BACK branch
// of a rename's crash window: the next rename whose DESTINATION equals newPath
// is pinned so that a subsequent [Disk.Crash] undoes it — the new name goes
// away and the OLD name comes back with the dirent durability it had before the
// rename. The arm then clears. An empty newPath disarms.
// [Disk.RenameRollbackCount] reports how many times it fired.
//
// It is the exact counterpart of [Disk.ArmRenameWritebackForPath]: together
// the two pin the two outcomes a crash immediately after rename(2) can produce.
// Neither is needed for the model to be sound — an unarmed rename gets a
// seed-chosen outcome from the same two — but a test that must assert ONE of
// them unconditionally needs the choice pinned rather than sampled.
//
// Pinning a rename to the rolled-back branch also rolls back every later change that
// needs it (see [nameOp]); it never rolls back an earlier one.
//
// It draws nothing from the seed or from the rename sub-stream, so arming
// never perturbs either reproducible stream, and it must be called from the
// controlling goroutine before the rename it targets.
func (d *Disk) ArmRenameRollbackForPath(newPath string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if newPath == "" {
		d.renameRollbackArmed = false
		d.renameRollbackPath = ""
		return
	}
	d.renameRollbackArmed = true
	d.renameRollbackPath = newPath
}

// ArmRenameRevokeBothForPath arms a ONE-SHOT PHYSICALLY IMPOSSIBLE crash
// outcome on the next rename whose DESTINATION equals newPath: the crash revokes
// the new name AND does not restore the old one, so both names are lost. The arm
// then clears. An empty newPath disarms. [Disk.RenameRevokeBothCount] reports
// how many times it fired.
//
// No filesystem produces this outcome. rename(2) is atomic, so a crash leaves
// either the new name or the old one; losing both would mean the file was
// unlinked, which is not a partial outcome of a rename. It was nevertheless the
// simulator's DEFAULT until rmp #2514 — [Disk.Crash] revoked every
// un-fsync'd dirent and nothing put the source name back — which made the
// snapshot publish protocol look as if a crash between its two renames could
// destroy both copies of the graph, and made recovery's promote repair
// unreachable under simulation.
//
// It survives as an explicitly armed fault for exactly one purpose: testing the
// harness itself — proving that an oracle which would have accepted the
// impossible outcome now rejects it. Never arm it to reach a durable state a
// scenario needs; use [Disk.ArmRenameRollbackForPath] for that.
//
// It draws nothing from the seed or from the rename sub-stream, and must be
// called from the controlling goroutine before the rename it targets.
func (d *Disk) ArmRenameRevokeBothForPath(newPath string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if newPath == "" {
		d.renameRevokeArmed = false
		d.renameRevokePath = ""
		return
	}
	d.renameRevokeArmed = true
	d.renameRevokePath = newPath
}

// RenameRollbackCount returns how many armed rename rollbacks actually fired
// since construction (see [Disk.ArmRenameRollbackForPath]). A scenario reads
// it to prove the branch it pinned was really reached rather than silently
// ignored because the destination never matched.
func (d *Disk) RenameRollbackCount() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.renameRollbacks
}

// RenameRevokeBothCount returns how many armed impossible-outcome revocations
// actually fired since construction (see [Disk.ArmRenameRevokeBothForPath]).
func (d *Disk) RenameRevokeBothCount() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.renameRevokes
}

// ArmRemoveWritebackForPath arms a ONE-SHOT unlink WRITE-BACK: the next
// [Disk.Remove] or [Disk.RemoveAll] of path is treated as having reached
// stable storage immediately, so no [Disk.Crash] can bring the name back. The
// arm then clears. An empty path disarms. [Disk.RemoveWritebackCount] reports
// how many times it fired.
//
// It pins the "the removal stuck" branch of the crash window, and is the exact
// counterpart of [Disk.ArmRemoveRollbackForPath]. Neither is needed for the
// model to be sound — an unarmed removal gets a seed-chosen outcome from the same
// two — but a test that must assert ONE of them unconditionally needs the choice
// pinned rather than sampled. Pinning it here rather than by fsyncing the parent
// directory is what keeps the rest of the scenario's dirents untouched: a
// [Disk.DirSync] would harden every name in that directory too, so the
// assertion would no longer be about the removal.
//
// Firing it also declares the mutations that this one needs durable
// (see [nameOp]): an unlink that reached the journal
// implies everything issued before it did, so pinning the prefix is what stops
// this arm from producing the one interleaving the shared undo log exists to
// forbid — an unlink kept while a rename issued before it is rolled back.
//
// It draws nothing from the seed or from the dirent sub-stream, so arming never
// perturbs either reproducible stream, and it must be called from the controlling
// goroutine before the removal it targets.
func (d *Disk) ArmRemoveWritebackForPath(path string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if path == "" {
		d.removeWritebackArmed = false
		d.removeWritebackPath = ""
		return
	}
	d.removeWritebackArmed = true
	d.removeWritebackPath = path
}

// ArmRemoveRollbackForPath arms a ONE-SHOT selection of the RESTORED branch of an
// unlink's crash window: the next [Disk.Remove] or [Disk.RemoveAll] of path
// is pinned so that a subsequent [Disk.Crash] puts the name — or the whole
// removed subtree — back, each entry with the dirent durability it carried at the
// instant of the removal. The arm then clears. An empty path disarms.
// [Disk.RemoveRollbackCount] reports how many times it fired.
//
// It is the arm that reaches the engine's leftover-artefact tolerance FROM THE
// REMOVAL SIDE, which no other primitive can: recovery's best-effort
// RemoveAll("<dir>/snapshot.tmp") and the publish path's stale-backup
// RemoveAll("<dir>/snapshot.bak") both exist to tolerate an artefact a previous
// crash left behind, and before rmp #2536 the harness could only reach that state
// by crashing BEFORE the removal, never by the removal failing to reach disk —
// which is the case a real deployment hits. [Disk.RemoveHitCountForPath] is
// how a scenario then proves the tolerant cleanup really found something rather
// than running as a no-op.
//
// Pinning a removal to the restored branch also rolls back every later change that
// needs it (see [nameOp]); it never rolls back an earlier one.
//
// It draws nothing from the seed or from the dirent sub-stream, and must be
// called from the controlling goroutine before the removal it targets.
func (d *Disk) ArmRemoveRollbackForPath(path string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if path == "" {
		d.removeRollbackArmed = false
		d.removeRollbackPath = ""
		return
	}
	d.removeRollbackArmed = true
	d.removeRollbackPath = path
}

// RemoveWritebackCount returns how many armed unlink write-backs actually fired
// since construction (see [Disk.ArmRemoveWritebackForPath]). A scenario reads
// it to prove the branch it pinned was really reached rather than silently
// ignored because the path never matched.
func (d *Disk) RemoveWritebackCount() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.removeWritebacks
}

// RemoveRollbackCount returns how many armed unlink rollbacks actually fired
// since construction (see [Disk.ArmRemoveRollbackForPath]). A scenario reads
// it to prove the branch it pinned was really reached rather than silently
// ignored because the path never matched.
func (d *Disk) RemoveRollbackCount() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.removeRollbacks
}

// RemoveHitCount returns how many removals actually unlinked at least one
// existing name since construction. A removal of an absent path is a no-op and is
// not counted.
//
// It is the observable that separates a tolerant cleanup which really cleaned
// something from one that ran as a no-op — the difference between demonstrating
// that an engine branch handled a leftover artefact and merely asserting it.
func (d *Disk) RemoveHitCount() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.removeHits
}

// RemoveHitCountForPath returns how many removals of exactly path actually
// unlinked something (see [Disk.RemoveHitCount]). A scenario brackets it
// around the operation under test and reads the DELTA, so a cleanup that runs
// several times over the same name stays attributable.
func (d *Disk) RemoveHitCountForPath(path string) int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.removeHitsByPath[path]
}

// PendingRemoveCount returns how many removals are currently recorded as
// not-yet-durable, i.e. how many a [Disk.Crash] issued now could put back. A
// scenario reads it to prove it really is INSIDE an unlink window before
// crashing, instead of assuming the timing worked out.
func (d *Disk) PendingRemoveCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.countPendingLocked(nameRemoved)
}

// LastCrashRemoveOutcome reports what the most recent [Disk.Crash] adjudicated
// about REMOVALS: how many not-yet-durable ones it found pending, and how many of
// those it restored. The remainder (pending-restored) stuck. Both are zero before
// the first crash.
//
// It is the shape observable a non-vacuity gate reads: "the crash landed inside
// the unlink window" is pending > 0, and "the removal did not stick" is
// restored > 0. A verdict gate must never be conditioned on it — an unmet
// precondition is a reason to report, not to pass.
func (d *Disk) LastCrashRemoveOutcome() (pending, restored int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.crashPendingRemoves, d.crashRestoredRemoves
}

// PendingRenameCount returns how many renames are currently recorded as
// not-yet-durable, i.e. how many a [Disk.Crash] issued now would have to
// adjudicate. A scenario reads it to prove it really is INSIDE a rename window
// before crashing, instead of assuming the timing worked out.
//
// Renames and removals share one log, but they are counted separately here because a scenario asserts
// about the operation it issued.
func (d *Disk) PendingRenameCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.countPendingLocked(nameRenamed)
}

// countPendingLocked returns how many changes of names of the given kind are not durable. The
// caller holds d.mu.
func (d *Disk) countPendingLocked(kind nameOpKind) int {
	n := 0
	for _, op := range d.names {
		if op.kind == kind {
			n++
		}
	}
	return n
}

// LastCrashRenameOutcome reports what the most recent [Disk.Crash]
// adjudicated: how many not-yet-durable renames it found pending, and how many
// of those it rolled back to the old name. The remainder (pending-rolledBack)
// were kept at the new name. Both are zero before the first crash.
//
// It is the shape observable a non-vacuity gate reads: "the crash landed between
// the two renames" is pending == 2, and "it took the stranded-backup branch" is
// rolledBack == 1. A verdict gate must never be conditioned on it — an unmet
// precondition is a reason to report, not to pass.
func (d *Disk) LastCrashRenameOutcome() (pending, rolledBack int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.crashPendingRenames, d.crashRolledBackRenames
}

// consumeRemoveArmsLocked applies the two one-shot unlink arms to a removal of
// path and reports whether the unlink is to be treated as already durable, in
// which case the caller records no undo at all.
//
// Both arms are consumed here even when the removal turns out to be durable for
// another reason, so an arm is one-shot in the same sense as every other arm on
// this disk. A root-level name is durable by the same rule that governs its
// creation and its renames (see [isRootLevel]): the WAL's own unlinks stay
// governed by the data-durability model, not the dirent model, which keeps
// WAL-only scenarios byte-compatible. The caller holds d.mu.
func (d *Disk) consumeRemoveArmsLocked(path string, op *nameOp) bool {
	durable := isRootLevel(path)
	if d.removeWritebackArmed && d.removeWritebackPath == path {
		d.removeWritebackArmed = false
		d.removeWritebackPath = ""
		d.removeWritebacks++
		durable = true
	}
	if d.removeRollbackArmed && d.removeRollbackPath == path {
		d.removeRollbackArmed = false
		d.removeRollbackPath = ""
		d.removeRollbacks++
		op.pinnedLost = true
	}
	return durable
}

// noteRemoveHitLocked records that a removal actually unlinked something, in
// total and for path. The caller holds d.mu.
func (d *Disk) noteRemoveHitLocked(path string) {
	d.removeHits++
	d.removeHitsByPath[path]++
}

// Stat reports a minimal [fs.FileInfo] for a file at path. It returns an error
// wrapping fs.ErrNotExist when no file is present, which is exactly the probe
// the snapshot and recovery paths rely on (testing for manifest.json / wal
// presence). Stat reports a directory when any child key is prefixed path+"/",
// and — since rmp #2543 — also when the directory was created explicitly through
// MkdirAll, which is what makes an EMPTY directory representable.
func (d *Disk) Stat(path string) (fs.FileInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if f, ok := d.files[path]; ok {
		return simFileInfo{name: baseName(path), size: int64(len(f.data))}, nil
	}
	// A directory is reported when it holds a file (the prefix inference every
	// implicitly-created directory relies on) OR when it was created explicitly
	// through MkdirAll — which is what makes an EMPTY directory representable
	// (#2543).
	if _, ok := d.dirs[path]; ok {
		return simFileInfo{name: baseName(path), dir: true}, nil
	}
	return nil, &fs.PathError{Op: "stat", Path: path, Err: fs.ErrNotExist}
}

// ReadDir lists the immediate children of the directory at dir, sorted by
// name, as [os.ReadDir] does. A child is a file directly under dir, or a
// directory — tracked explicitly through MkdirAll or implied by a file beneath
// it. A missing dir is reported with an error wrapping fs.ErrNotExist, and a
// path naming a file with one wrapping syscall.ENOTDIR.
//
// It exists for the store/bulkimport filesystem seam, whose empty-directory
// check lists the target directory (rmp #2518). It reads the CURRENT image,
// including names a crash would still revoke, exactly as a directory listing on
// a live filesystem does.
func (d *Disk) ReadDir(dir string) ([]fs.DirEntry, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	dir = pathpkg.Clean(dir)
	if _, isFile := d.files[dir]; isFile {
		return nil, &fs.PathError{Op: "readdirent", Path: dir, Err: syscall.ENOTDIR}
	}
	if _, ok := d.dirs[dir]; !ok {
		return nil, &fs.PathError{Op: "open", Path: dir, Err: fs.ErrNotExist}
	}
	children := make(map[string]simFileInfo)
	for p, f := range d.files {
		if pathpkg.Dir(p) == dir {
			children[pathpkg.Base(p)] = simFileInfo{name: pathpkg.Base(p), size: int64(len(f.data))}
		}
	}
	for p := range d.dirs {
		if pathpkg.Dir(p) == dir && p != dir {
			children[pathpkg.Base(p)] = simFileInfo{name: pathpkg.Base(p), dir: true}
		}
	}
	names := make([]string, 0, len(children))
	for name := range children {
		names = append(names, name)
	}
	slices.Sort(names)
	out := make([]fs.DirEntry, 0, len(names))
	for _, name := range names {
		out = append(out, fs.FileInfoToDirEntry(children[name]))
	}
	return out, nil
}

// ReadFile returns a copy of the whole contents of the file at path, or an
// error wrapping fs.ErrNotExist when absent. The copy keeps the returned slice
// independent of later writes, mirroring os.ReadFile.
func (d *Disk) ReadFile(path string) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f, ok := d.files[path]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
	}
	out := make([]byte, len(f.data))
	copy(out, f.data)
	return out, nil
}

// TruncatePath resizes the file at path to size bytes (zero-filling on grow),
// the path-based analogue of os.Truncate used by the csrfile writer. It returns
// an error wrapping fs.ErrNotExist when the file is absent.
func (d *Disk) TruncatePath(path string, size int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	f, ok := d.files[path]
	if !ok {
		return &fs.PathError{Op: "truncate", Path: path, Err: fs.ErrNotExist}
	}
	if size < 0 {
		return errors.New("simdisk: negative truncate size")
	}
	if size <= int64(len(f.data)) {
		f.mod = d.tickLocked()
		f.truncatePendingTo(size)
		f.data = f.data[:size]
		// F13, settled: drop the fault marks for sectors that no longer exist,
		// exactly as [FileHandle.Truncate] does. The audit recorded the two
		// paths disagreeing — TruncatePath kept the marks, the handle dropped
		// them — with no reason for the difference. A fault mark names a SECTOR
		// of this file; a sector past the new end of file does not exist, so
		// keeping its mark would corrupt bytes that a later grow happens to
		// place there, attributing damage to a sector the fault never touched.
		// The handle's behaviour is the correct one and is now the only one.
		dropFaultMarksAbove(f, size)
		return nil
	}
	if d.wouldExceedLocked(int64(len(f.data)), size) {
		return enospc("truncate", path)
	}
	grown := make([]byte, size)
	copy(grown, f.data)
	f.data = grown
	return nil
}

// dirSyncArm is ONE one-shot, path-keyed arm of the directory-fsync fault. Both
// directory-fsync entry points ([Disk.DirSync] and [Disk.ParentDirSync])
// hold one and consult it through the same body, so the arming, the matching,
// the one-shot disarm and the failure effects are written once and cannot drift
// between them (rmp #2537).
//
// It draws NOTHING from the seed: the trigger is a pure function of the path,
// exactly like [Disk.ArmSyncFaultAt]'s ordinal, so arming one never perturbs
// the reproducible torn-write/Sync fault stream. Its zero value is disarmed.
type dirSyncArm struct {
	// path is the key this arm fires on: a directory for the DirSync arm, a
	// child path for the ParentDirSync arm. Empty means disarmed.
	path  string
	armed bool
}

// arm keys the arm on path, or disarms it when path is empty.
func (a *dirSyncArm) arm(path string) {
	a.path = path
	a.armed = path != ""
}

// fire reports whether this arm selects key, and disarms when it does — the
// ONE-SHOT rule. An empty key never matches, so an entry point that has no such
// key (DirSync has no child path) can pass "" and be sure the other arm stays
// out of its way.
func (a *dirSyncArm) fire(key string) bool {
	if !a.armed || key == "" || a.path != key {
		return false
	}
	a.path = ""
	a.armed = false
	return true
}

// ArmDirSyncFaultForPath arms a ONE-SHOT durability fault on [Disk.DirSync]:
// the next directory fsync of dir returns [ErrFault] and makes NO dirent
// durable, then the arm clears so no further directory fsync is affected. An
// empty dir disarms. [Disk.DirSyncFaultCount] reports how many times a
// directory-fsync fault has fired.
//
// Because a [Disk.ParentDirSync] of a child of dir IS an fsync of dir, it
// fires for that call too; the converse does not hold, since
// [Disk.ArmParentDirSyncFaultForPath] names one specific child (see the field
// docs on [Disk] for why the two keys stay distinct).
//
// It is the arm the snapshot publish protocol's directory fsyncs need. Audit
// finding F3 named four error branches that no fault could reach; this arm
// reaches the two on the full publish path — store/snapshot/full.go's staging
// fsync in writeCaptureCore and its indexes/ fsync in writeCapturedIndexes —
// through a real checkpoint. The remaining two (writer.go's legacy CSR staging
// fsync and indexes.go's standalone index writer) bind the OS backend at their
// entry points, so no in-memory disk can reach them however it is faulted; they
// are driven from inside store/snapshot instead.
//
// The staging fsync is the one that matters most: it is the LAST durability gate
// before the archive and publish renames, so it must RemoveAll the staging tree
// and abort rather than publish a directory whose dirents never reached stable
// storage. It draws nothing from the seed, so arming never perturbs the
// reproducible fault stream, and must be called from the controlling goroutine
// before the operation that will trigger it.
func (d *Disk) ArmDirSyncFaultForPath(dir string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dirSyncFault.arm(dir)
}

// ArmParentDirSyncFaultForPath arms a ONE-SHOT durability fault on
// [Disk.ParentDirSync]: the next call whose childPath equals childPath
// returns [ErrFault] and makes NO dirent durable, then the arm clears so no
// further ParentDirSync is affected. An empty childPath disarms.
//
// It is the same primitive as [Disk.ArmDirSyncFaultForPath] — one directory
// fsync, one shared body, one fire count — differing only in being keyed on the
// exact childPath rather than on the directory, so it targets a specific fsync
// robustly where several fsyncs of the SAME parent directory occur in one
// operation (see the field docs on [Disk]). It models, for example, the
// post-rename parent-directory fsync of the WAL control file failing inside a
// checkpoint ([wal.Writer.MarkCheckpoint]): that failure must fail the
// checkpoint while the log — and any snapshot published before it — stays
// intact and recoverable. It draws nothing from the seed, so arming
// never perturbs the reproducible fault stream, and must be called from the
// controlling goroutine before the operation that will trigger it.
func (d *Disk) ArmParentDirSyncFaultForPath(childPath string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.parentDirSyncFault.arm(childPath)
}

// DirSyncFaultCount returns how many armed directory-fsync faults actually fired
// since the disk was created, counting both entry points ([Disk.DirSync] and
// [Disk.ParentDirSync]) because they are one primitive. It is the reachability
// observable a non-vacuity gate reads to prove an armed fault really bit rather
// than being silently ignored because its path never matched.
func (d *Disk) DirSyncFaultCount() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dirSyncFaults
}

// DirSync makes every dirent in directory dir durable: it is the in-memory
// analogue of fsync(2) on a directory descriptor. The snapshot/csrfile publish
// protocol calls it on the staging directory before the publish rename and on
// the parent directory after it; only after DirSync does a freshly created or
// renamed name survive a [Disk.Crash]. A DirSync of a directory with no
// entries is a harmless no-op (it models fsync of an empty directory).
//
// When a one-shot fault is armed for dir ([Disk.ArmDirSyncFaultForPath]) it
// returns [ErrFault] and durabilises NOTHING.
//
// When a gate is armed for dir ([Disk.ArmDirSyncGateForPath]) and the fsync
// succeeds, the call parks after the dirents are durable — outside the disk
// lock — until the gate is released, and then returns nil.
func (d *Disk) DirSync(dir string) error {
	d.mu.Lock()
	err := d.dirSyncLocked(dir, "")
	var gate *SyncGate
	if err == nil && d.dirSyncGate != nil && d.dirSyncGatePath == dir {
		gate = d.dirSyncGate
		d.dirSyncGate = nil
		d.dirSyncGatePath = ""
	}
	d.mu.Unlock()
	if gate != nil {
		gate.reach()
		<-gate.release
	}
	return err
}

// ArmDirSyncGateForPath arms a ONE-SHOT rendezvous on the next SUCCESSFUL
// [Disk.DirSync] of dir and returns the gate. That call completes its
// durability work first — every dirent in dir is durable — and then blocks,
// with the disk lock released, until [SyncGate.Release]. An empty dir disarms
// and returns nil; a DirSync that fails through an armed fault does not consume
// the gate. [Disk.ParentDirSync] never fires it.
//
// It is the timing counterpart of [Disk.ArmDirSyncFaultForPath]: it lets a
// scenario crash the host AFTER the snapshot publish's staging fsync and BEFORE
// its archive and publish renames, which is the one window in which
// [Disk.CrashHost]'s directory-revocation pass alone decides the outcome —
// the staged files' dirents and data are durable, so only the never-fsync'd
// staging directory's own dirent is left to revoke (rmp #3064).
//
// It draws nothing from the seed, so arming never perturbs the reproducible
// fault stream, and must be called from the controlling goroutine before the
// operation that will trigger it.
func (d *Disk) ArmDirSyncGateForPath(dir string) *SyncGate {
	d.mu.Lock()
	defer d.mu.Unlock()
	if dir == "" {
		d.dirSyncGate = nil
		d.dirSyncGatePath = ""
		return nil
	}
	g := &SyncGate{reached: make(chan struct{}), release: make(chan struct{})}
	d.dirSyncGate = g
	d.dirSyncGatePath = dir
	return g
}

// ParentDirSync makes the dirent of childPath durable by fsyncing its parent
// directory. It is the analogue of the post-rename parent-directory fsync the
// publish protocols issue.
//
// It faults when a one-shot arm is set for this exact childPath
// ([Disk.ArmParentDirSyncFaultForPath]) OR for the parent directory it is
// about to fsync ([Disk.ArmDirSyncFaultForPath]) — the same body decides
// both, since this call IS an fsync of that directory.
func (d *Disk) ParentDirSync(childPath string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dirSyncLocked(pathpkg.Dir(childPath), childPath)
}

// dirSyncLocked is the body of both directory fsyncs: dir is the directory, and child the path
// whose name the caller wants durable, or "". The caller holds d.mu.
//
// A failed one makes nothing durable. It moves no content on either path: a file with synced
// content and an unsynced name cannot be reached after a power failure.
func (d *Disk) dirSyncLocked(dir, child string) error {
	in := d.dirs[pathpkg.Clean(dir)]
	if d.dirSyncFault.fire(dir) || d.parentDirSyncFault.fire(child) {
		d.dirSyncFaults++
		if d.dirFaultLoses && in != nil {
			d.loseNamesLocked(in)
		}
		return ErrFault
	}
	if in != nil {
		d.syncNamesLocked(in)
	}
	return nil
}

// Crash is an alias for [Disk.CrashHost], the STRONGER of the two crash
// models. Every scenario that has not consciously chosen otherwise therefore
// gets power-failure semantics, in which unsynced data is lost; a scenario that
// genuinely means SIGKILL calls [Disk.CrashProcess] and says so.
func (d *Disk) Crash() { d.CrashHost() }

// CrashProcess models a SIGKILL of the process (kill -9). The process dies; the
// kernel does not. Everything the process had already handed the kernel — every
// byte accepted by a write(2) and every directory entry created by a
// create(2)/rename(2)/unlink(2) — is still there for the next process to read,
// whether or not it was ever fsync'd. CrashProcess therefore discards NOTHING:
// no data revert, no dirent revocation, no rename rollback.
//
// CrashHost and CrashProcess are separate primitives so a scenario states
// which event it means (rmp #2535).
//
// Pending renames stay pending: their dirents are in the page cache but not on
// stable storage, so a LATER [Disk.CrashHost] can still lose them.
func (d *Disk) CrashProcess() {
	d.incarnation.Lock()
	defer d.incarnation.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.lastCrashKind = CrashKindProcess
	d.lastCrashDiscardedBytes = 0
	d.lastCrashTornSectors = 0
	// Every file descriptor the dead process held is gone with it (rmp #2544).
	d.crashGen++
	// The changes of names stay pending, but the shape observables still report what this
	// crash SAW, so a gate can prove it landed inside a publish window.
	d.crashPendingRenames = d.countPendingLocked(nameRenamed)
	d.crashPendingRemoves = d.countPendingLocked(nameRemoved)
	d.crashRolledBackRenames = 0
	d.crashRestoredRemoves = 0
	// hostCrashGen is deliberately NOT bumped: an fsync already issued to the
	// kernel completes even though the process that issued it is gone.
}

// CrashHost models a host crash — power failure, hard reset, hypervisor kill.
// Nothing that had not reached stable storage survives. It is the model
// [Disk.Crash] applies, and it has two halves that must agree with each other.
//
// # Data
//
// Every file reverts to its durable image: the bytes covered by a
// [FileHandle.Sync] that returned nil, and nothing else. A successful
// write(2) carries no durability whatever — Linux write(2) NOTES: "A successful
// return from write() does not make any guarantee that data has been committed
// to disk… The only way to be sure is to call fsync(2)" — and POSIX reaches
// durability solely through Successfully Transferred, i.e. via
// fsync/fdatasync/O_SYNC. Until rmp #2535 the model kept every byte ever
// written, which granted data the guarantee RocksDB's file abstraction reserves
// for Flush() ("should survive a process crash") while revoking names as if
// power had been lost — an internal contradiction no real event has, and one
// that made every "the commit was acked, so the bytes are recovered" assertion
// pass irrespective of any fsync.
//
// [Disk.LastCrashDiscardedBytes] reports how much this crash actually threw
// away, which is the non-vacuity observable an oracle needs to prove it was
// tested at all.
//
// # Names
//
// A change of a name that no fsync of its directory covered may be there or not: which are is
// drawn from the seed, within the rules of names.go and the outcomes of outcomes.go. A rename
// leaves the new name or the old one, never neither; a removed name may come back. A name whose
// directory is lost is lost with it. [Disk.ArmRenameRollbackForPath] and
// [Disk.ArmRemoveRollbackForPath] pin a change to be lost.
//
// # Fsyncs in flight
//
// An fsync that has not returned may have made any part of its file durable
// ([OutcomePartialSync]).
//
// CrashHost mutates the Disk in place. It may run while another goroutine is
// parked inside a gated [FileHandle.Sync]: that is the phantom-commit window,
// and the
// generation stamp on the in-flight fsync (see [Disk.completeSync]) is what
// stops the parked call from re-hardening bytes this crash has just discarded.
func (d *Disk) CrashHost() {
	d.incarnation.Lock()
	defer d.incarnation.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.tearInFlightLocked()
	d.crashHostLocked()
}

// crashHostLocked is the body of [Disk.CrashHost]; the caller holds
// d.incarnation exclusively and d.mu.
func (d *Disk) crashHostLocked() {
	d.lastCrashKind = CrashKindHost
	d.lastCrashTornSectors = 0
	// Invalidate every fsync currently in flight before anything else: the power
	// went out with the write-back incomplete.
	d.hostCrashGen++
	// And every open file descriptor with it (rmp #2544).
	d.crashGen++
	d.crashNamesLocked()
	// Revert the DATA of every file whose name survived. Reverting is idempotent,
	// so a file reachable under two names (a rolled-back rename restores the
	// same inode under its old name) is safe to visit twice.
	var discarded int64
	for _, f := range d.files {
		discarded += f.revertToDurable()
	}
	d.lastCrashDiscardedBytes = discarded
}

// baseName returns the final path element, for the synthetic [fs.FileInfo].
func baseName(p string) string { return pathpkg.Base(p) }

// isRootLevel reports whether p sits at the filesystem root (its parent is "."
// or "/" or itself). Root-level names are treated as durably linked on creation.
//
// # Why the exemption exists, and why it is no longer a blind spot
//
// A file at the root has no parent directory that anything could fsync, so
// without the exemption its name could never become durable and every crash
// would revoke it. MEASURED: with isRootLevel forced to false, 16 tests fail for
// exactly that reason. The exemption is therefore a necessity of the model, not
// a simplification of it — retiring it outright was tried and rejected.
//
// The exemption is a fidelity limit for callers: a name created at the root
// can never be lost by a crash, so a parent-directory fsync omitted for it is
// invisible. Place every file a test means to crash-check under a directory
// (rmp #2539, audit finding F5).
func isRootLevel(p string) bool {
	dir := pathpkg.Dir(p)
	return dir == "." || dir == "/" || dir == p
}

// simFileInfo is the minimal [fs.FileInfo] Disk.Stat returns: callers only
// consult existence, Size, and IsDir.
type simFileInfo struct {
	name string
	size int64
	dir  bool
}

func (fi simFileInfo) Name() string { return fi.name }
func (fi simFileInfo) Size() int64  { return fi.size }
func (fi simFileInfo) Mode() fs.FileMode {
	if fi.dir {
		return fs.ModeDir | 0o755
	}
	return 0o600
}
func (fi simFileInfo) ModTime() time.Time { return time.Time{} }
func (fi simFileInfo) IsDir() bool        { return fi.dir }
func (fi simFileInfo) Sys() any           { return nil }

// Exists reports whether a file is present at path.
func (d *Disk) Exists(path string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.files[path]; ok {
		return true
	}
	// Directories exist too, including empty ones (#2543). Before this, Exists
	// never saw a directory at all, so "the snapshot directory exists but is
	// incomplete" was not a state a scenario could observe.
	_, ok := d.dirs[path]
	return ok
}

// Snapshot returns an independent deep copy of every file's contents keyed by
// path. Mutating the returned maps or slices never affects the live
// filesystem, so a caller can capture disk state for comparison after a crash.
func (d *Disk) Snapshot() map[string][]byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string][]byte, len(d.files))
	for path, f := range d.files {
		cp := make([]byte, len(f.data))
		copy(cp, f.data)
		out[path] = cp
	}
	return out
}

// FileHandle is an open handle onto a [Disk] file. It implements the WAL
// file interface (io.Reader, io.Writer, io.Seeker, Sync, Truncate, Close) so it
// can substitute for *os.File.
//
// # Concurrency contract
//
// Every FileHandle method serialises on the disk's mutex, so concurrent calls
// never corrupt the disk, but the handle has ONE position shared by Read,
// Write and Seek, exactly like an *os.File: concurrent sequential I/O on one
// handle interleaves in scheduler order. Positional concurrent I/O goes through
// [PageFile].
type FileHandle struct {
	disk *Disk
	file *simFile
	path string
	pos  int64
	// crashGen is the disk's crash counter as it stood when this handle was
	// opened. A crash of either kind bumps the disk's, so a stale stamp means
	// this handle outlived the process that opened it (rmp #2544).
	crashGen uint64
	closed   bool
	// readOnly is true when the handle was opened with neither os.O_WRONLY nor
	// os.O_RDWR; Write then fails with EBADF, as on a real descriptor (rmp #2546).
	readOnly bool
}

// ErrCrashedDisk is returned by every [FileHandle] method whose handle was
// opened before a crash. It WRAPS [fs.ErrClosed], so code that already treats a
// closed handle as terminal keeps working unchanged, while errors.Is against
// this sentinel still tells a scenario author which of the two happened.
//
// It exists because the alternative was silent (rmp #2544). [Disk.CrashHost]
// drops entries from the name maps, but a handle holds its *simFile DIRECTLY, so
// a scenario that crashed while holding its own handle went on writing into an
// ORPHANED file. The bytes went nowhere, no error was returned, and the symptom
// presented as data missing from the engine — a false accusation pointing at the
// subject under test. Fail-stop beats silent discard: the author learns the
// handle is dead instead of debugging phantom data loss.
var ErrCrashedDisk = fmt.Errorf("simdisk: file handle was opened before a crash and did not survive it: %w", fs.ErrClosed)

// dead is [FileHandle.deadLocked] for a caller that does not already hold the
// disk lock.
func (h *FileHandle) dead() error {
	h.disk.mu.Lock()
	defer h.disk.mu.Unlock()
	return h.deadLocked()
}

// deadLocked reports whether this handle is unusable, and why. It must be called
// with d.mu held, because crashGen is disk state.
//
// The order matters: an explicitly closed handle reports fs.ErrClosed, because
// that is what the caller did; a handle killed by a crash reports the crash,
// because that is something the caller did NOT do and would otherwise have to
// infer from missing bytes.
func (h *FileHandle) deadLocked() error {
	if h.closed {
		return fs.ErrClosed
	}
	if h.crashGen != h.disk.crashGen {
		return ErrCrashedDisk
	}
	return nil
}

// Read copies up to len(p) bytes from the current position into p, advancing
// the position. It returns io.EOF when the position is at or past end of file.
func (h *FileHandle) Read(p []byte) (int, error) {
	h.disk.mu.Lock()
	defer h.disk.mu.Unlock()
	if err := h.deadLocked(); err != nil {
		return 0, err
	}
	if h.pos >= int64(len(h.file.data)) {
		return 0, io.EOF
	}
	n := copy(p, h.file.data[h.pos:])
	h.pos += int64(n)
	return n, nil
}

// Stat returns a minimal [fs.FileInfo] for the open handle, reporting the
// current file size. The snapshot index writer calls it to record the
// component's on-disk size in the manifest.
func (h *FileHandle) Stat() (fs.FileInfo, error) {
	h.disk.mu.Lock()
	defer h.disk.mu.Unlock()
	if err := h.deadLocked(); err != nil {
		return nil, err
	}
	return simFileInfo{name: baseName(h.path), size: int64(len(h.file.data))}, nil
}

// Write copies p to the file at the current position, growing the file as
// needed, and advances the position. Any byte written into a sector that the
// fault injector has marked faulted is corrupted deterministically (a single
// byte in that sector is flipped), modelling a torn or mis-directed write.
func (h *FileHandle) Write(p []byte) (int, error) {
	h.disk.mu.Lock()
	defer h.disk.mu.Unlock()
	// THE clause rmp #2544 exists for: without it these bytes landed in a simFile
	// no name reaches any more, and were discarded in silence.
	if err := h.deadLocked(); err != nil {
		return 0, err
	}
	if h.readOnly {
		// write(2) on a descriptor not open for writing: EBADF, wrapped exactly
		// as os.File.Write wraps it, so errors.Is(err, syscall.EBADF) holds here
		// as it does on a real disk.
		return 0, &fs.PathError{Op: "write", Path: h.path, Err: syscall.EBADF}
	}

	end := h.pos + int64(len(p))
	oldLen := int64(len(h.file.data))
	partial := false
	if end > oldLen {
		// Disk full. A partially-satisfiable write TRANSFERS THE BYTES THAT FIT
		// and reports ENOSPC alongside the short count — it does not refuse
		// wholesale.
		//
		// This matters because returning (0, ENOSPC) meant a partial record could
		// never exist, which made a torn trailing WAL frame — the single most
		// important crash state a write-ahead log must survive — unreachable by
		// any route (rmp #2541, audit finding F7).
		//
		// The SHORT COUNT WITH A NON-NIL ERROR is the exact shape os.File.Write
		// produces, and the shape is not optional: FileHandle is used as an
		// io.Writer, and io.Writer's contract is that "Write must return a
		// non-nil error if it returns n < len(p)". The task prescribed returning
		// the count with a NIL error, on the POSIX write(2) reading; that was
		// tried and REFUTED by a real caller in this tree — the CSV export path
		// in the io-roundtrip-fault scenario detected the short write and
		// reported "short write, want a typed ENOSPC error". POSIX describes the
		// syscall; os.File is the layer that maps it to Go, and it attaches
		// io.ErrShortWrite or the wrapped errno to every short count
		// (os/file.go, File.Write).
		//
		// The partial record is emergent either way, because the bytes that fit
		// are in the file before the error is returned.
		if held := h.file.held(); h.disk.wouldExceedLocked(held, end) {
			fits := h.disk.bytesThatFitLocked(held, h.pos)
			if fits <= 0 {
				return 0, enospc("write", h.path)
			}
			partial = true
			p = p[:fits]
			end = h.pos + fits
		}
		h.file.growTo(end)
	}
	h.file.mod = h.disk.tickLocked()
	// A write back into already-durable bytes makes the page cache and the
	// platter disagree, so the durable image must be pinned before the bytes
	// change. A pure append — the WAL's whole access pattern — takes the early
	// return inside preserveDurableBelow and copies nothing.
	h.file.preserveDurableBelow(h.pos)
	h.disk.keepOlderLocked(h.file, h.pos, end)
	copy(h.file.data[h.pos:end], p)
	h.file.setDirty(h.pos, end)
	h.file.rewritten(h.pos, end)

	// Decide, per touched sector, whether the write lands in a faulted sector
	// and corrupt it. Iterating sectors in ascending index keeps the draw
	// order deterministic.
	first := int(h.pos / sectorSize)
	last := int((end - 1) / sectorSize)
	for sec := first; sec <= last; sec++ {
		if !h.file.faulted[sec] && h.disk.seed.Bool(h.disk.faultRate) {
			h.file.faulted[sec] = true
		}
		if h.file.faulted[sec] {
			h.corruptSector(sec)
		}
	}
	// Count growing writes and, when this is the armed one, mark the tail as
	// torn so the next crash leaves it partial. The mark is taken AFTER the
	// bytes are in place, so the kept prefix is the real payload.
	if end > oldLen {
		h.disk.appendCount++
		if h.disk.tornAppendArmed && h.disk.appendCount == h.disk.tornAppendAt {
			h.disk.tornAppendArmed = false
			keep := h.disk.tornAppendKeep
			if keep < 0 {
				keep = 0
			}
			if n := end - h.pos; keep > n {
				keep = n
			}
			h.file.tornTailSet = true
			h.file.tornTailStart = h.pos
			h.file.tornTailKeep = keep
			h.file.tornTailEnd = end
		}
	}

	h.pos = end
	if partial {
		return len(p), enospc("write", h.path)
	}
	return len(p), nil
}

// Preallocate implements wal.Preallocator against the bound of [Disk.SetCapacity]: it fails
// with ENOSPC when a file grown to off+n would not fit, and holds the space for the file until
// a truncation or a crash.
func (h *FileHandle) Preallocate(off, n int64) error {
	h.disk.mu.Lock()
	defer h.disk.mu.Unlock()
	if err := h.deadLocked(); err != nil {
		return err
	}
	if h.disk.wouldExceedLocked(h.file.held(), off+n) {
		return enospc("fallocate", h.path)
	}
	h.file.allocated = max(h.file.allocated, off+n)
	return nil
}

// bytesThatFitLocked returns how many bytes a write starting at pos can still
// transfer before the disk budget is reached, given the file's current length.
// It is never negative. The caller holds disk.mu.
//
// A write may start BEYOND the current end of file (a seek past the end), in
// which case the hole it creates counts against the budget too, exactly as the
// allocation would on a real filesystem.
func (d *Disk) bytesThatFitLocked(oldLen, pos int64) int64 {
	if d.capacityBytes <= 0 || d.enospcOnSync {
		return 1<<62 - 1
	}
	// The write consumes budget only for the bytes it adds beyond oldLen.
	headroom := d.capacityBytes - (d.totalBytesLocked() - oldLen)
	// headroom is the largest length this file may reach; the write may fill up
	// to that, starting from pos.
	if fits := headroom - pos; fits > 0 {
		return fits
	}
	return 0
}

// corruptSector flips the first byte of the given sector deterministically.
// The caller holds disk.mu.
func (h *FileHandle) corruptSector(sec int) {
	off := sec * sectorSize
	if off < len(h.file.data) {
		// The flip can reach BELOW the durable watermark even when the write
		// itself did not: a write starting mid-sector still corrupts that
		// sector's FIRST byte, which an earlier Sync may already have made
		// durable. Pin the durable image before flipping, so the corruption is
		// what the live process sees and what a later Sync would harden — never
		// a retroactive edit of what is already on the platter.
		h.file.preserveDurableBelow(int64(off))
		h.file.data[off] ^= 0xFF
	}
}

// Seek repositions the handle per the standard io.Seeker whence values and
// returns the resulting absolute offset. A negative resulting offset is an
// error.
func (h *FileHandle) Seek(offset int64, whence int) (int64, error) {
	h.disk.mu.Lock()
	defer h.disk.mu.Unlock()
	if err := h.deadLocked(); err != nil {
		return 0, err
	}
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = h.pos + offset
	case io.SeekEnd:
		abs = int64(len(h.file.data)) + offset
	default:
		return 0, errors.New("simdisk: invalid whence")
	}
	if abs < 0 {
		return 0, errors.New("simdisk: negative seek offset")
	}
	h.pos = abs
	return abs, nil
}

// Truncate resizes the file to size bytes, zero-filling when growing and
// dropping fault marks for sectors that no longer exist.
func (h *FileHandle) Truncate(size int64) error {
	if size < 0 {
		return errors.New("simdisk: negative truncate size")
	}
	h.disk.mu.Lock()
	defer h.disk.mu.Unlock()
	if err := h.deadLocked(); err != nil {
		return err
	}
	h.file.allocated = 0
	if size <= int64(len(h.file.data)) {
		h.file.mod = h.disk.tickLocked()
		h.file.truncatePendingTo(size)
		h.file.data = h.file.data[:size]
	} else {
		if h.disk.wouldExceedLocked(int64(len(h.file.data)), size) {
			return enospc("truncate", h.path)
		}
		grown := make([]byte, size)
		copy(grown, h.file.data)
		h.file.data = grown
	}
	dropFaultMarksAbove(h.file, size)
	return nil
}

// dropFaultMarksAbove deletes the fault marks for sectors that no longer exist
// after a truncation to size. It is shared by [FileHandle.Truncate] and
// [Disk.TruncatePath] so the two cannot disagree about it again (F13, #2542).
func dropFaultMarksAbove(f *simFile, size int64) {
	lastSector := int((size - 1) / sectorSize)
	for sec := range f.faulted {
		if size == 0 || sec > lastSector {
			delete(f.faulted, sec)
		}
	}
}

// Sync fsyncs the file, granting durability to everything written before the
// call returns.
//
// # A failed fsync loses its pages, and a retry is a lie (rmp #2540, #4050)
//
// When Sync fails, every page of the file that was dirty is LOST: it reads as it was
// written, every later Sync RETURNS SUCCESS WITHOUT WRITING IT, and a host crash takes it
// away. Only writing the page again makes it dirty again. Later pages become durable as
// usual, so the durable image can have holes. disk_lost.go gives the sources and the rest
// of the rule: [Disk.EvictLost], [Disk.LostPages].
//
// A process that retries, or one that starts after it and reads the pages from the cache,
// takes for durable what a power failure removes. [TestSyncRetryAfterFailureLosesData]
// writes the first of these mistakes and observes the loss.
func (h *FileHandle) Sync() error {
	if err := h.dead(); err != nil {
		return err
	}
	gate, req, err := h.disk.syncOutcome(h.path, h.file)
	// Block on an armed gate with the disk lock RELEASED, so the rest of the disk
	// stays usable while this Sync is held. The outcome was already decided above
	// under the lock, so releasing it here selects the same result the ungated
	// call would have returned — the gate controls only WHEN this Sync returns.
	if gate != nil {
		// Announce that the leader is parked INSIDE the fsync, then hold it there.
		// The announcement must come before the wait, or the controlling goroutine
		// would block for a rendezvous that has already happened.
		gate.reach()
		<-gate.release
	}
	if err != nil {
		// A failed fsync advances nothing: the bytes it was carrying are still
		// only in the page cache, so a crash still loses them.
		//
		// Its dirty pages are lost: a retried fsync returns SUCCESS and does not
		// write them (disk_lost.go). Modelling the retry as a plain success would
		// make "retry the fsync once before poisoning" look safe under simulation
		// while being a data-loss bug in production (rmp #2540, audit finding F6).
		h.disk.markWritebackLost(h.file, req)
		return err
	}
	// The durability lands when the fsync RETURNS, not when it was issued. That
	// ordering is the whole point of the split: a host crash while this call was
	// parked means the fsync never completed, and completeSync then declines to
	// grant durability the platter never received.
	h.disk.completeSync(h.file, req)
	return nil
}

// syncRequest is the durability an in-flight Sync will grant if — and only if —
// it completes: the byte watermark captured when the fsync was issued, and the
// host-crash generation it was issued under.
type syncRequest struct {
	covers int64
	gen    uint64
}

// syncOutcome decides one Sync's result under the disk lock and reports whether
// that Sync is gated. It exists so [FileHandle.Sync] can block on a gate
// OUTSIDE the lock: holding d.mu across a rendezvous would wedge every other
// file operation on the disk, including the appends of the very committers a
// gated WAL leader is waiting for.
func (d *Disk) syncOutcome(path string, f *simFile) (*SyncGate, syncRequest, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	// Count this Sync first, so the ordinal a one-shot fault is armed against
	// (ArmSyncFaultAt) and the SyncCount observability surface both include it.
	d.syncCount++
	// One-shot rendezvous: claim the gate on its ordinal and disarm. It is
	// resolved by the caller after the lock is dropped.
	var gate *SyncGate
	if d.syncGate != nil && d.syncCount == d.syncGateAt {
		gate = d.syncGate
		d.syncGate = nil
	}
	// Capture what this fsync covers BEFORE the lock is released. Bytes a
	// concurrent committer appends while it runs belong to the next round.
	req := syncRequest{covers: int64(len(f.data)), gen: d.hostCrashGen}
	f.syncing++
	return gate, req, d.syncResultLocked(path)
}

// completeSync applies the durability an fsync granted by returning nil: it
// advances the file's durable watermark to the length the fsync covered.
//
// It declines when a [Disk.CrashHost] intervened between the fsync being
// issued and it completing. That is not a defensive check but the model itself —
// the machine lost power with the fsync in flight, so the write-back never
// happened, and the frames the caller was hardening are gone even though its
// Sync goes on to return nil. That combination (a nil Sync over a durable image
// that does not contain its bytes) is precisely the phantom-commit shape audit
// probe S1 constructed.
func (d *Disk) completeSync(f *simFile, req syncRequest) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.hostCrashGen != req.gen {
		return
	}
	f.syncing--
	if len(f.lost) > 0 {
		f.syncWithoutLost(req.covers)
		return
	}
	f.markSyncedTo(req.covers)
}

// markWritebackLost records that an fsync on f failed: its dirty pages are lost.
// The caller must not hold d.mu.
func (d *Disk) markWritebackLost(f *simFile, req syncRequest) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.hostCrashGen != req.gen {
		return // the machine went down in it
	}
	f.syncing--
	f.loseDirtyPages()
}

// syncResultLocked returns the outcome the arms select for the Sync just
// counted. The caller holds d.mu.
func (d *Disk) syncResultLocked(path string) error {
	// One-shot deterministic Sync fault: fire ErrFault on the armed ordinal
	// exactly once, then disarm. Checked before the ENOSPC gate and the seed
	// draw and drawing nothing from the seed, so it neither depends on nor
	// perturbs the probabilistic fault stream.
	if d.syncFaultArmed && d.syncCount == d.syncFaultAt {
		d.syncFaultArmed = false
		return ErrFault
	}
	if d.syncFaultPath != "" && d.syncFaultPath == path {
		d.syncFaultPath = ""
		return ErrFault
	}
	// Delayed-allocation disk-full: the bytes were buffered by Write but the
	// backing blocks cannot be allocated, so the out-of-space condition only
	// surfaces here at fsync. Checked before the seed draw and gated on a
	// non-zero capacity, so the default (capacity 0) Sync fault stream is
	// unchanged.
	if d.enospcOnSync && d.capacityBytes > 0 && d.totalBytesLocked() > d.capacityBytes {
		return enospc("fsync", path)
	}
	if d.seed.Bool(d.faultRate) {
		return ErrFault
	}
	return nil
}

// Close releases the handle. It is idempotent: a second Close is a no-op.
func (h *FileHandle) Close() error {
	// Deliberately NOT gated on [FileHandle.deadLocked]: closing a handle the
	// crash already killed is a no-op, not an error. Every caller closes with
	// `defer`, so returning ErrCrashedDisk here would turn the fail-stop of rmp
	// #2544 into a second, spurious failure on a path that is only cleaning up.
	h.closed = true
	return nil
}
