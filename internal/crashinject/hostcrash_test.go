package crashinject_test

// hostcrash_test.go — the crash of the host, a power loss (rmp #3698).
//
// The other scenarios of this package kill a process, after which the operating system
// still writes what the process gave it. Here the store runs in this process on
// internal/testfw/simdisk, a disk that forgets at a crash every byte and every name no
// completed fsync covers. Each scenario stops the store at one filesystem operation of a
// commit, of the switch to a new log segment or of a checkpoint, before the operation
// takes effect, crashes the host, recovers, and holds the store to what it acknowledged:
//
//   - durability: every acknowledged commit is present;
//   - atomicity: a commit is present whole or not at all, and at most the one in flight is
//     present without an acknowledgement.
//
// The storetest epilogue then checks the store with storecheck. internal/testfw/battery/crash
// crashes the host at random operations; these scenarios name the operation and fail when
// they do not reach it. They need no build tag.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

const (
	hostCommits    = 12        // the commits before the one, or the checkpoint, that is stopped
	hostSmallValue = 512       // bytes of a value where the size of the log does not matter
	hostLargeValue = 512 << 10 // bytes of a value that fills a log segment
	hostTimeout    = 2 * time.Minute
)

// errHostDown is the error of every operation after the crash point.
var errHostDown = errors.New("crashinject: the host is down")

// hostOp reports whether an operation is the one a scenario waits for.
type hostOp func(h *hostStore, op faultfs.Op) bool

func onWAL(kind faultfs.Kind) hostOp {
	return func(h *hostStore, op faultfs.Op) bool {
		return op.Kind == kind && strings.HasPrefix(op.Path, h.walBase+".")
	}
}

func onPages(kind faultfs.Kind) hostOp {
	return func(h *hostStore, op faultfs.Op) bool {
		return op.Kind == kind && strings.HasPrefix(op.Path, filepath.Join(h.s.Dir(), pagefile.PagesDir))
	}
}

func onSegment(kind faultfs.Kind, no uint64) hostOp {
	return func(h *hostStore, op faultfs.Op) bool {
		return op.Kind == kind && op.Path == wal.SegmentPath(h.walBase, no)
	}
}

// onControlRename is the rename that publishes a new control file.
func onControlRename(h *hostStore, op faultfs.Op) bool {
	return op.Kind == faultfs.KindRename && strings.HasPrefix(op.Path, wal.ControlPath(h.walBase))
}

// onFullSegment is an fsync of the first segment once it has its full size: the switch to
// the second one follows, or is this fsync.
func onFullSegment(h *hostStore, op faultfs.Op) bool {
	return onSegment(faultfs.KindSync, 1)(h, op) && h.segmentSize(1) >= wal.DefaultSegmentSize
}

// onSecondSegmentFrame is the first write of a frame to the second segment, after its
// header.
func onSecondSegmentFrame(h *hostStore, op faultfs.Op) bool {
	return onSegment(faultfs.KindWrite, 2)(h, op) && op.Off > 0
}

// hostStore is a store whose host can go down at a chosen operation, with the commits it
// acknowledged. The commits come from one goroutine.
type hostStore struct {
	s         *storetest.Store[string, int64]
	walBase   string
	valueSize int
	acked     int // commits 0 to acked-1 are acknowledged
	tried     int

	mu   sync.Mutex
	wait []hostOp // the operations to see before the host goes down, in order
	down bool
}

func openHostStore(t *testing.T, env *testfw.Env, valueSize int) *hostStore {
	t.Helper()
	s := storetest.Open[string, int64](t, env, storetest.WithBackend(storetest.BackendSim),
		storetest.WithTune(func(o *paged.Options) {
			// Only the test starts a checkpoint.
			o.CheckpointWALBytes, o.CheckpointInterval = 1<<30, time.Hour
			// Room for the large values, whatever was drawn.
			o.MemoryBudgetBytes, o.WALBufferBytes = 0, wal.MinBufferBytes
		}))
	h := &hostStore{s: s, walBase: filepath.Join(s.Dir(), paged.WALFileName), valueSize: valueSize}
	s.Faults().FailOn(h.check)
	return h
}

// check is the faultfs FailOn function: it runs before the operation reaches the disk.
func (h *hostStore) check(op faultfs.Op) error {
	if op.Kind == faultfs.KindClose {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.down && len(h.wait) > 0 && h.wait[0](h, op) {
		h.wait = h.wait[1:]
		h.down = len(h.wait) == 0
		if h.down && op.Kind == faultfs.KindSync {
			h.s.Disk().SyncBegun(op.Path)
		}
	}
	if h.down {
		return errHostDown
	}
	return nil
}

// stopAt takes the host down at the last of ops, once the others were seen in their order.
func (h *hostStore) stopAt(ops ...hostOp) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.wait = ops
}

