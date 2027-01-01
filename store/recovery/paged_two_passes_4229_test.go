package recovery_test

// paged_two_passes_4229_test.go — an open reads the log twice, and a third time only for more count deltas than it
// may keep (rmp #4229); a WRITE record of a node holds the changed words of its slot (rmp #4230). Layer: short.

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/recovery"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// readFS4229 counts the bytes read from the segments of a log.
type readFS4229 struct {
	faultfs.OSWALFS
	read *atomic.Int64
}

type readFile4229 struct {
	wal.WALFile
	read *atomic.Int64
}

func (f readFS4229) OpenFile(path string, flag int) (wal.WALFile, error) {
	file, err := f.OSWALFS.OpenFile(path, flag)
	if err != nil || !strings.Contains(path, filepath.Base(wal.SegmentDir("wal"))) {
		return file, err
	}
	return readFile4229{file, f.read}, nil
}

func (f readFile4229) Read(b []byte) (int, error) {
	n, err := f.WALFile.Read(b)
	f.read.Add(int64(n))
	return n, err
}

// TestOpenReadsTheLogTwice_4229: a crash image with a log tail that carries count deltas is opened several times. With
// the usual bound the open reads the bytes of the log twice, with none it reads them three times, and with a bound that
// the tail passes in its middle, too. The state, its counters included, is that of the last commit every time.
func TestOpenReadsTheLogTwice_4229(t *testing.T) {
	env := testfw.Begin(t)
	root := t.TempDir()
	live := filepath.Join(root, "live")
	o := mustOpenPaged(t, live, pagedOpts(0))
	w := newWorkload(o.Paged(), env.Rand().Uint64())
	log := o.Paged().Components().WAL
	for range 100 { // until a pass is told from the other reads
		w.run(t, 25)
		if log.InsertPos()-log.FPIHorizon() > 1<<20 {
			break
		}
	}
	img := filepath.Join(root, "img")
	crashCopy(t, live, img)
	closePaged(t, o)
	recs := scanWAL(t, img)
	cutZeros(t, img, recs)
	want := w.states[len(w.states)-1]
	size := int64(recs[len(recs)-1].end - redoFloor4229(t, img))
	if size < 1<<20 {
		t.Fatalf("a log tail of %d bytes is too short for the test", size)
	}
	for _, tc := range []struct {
		name   string
		limit  int64 // -1: the usual one
		passes int64
	}{{"usual bound", -1, 2}, {"no deltas kept", 0, 3}, {"bound in the middle", 8 << 10, 3}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(root, tc.name)
			copyDir(t, img, dir)
			ctx := t.Context()
			if tc.limit >= 0 {
				ctx = recovery.WithKeptDeltaBytes(ctx, tc.limit)
			}
			opts := pagedOpts(0)
			opts.AssertNotCopied = true // the check of a copy reads the log, too
			opts.WALFS = readFS4229{read: new(atomic.Int64)}
			r, err := openPagedStore(ctx, dir, opts)
			if err != nil {
				t.Fatal(err)
			}
			read := opts.WALFS.(readFS4229).read.Load()
			out := r.PagedRecovery()
			if out.Stats.CountReplays == 0 || out.Stats.CountReplays > out.Stats.Commits {
				t.Errorf("%d of %d commits replayed", out.Stats.CountReplays, out.Stats.Commits)
			}
			// Beside the passes: the first frame and the end of each segment, a buffer each.
			if passes := (read + size/2) / size; passes != tc.passes {
				t.Errorf("%d bytes read of a log tail of %d: %d passes, want %d", read, size, passes, tc.passes)
			}
			checkState(t, r, want)
			closePaged(t, r)
		})
	}
}

// redoFloor4229 returns the redo point of the store in dir.
func redoFloor4229(t *testing.T, dir string) uint64 {
	t.Helper()
	ctl, ok, err := wal.ReadControl(filepath.Join(dir, paged.WALFileName))
	if err != nil || !ok {
		t.Fatalf("control file: %v, %v", ok, err)
	}
	return ctl.CheckpointRedoPos
}