func (h *hostStore) isDown() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.down
}

func (h *hostStore) segmentSize(no uint64) int64 {
	info, err := h.s.Disk().Stat(wal.SegmentPath(h.walBase, no))
	if err != nil {
		return 0
	}
	return info.Size()
}

// unsyncedLog returns the bytes of the first two segments that a crash of the host changes. The
// sizes do not tell: the log is filled with zeros ahead of its end.
func (h *hostStore) unsyncedLog() int64 {
	var n int64
	for no := range uint64(2) {
		path := wal.SegmentPath(h.walBase, no+1)
		live, err := h.s.Disk().ReadFile(path)
		if err != nil {
			continue // not created
		}
		durable, _ := h.s.Disk().DurableImage(path)
		for i, b := range live {
			if i >= len(durable) && b != 0 || i < len(durable) && b != durable[i] {
				n++
			}
		}
	}
	return n
}

func hostKey(side string, i int) string { return fmt.Sprintf("%s-%d", side, i) }

// value is the value of commit i.
func (h *hostStore) value(i int) string {
	unit := fmt.Sprintf("commit %d ", i)
	return strings.Repeat(unit, h.valueSize/len(unit)+1)
}

// commit makes the next commit: two nodes, one with a value, and a relationship.
func (h *hostStore) commit(ctx context.Context) error {
	i := h.tried
	h.tried++
	err := h.s.Graph().Update(ctx, func(tx *paged.Tx[string, int64]) error {
		a, _, err := tx.CreateKeyedNode(ctx, hostKey("a", i), []string{"A"}, []paged.Property{{Key: "v", Value: lpg.StringValue(h.value(i))}})
		if err != nil {
			return err
		}
		b, _, err := tx.CreateKeyedNode(ctx, hostKey("b", i), []string{"B"}, nil)
		if err != nil {
			return err
		}
		_, err = tx.CreateRel(ctx, a, b, "R", int64(i), nil)
		return err
	})
	if err == nil {
		h.acked = h.tried
	}
	return err
}

// commits makes n commits that must succeed.
func (h *hostStore) commits(ctx context.Context, t *testing.T, n int) {
	t.Helper()
	for range n {
		if err := h.commit(ctx); err != nil {
			t.Fatalf("commit %d: %v", h.tried-1, err)
		}
	}
}

// fill commits until the first segment lacks less than two values.
func (h *hostStore) fill(ctx context.Context, t *testing.T) {
	t.Helper()
	for h.segmentSize(1) < wal.DefaultSegmentSize-2*int64(h.valueSize) {
		if h.tried > 2*int(wal.DefaultSegmentSize)/h.valueSize {
			t.Fatalf("%d commits, and the first segment has %d bytes", h.tried, h.segmentSize(1))
		}
		h.commits(ctx, t, 1)
	}
}

// commitUntilDown commits until the host is down.
func (h *hostStore) commitUntilDown(ctx context.Context, t *testing.T) {
	t.Helper()
	for range hostCommits {
		err := h.commit(ctx)
		if h.isDown() {
			return
		}
		if err != nil {
			t.Fatalf("commit %d: %v", h.tried-1, err)
		}
	}
	t.Fatalf("the scenario did not reach its operation in %d commits", hostCommits)
}

// crashAndRecover takes the power away, restores it and opens the store again.
func (h *hostStore) crashAndRecover(ctx context.Context, t *testing.T) {
	t.Helper()
	h.s.Crash(storetest.CrashHost)
	h.mu.Lock()
	h.down, h.wait = false, nil
	h.mu.Unlock()
	if err := h.s.Reopen(ctx); err != nil {
		t.Fatalf("recovery: %v", err)
	}
}

// verify returns what the recovered store has lost or shows in part.
func (h *hostStore) verify(ctx context.Context) error {
	g := h.s.Graph()
	snap := g.BeginRead()
	defer g.EndRead(snap)
	rv, ok := g.PagedView(snap).(*paged.ReadView[string, int64])
	if !ok {
		return fmt.Errorf("PagedView returned %T", g.PagedView(snap))
	}
	ids := map[string]graph.NodeID{}
	for id, key := range rv.Nodes(ctx) {
		ids[key] = id
	}
	if err := rv.Err(); err != nil {
		return err
	}
	whole := 0
	for i := range h.tried {
		a, okA := ids[hostKey("a", i)]
		b, okB := ids[hostKey("b", i)]
		if !okA && !okB {
			if i < h.acked {
				return fmt.Errorf("durability: commit %d is gone, %d were acknowledged", i, h.acked)
			}
			continue
		}
		if !okA || !okB {
			return fmt.Errorf("atomicity: commit %d has one of its two nodes", i)
		}
		v, _, err := rv.NodePropertyOf(ctx, a, "v")
		if err != nil {
			return err
		}
		if v != lpg.StringValue(h.value(i)) {
			return fmt.Errorf("atomicity: the value of commit %d differs", i)
		}
		rels, err := rv.RelsFrom(ctx, a)
		if err != nil {
			return err
		}
		if len(rels) != 1 || rels[0].Target != b || rels[0].Type != "R" {
			return fmt.Errorf("atomicity: the relationship of commit %d: %+v", i, rels)
		}
		whole++
	}
	if len(ids) != 2*whole {
		return fmt.Errorf("%d nodes, want the %d of %d commits", len(ids), 2*whole, whole)
	}
	if whole > h.acked+1 {
		return fmt.Errorf("%d commits, but %d were acknowledged and one was in flight", whole, h.acked)
	}
	n, err := rv.Size(ctx)
	if err == nil && n != uint64(whole) {
		err = fmt.Errorf("%d relationships, want %d", n, whole)
	}
	return err
}

// hostRun prepares a store, stops it at ops and returns when the host is down. Without ops
// it returns when the step is done and acknowledged.
type hostRun func(ctx context.Context, t *testing.T, h *hostStore, ops []hostOp)

// duringCommit stops a commit.
func duringCommit(ctx context.Context, t *testing.T, h *hostStore, ops []hostOp) {
	h.commits(ctx, t, hostCommits)
	if len(ops) == 0 {
		return
	}
	h.stopAt(ops...)
	h.commitUntilDown(ctx, t)
}

// duringRotation stops the commits that switch the log to its second segment.
func duringRotation(ctx context.Context, t *testing.T, h *hostStore, ops []hostOp) {
	h.fill(ctx, t)
	if len(ops) == 0 {
		h.rotate(ctx, t)
		return
	}
	h.stopAt(ops...)
	h.commitUntilDown(ctx, t)
}

// duringCheckpoint stops a checkpoint.
func duringCheckpoint(ctx context.Context, t *testing.T, h *hostStore, ops []hostOp) {
	h.commits(ctx, t, hostCommits)
	if len(ops) == 0 {
		if err := h.s.Graph().Components().Checkpoint.TriggerCtx(ctx); err != nil {
			t.Fatalf("checkpoint: %v", err)
		}
		return
	}
	h.stopAt(ops...)
	h.checkpointDown(ctx, t)
}

// duringReclaim stops a checkpoint that removes the first segment.
func duringReclaim(ctx context.Context, t *testing.T, h *hostStore, ops []hostOp) {
	h.fill(ctx, t)
	h.rotate(ctx, t)
	h.stopAt(ops...)
	h.checkpointDown(ctx, t)
}

// rotate commits until the log has the frames of a commit in its second segment.
func (h *hostStore) rotate(ctx context.Context, t *testing.T) {
	t.Helper()
	for range hostCommits {
		h.commits(ctx, t, 1)
		if h.segmentSize(2) > hostSmallValue { // more than its header
			return
		}
	}
	t.Fatalf("the log did not reach its second segment in %d commits", hostCommits)
}

func (h *hostStore) checkpointDown(ctx context.Context, t *testing.T) {
	t.Helper()
	err := h.s.Graph().Components().Checkpoint.TriggerCtx(ctx)
	if !h.isDown() {
		t.Fatalf("the checkpoint did not reach the operation of the scenario (%v)", err)
	}
	if err == nil {
		t.Fatal("the checkpoint succeeded on a host that is down")
	}
}