// slotPuts4230 returns the words that the PUT ops of the last WRITE record of node id hold in the log in dir, by their
// place in its slot; nil when the record holds the image of the page.
func slotPuts4230(t *testing.T, dir string, id uint64) map[int]uint64 {
	t.Helper()
	page, slot, ok := record.NodeLocation(id)
	if !ok {
		t.Fatalf("node %d", id)
	}
	log, err := wal.OpenLogWithOptions(filepath.Join(dir, paged.WALFileName), wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }() // reads only
	var words map[int]uint64
	for f := range log.Frames() {
		rv, err := wal.DecodeRecord(f.Payload)
		if err != nil {
			t.Fatal(err)
		}
		if rv.Type() != wal.RecWrite {
			continue
		}
		bc := rv.Blocks()
		for b, ok := bc.Next(); ok; b, ok = bc.Next() {
			if pagefile.FileKind(b.FileKind) != pagefile.FileKindNodes || b.PageNo != page {
				continue
			}
			words = map[int]uint64{}
			if b.Flags&wal.BlockImage != 0 {
				words = nil
				continue
			}
			c := wal.NewOpCursor(b.Ops, 0)
			for {
				op, more, err := c.Next()
				if err != nil {
					t.Fatal(err)
				}
				if !more {
					break
				}
				at := int(op.Offset) - record.NodeSlotOffset(slot)
				if op.Code != wal.OpPut || at < 0 || at%8 != 0 || at+len(op.Data) > record.NodeSlotBytes || len(op.Data)%8 != 0 {
					t.Fatalf("op %#x at %d of the slot, %d bytes: not a PUT of words of it", uint8(op.Code), at, len(op.Data))
				}
				for i := 0; i < len(op.Data); i += 8 {
					words[(at+i)/8] = binary.LittleEndian.Uint64(op.Data[i:])
				}
			}
		}
	}
	return words
}