// TestHostCrash runs the scenarios. After the recovery each store takes one more commit,
// and a second power loss must keep that one too.
func TestHostCrash(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		name  string
		run   hostRun
		large bool
		loses bool // the log has bytes written and not synced at this operation
		ops   []hostOp
	}{
		{name: "commit/log write", run: duringCommit, ops: []hostOp{onWAL(faultfs.KindWrite)}},
		{name: "commit/log fsync", run: duringCommit, loses: true, ops: []hostOp{onWAL(faultfs.KindSync)}},
		{name: "commit/done", run: duringCommit},
		{name: "rotation/fsync of the full segment", run: duringRotation, large: true, loses: true, ops: []hostOp{onFullSegment}},
		{name: "rotation/first frame of the new segment", run: duringRotation, large: true, ops: []hostOp{onSecondSegmentFrame}},
		{name: "rotation/fsync of the new segment", run: duringRotation, large: true, loses: true, ops: []hostOp{onSecondSegmentFrame, onSegment(faultfs.KindSync, 2)}},
		{name: "rotation/name of the new segment", run: duringRotation, large: true, ops: []hostOp{onSegment(faultfs.KindSync, 2), onSegment(faultfs.KindSyncDir, 2)}},
		{name: "rotation/done", run: duringRotation, large: true},
		{name: "checkpoint/page write", run: duringCheckpoint, ops: []hostOp{onPages(faultfs.KindWrite)}},
		{name: "checkpoint/page fsync", run: duringCheckpoint, ops: []hostOp{onPages(faultfs.KindSync)}},
		{name: "checkpoint/fsync of its record", run: duringCheckpoint, loses: true, ops: []hostOp{onPages(faultfs.KindSync), onSegment(faultfs.KindSync, 1)}},
		{name: "checkpoint/rename of the control file", run: duringCheckpoint, ops: []hostOp{onControlRename}},
		{name: "checkpoint/name of the control file", run: duringCheckpoint, ops: []hostOp{onControlRename, onWAL(faultfs.KindSyncDir)}},
		{name: "checkpoint/done", run: duringCheckpoint},
		{name: "checkpoint/removal of a segment", run: duringReclaim, large: true, ops: []hostOp{onSegment(faultfs.KindRemove, 1)}},
		{name: "checkpoint/fsync of the removal", run: duringReclaim, large: true, ops: []hostOp{onSegment(faultfs.KindRemove, 1), onSegment(faultfs.KindSyncDir, 1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			ctx, cancel := context.WithTimeout(t.Context(), hostTimeout)
			defer cancel()
			size := hostSmallValue
			if tc.large {
				size = hostLargeValue
			}
			h := openHostStore(t, env, size)
			tc.run(ctx, t, h, tc.ops)
			if lost := h.unsyncedLog(); tc.loses && lost == 0 {
				t.Error("the crash loses nothing of the log: the scenario proves no durability")
			}
			h.crashAndRecover(ctx, t)
			if err := h.verify(ctx); err != nil {
				t.Fatalf("after the crash: %v", err)
			}
			h.tried, h.acked = h.present(ctx, t), h.present(ctx, t)
			h.commits(ctx, t, 1)
			h.crashAndRecover(ctx, t)
			if err := h.verify(ctx); err != nil {
				t.Fatalf("after a second crash: %v", err)
			}
			if err := h.s.Close(ctx); err != nil {
				t.Fatalf("close: %v", err)
			}
		})
	}
}

// present returns the number of commits the recovered store holds; the one that was in
// flight is one of them or not.
func (h *hostStore) present(ctx context.Context, t *testing.T) int {
	t.Helper()
	n, err := h.s.Graph().Size(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return int(n)
}

// TestHostCrashDetectsALostCommit: with fsyncs of the log that report success and write
// nothing, the same check finds the acknowledged commits gone; with true ones it does not.
func TestHostCrashDetectsALostCommit(t *testing.T) {
	testfw.Begin(t)
	for _, lie := range []bool{false, true} {
		t.Run(fmt.Sprintf("lie=%t", lie), func(t *testing.T) {
			env := testfw.Begin(t)
			ctx, cancel := context.WithTimeout(t.Context(), hostTimeout)
			defer cancel()
			h := openHostStore(t, env, hostSmallValue)
			var lying atomic.Bool
			lying.Store(lie)
			h.s.Faults().LieOnSync(func(path string) bool { return lying.Load() && strings.HasPrefix(path, h.walBase+".") })
			h.commits(ctx, t, hostCommits)
			h.s.Crash(storetest.CrashHost)
			lying.Store(false) // the recovered store is a true one again
			h.crashAndRecover(ctx, t)
			err := h.verify(ctx)
			if lost := err != nil && strings.Contains(err.Error(), "durability"); lost != lie {
				t.Errorf("lie=%t: verify = %v", lie, err)
			}
			if err := h.s.Close(ctx); err != nil {
				t.Fatalf("close: %v", err)
			}
		})
	}
}