// TestWriteLogsTheChangedSlotWords_4230: the WRITE record of a change of a node holds PUT ops for exactly the words of the slot
// that differ, with their new values, for bodies in the slot and in a run, and for one that moves between them. A
// store recovered from the log has every value.
func TestWriteLogsTheChangedSlotWords_4230(t *testing.T) {
	testfw.Begin(t)
	root := t.TempDir()
	live := filepath.Join(root, "live")
	o := mustOpenPaged(t, live, pagedOpts(0))
	g := o.Paged()
	hold := g.BeginRead() // purge changes slots, too
	ctx := t.Context()
	long := func(c string, n int) lpg.PropertyValue { return lpg.StringValue(strings.Repeat(c, n)) }
	var id uint64
	set := func(key string, v lpg.PropertyValue) {
		t.Helper()
		if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error { return tx.SetNodeProperty(ctx, id, key, v) }); err != nil {
			t.Fatal(err)
		}
	}
	slotNow := func() (w [record.NodeSlotWords]uint64) {
		if _, err := g.Components().Nodes.ReadSlot(ctx, id, &w); err != nil {
			t.Fatal(err)
		}
		return w
	}
	if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) (err error) {
		id, _, err = tx.CreateKeyedNode(ctx, "n", []string{"A"}, []paged.Property{{Key: "s", Value: lpg.Int64Value(1)}, {Key: "v", Value: lpg.Int64Value(1)}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	set("v", lpg.Int64Value(2)) // the page has had its image after the redo point now
	last := map[string]lpg.PropertyValue{}
	for i, step := range []struct {
		key  string
		v    lpg.PropertyValue
		most int // words that may differ
	}{
		{"v", lpg.Int64Value(3), 6}, // the header and the value
		{"v", lpg.Int64Value(1 << 40), record.NodeSlotWords},
		{"s", long("a", 300), record.NodeSlotWords}, // to a run
		{"s", long("b", 300), 6},                    // in the run: the slot keeps its descriptor
		{"v", lpg.Int64Value(4), 8},
		{"s", lpg.Int64Value(5), record.NodeSlotWords}, // back to the slot
	} {
		before := slotNow()
		set(step.key, step.v)
		last[step.key] = step.v
		after := slotNow()
		if err := g.Components().WAL.SyncCtx(ctx); err != nil {
			t.Fatal(err)
		}
		words := slotPuts4230(t, live, id)
		n := 0
		for i := range after {
			v, logged := words[i]
			if differs := before[i] != after[i]; logged != differs || logged && v != after[i] {
				t.Errorf("step %d, word %d: %#x to %#x, logged %v as %#x", i, i, before[i], after[i], logged, v)
			}
			if logged {
				n++
			}
		}
		if n == 0 || n > step.most {
			t.Errorf("step %d: %d words logged, want 1 to %d", i, n, step.most)
		}
	}
	want := slotNow()
	img := filepath.Join(root, "img")
	crashCopy(t, live, img)
	g.EndRead(hold)
	closePaged(t, o)

	r := mustOpenPaged(t, img, pagedOpts(0))
	got := r.Paged()
	var w [record.NodeSlotWords]uint64
	if _, err := got.Components().Nodes.ReadSlot(ctx, id, &w); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(w[3:], want[3:]) { // the first three are the header, which purge changes meanwhile
		t.Errorf("the slot after recovery is %x, want %x", w, want)
	}
	if err := got.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		for key, v := range last {
			p, ok, err := tx.View().NodePropertyOf(ctx, graph.NodeID(id), key)
			if err != nil || !ok || fmtValue(p) != fmtValue(v) {
				t.Errorf("%s after recovery is %s, %v, %v, want %s", key, fmtValue(p), ok, err, fmtValue(v))
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	closePaged(t, r)
}

// errRead4229 is what the device of [brokenFS4229] answers.
var errRead4229 = errors.New("input/output error of the test")

// brokenFS4229 fails one open or read of the segments of a log, the one with the number at, counted from 1.
type brokenFS4229 struct {
	faultfs.OSWALFS
	seen *atomic.Int64
	at   int64
}

type brokenFile4229 struct {
	wal.WALFile
	fs brokenFS4229
}

func (f brokenFS4229) step() error {
	if f.seen.Add(1) == f.at {
		return errRead4229
	}
	return nil
}

func (f brokenFS4229) OpenFile(path string, flag int) (wal.WALFile, error) {
	if !strings.Contains(path, filepath.Base(wal.SegmentDir("wal"))) {
		return f.OSWALFS.OpenFile(path, flag)
	}
	if err := f.step(); err != nil {
		return nil, err
	}
	file, err := f.OSWALFS.OpenFile(path, flag)
	if err != nil {
		return nil, err
	}
	return brokenFile4229{file, f}, nil
}

func (f brokenFile4229) Read(b []byte) (int, error) {
	if err := f.fs.step(); err != nil {
		return 0, err
	}
	return f.WALFile.Read(b)
}

// TestReadErrorOfTheThirdPass_4229: a device that refuses an open or a read of the log while recovery reads it once more
// for the count deltas is not taken for damage, as in the passes before ([TestReadErrorOfTheLogIsNoDamage] of
// graph/lpg/paged). The open returns the error, or is whole, and the next open has every commit.
func TestReadErrorOfTheThirdPass_4229(t *testing.T) {
	env := testfw.Begin(t)
	root := t.TempDir()
	live := filepath.Join(root, "live")
	o := mustOpenPaged(t, live, pagedOpts(0))
	w := newWorkload(o.Paged(), env.Rand().Uint64())
	w.run(t, 6)
	img := filepath.Join(root, "img")
	crashCopy(t, live, img)
	closePaged(t, o)
	want := w.states[len(w.states)-1]
	ctx := recovery.WithKeptDeltaBytes(t.Context(), 0)
	third := 0
	for n := int64(1); ; n++ {
		dir := filepath.Join(root, "s")
		copyDir(t, img, dir)
		opts := pagedOpts(0)
		opts.AssertNotCopied = true
		fs := brokenFS4229{seen: new(atomic.Int64), at: n}
		opts.WALFS = fs
		r, err := openPagedStore(ctx, dir, opts)
		if err != nil {
			var damage *wal.LogDamageError
			if errors.Is(err, recovery.ErrPagedCorrupt) || errors.As(err, &damage) || !errors.Is(err, errRead4229) {
				t.Errorf("read %d failed: %v", n, err)
			}
			if strings.Contains(err.Error(), "read the log again") {
				third++
			}
			opts.WALFS = nil
			if r, err = openPagedStore(t.Context(), dir, opts); err != nil {
				t.Fatalf("the open after the failed read %d: %v", n, err)
			}
		}
		met := fs.seen.Load() >= n
		checkState(t, r, want)
		closePaged(t, r)
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		if !met {
			break
		}
	}
	if third == 0 {
		t.Error("no fault met the third pass")
	}
}
