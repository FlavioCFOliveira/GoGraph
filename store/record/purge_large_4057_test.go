package record_test

// Purge of record versions with more chain pages than one record frees (rmp #4057): it takes
// steps, and whatever ends it between two of them, the next purge or open goes on.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

type (
	graph4057 = paged.Graph[int, int64]
	tx4057    = paged.Tx[int, int64]
)

const (
	values4057 = 24 // long values of a large version
	step4057   = 5  // chain pages that one purge record frees in these tests
)

func opts4057() *paged.Options {
	return &paged.Options{NoSync: true, PageCacheBytes: 32 << 20, Streams: 4, CheckpointInterval: time.Hour}
}

// long4057 returns n properties, each a chain of one or two whole pages filled with c.
func long4057(n int, c string) (ps []paged.Property) {
	for i := range n {
		ps = append(ps, paged.Property{Key: fmt.Sprint("p", i), Value: value.StringValue(strings.Repeat(c, pagefile.PageSize*(1+i%2)-1000))})
	}
	return ps
}

// open4057 opens the store in dir. Its purge takes steps, and calls hook, when it is not nil,
// from the first purge on.
func open4057(t *testing.T, dir string, hook func(at record.Step)) (*graph4057, *paged.Components) {
	t.Helper()
	return openWith4057(t, dir, opts4057(), hook)
}

func openWith4057(t *testing.T, dir string, o *paged.Options, hook func(at record.Step)) (*graph4057, *paged.Components) {
	t.Helper()
	c, err := paged.Assemble(t.Context(), dir, o)
	if err != nil {
		t.Fatal(err)
	}
	record.SetPurgeLimits(c.Dyn, step4057, 200)
	if hook != nil {
		record.SetOnStep(c.Dyn, func(at record.Step, _ uint64) { hook(at) })
	}
	if err := c.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	g, err := paged.New(c, paged.Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()})
	if err != nil {
		t.Fatal(err)
	}
	return g, c
}

// create4057 creates a store in dir and closes it.
func create4057(t *testing.T) (dir string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "s")
	o, err := store.OpenPagedCtx(t.Context(), dir, store.Options[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()}, opts4057())
	if err != nil {
		t.Fatal(err)
	}
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	return dir
}

func update4057(t *testing.T, g *graph4057, f func(tx *tx4057) error) {
	t.Helper()
	if err := g.Update(t.Context(), f); err != nil {
		t.Fatal(err)
	}
}

// purged4057 waits until purge has passed everything committed, and the reclaimer has freed
// what it holds.
func purged4057(t *testing.T, c *paged.Components) {
	t.Helper()
	for end := time.Now().Add(2 * time.Minute); ; time.Sleep(time.Millisecond) {
		if err := c.Purger.Err(); err != nil {
			t.Fatalf("purge stopped: %v", err)
		}
		if err := c.Reclaimer.Err(); err != nil {
			t.Fatalf("the reclaimer stopped: %v", err)
		}
		r := c.Reclaimer.Stats()
		// The undo pages of a large transaction are freed after its history is gone, a part in
		// each pass.
		if s := c.Purger.Stats(); s.History == 0 && s.PurgedThrough >= c.Clock.ReadTS() && r.Queued+r.Held == 0 && c.Undo.LiveUndoBytes() == 0 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("purge has not ended: %+v, %+v", c.Purger.Stats(), r)
		}
	}
}

// control4057 says which file the control file of the store in dir is.
func control4057(dir string) string {
	path := wal.ControlPath(filepath.Join(dir, "wal"))
	id, _, err := wal.OSIdentity{}.Identity(path)
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("%s, %+v", path, id)
}

// sound4057 checks the closed store in dir with cross references, and returns the number of
// RETIRED pages of props.bin that an open finds.
func sound4057(t *testing.T, dir, what string) uint64 {
	t.Helper()
	before := control4057(dir)
	rep, err := storecheck.Check(t.Context(), storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: dir}, storecheck.LevelCrossRef)
	if err != nil || !rep.OK() {
		t.Fatalf("%s: %v, %v", what, rep, err)
	}
	c, err := paged.Assemble(t.Context(), dir, opts4057())
	if err != nil {
		// Once, on a busy host, the control file of a store that the check had just found
		// sound was not there, and nobody knows why: say all there is to know.
		now := control4057(dir)
		entries, dirErr := os.ReadDir(dir)
		again, againErr := paged.Assemble(t.Context(), dir, opts4057())
		if againErr == nil {
			againErr = again.Close(t.Context())
		}
		t.Fatalf("%s: %v\ncontrol file before the check: %s\nnow: %s\nthe directory: %v, %v\na second open and close: %v",
			what, err, before, now, entries, dirErr, againErr)
	}
	defer func() {
		if err := c.Close(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	return c.Reclaimer.Stats().Recovered
}

// case4057 is a change that leaves a large version behind.
type case4057 struct {
	name string
	do   func(ctx context.Context, tx *tx4057, node, rel uint64) error
	// long is the number of long values the node and the relationship have after it.
	node, rel int
}

func cases4057() []case4057 {
	return []case4057{
		{"delete the node", func(ctx context.Context, tx *tx4057, node, _ uint64) error { return tx.DetachDeleteNode(ctx, node) }, 0, 0},
		{"replace every value of the node", func(ctx context.Context, tx *tx4057, node, _ uint64) error {
			return tx.SetNodeProperties(ctx, node, long4057(values4057, "b"))
		}, values4057, values4057},
		{"replace one value of the node", func(ctx context.Context, tx *tx4057, node, _ uint64) error {
			return tx.SetNodeProperty(ctx, node, "p3", value.Int64Value(1))
		}, values4057 - 1, values4057},
		{"delete the relationship", func(ctx context.Context, tx *tx4057, _, rel uint64) error { return tx.DeleteRel(ctx, rel) }, values4057, 0},
		{"replace every value of the relationship", func(ctx context.Context, tx *tx4057, _, rel uint64) error {
			return tx.SetRelProperties(ctx, rel, long4057(values4057, "b"))
		}, values4057, values4057},
	}
}

// build4057 creates a node and a relationship with long values.
func build4057(t *testing.T, g *graph4057) (node, rel uint64) {
	t.Helper()
	ctx := t.Context()
	update4057(t, g, func(tx *tx4057) (err error) {
		if node, err = tx.CreateNode(ctx, []string{"L"}, long4057(values4057, "a")); err != nil {
			return err
		}
		other, err := tx.CreateNode(ctx, nil, nil)
		if err != nil {
			return err
		}
		rel, err = tx.CreateRel(ctx, node, other, "T", 1, long4057(values4057, "a"))
		return err
	})
	return node, rel
}

// longValues4057 returns the number of long values of the node and of the relationship.
func longValues4057(t *testing.T, g *graph4057, node, rel uint64) (n, r int) {
	t.Helper()
	s := g.BeginRead()
	defer g.EndRead(s)
	v := g.PagedView(s).(*paged.ReadView[int, int64])
	count := func(m map[string]value.PropertyValue, err error) (n int) {
		if err != nil {
			return 0 // deleted
		}
		for _, p := range m {
			if x, ok := p.String(); ok && len(x) > 1000 && strings.Count(x, x[:1]) == len(x) {
				n++
			}
		}
		return n
	}
	return count(v.NodePropertiesOf(t.Context(), graph.NodeID(node))), count(v.RelPropertiesOf(t.Context(), rel))
}

func copy4057(t *testing.T, from string) (dir string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "s")
	if err := os.CopyFS(dir, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
	return dir
}

// crashes4057 calls each with a store as a crash leaves it: the files of base, which are as old
// as position from of the log, and the log of full up to the end of each record from there on.
func crashes4057(t *testing.T, base, full string, from int64, each func(dir string, i int, at int64)) (n int) {
	t.Helper()
	walDir := filepath.Join(full, "wal")
	lg, err := wal.OpenLogWithOptions(walDir, wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatal(err)
	}
	var ends []int64
	for f := range lg.Frames() {
		if pos := int64(f.Pos) + int64(wal.FrameSize(f)); pos > from {
			ends = append(ends, pos)
		}
	}
	if err := lg.TailError(); err != nil {
		t.Fatal(err)
	}
	seg, off := lg.TailSegment()
	last, end := wal.SegmentPath(walDir, seg), lg.TailOffset()
	b, err := os.ReadFile(last) //nolint:gosec // G304: a file of the test
	if err != nil {
		t.Fatal(err)
	}
	for i, at := range ends {
		dir := copy4057(t, base)
		cut := off - (end - at)
		if cut < 0 {
			t.Fatal("the records of the purge are in two segments")
		}
		if err := os.WriteFile(wal.SegmentPath(filepath.Join(dir, "wal"), seg), b[:cut], 0o600); err != nil { //nolint:gosec // G703: a copy in the directory of the test
			t.Fatal(err)
		}
		each(dir, i, at)
		if err := os.RemoveAll(filepath.Dir(dir)); err != nil {
			t.Fatal(err)
		}
	}
	return len(ends)
}

// TestLargeVersionPurgeCrash: a crash after any record of the purge of a large version, and a
// second crash after any record of the open that follows it, leave a store that the next open
// purges to the end: the values are right and every page is free.
func TestLargeVersionPurgeCrash(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, tc := range cases4057() {
		t.Run(tc.name, func(t *testing.T) {
			dir := create4057(t)
			var retires, frees atomic.Int64
			g, c := open4057(t, dir, func(at record.Step) {
				switch at {
				case record.StepRetire:
					retires.Add(1)
				case record.StepFree:
					frees.Add(1)
				}
			})
			node, rel := build4057(t, g)
			reader := g.BeginRead() // purge waits for it
			update4057(t, g, func(tx *tx4057) error { return tc.do(t.Context(), tx, node, rel) })
			if err := c.Checkpoint.RunOnce(t.Context()); err != nil {
				t.Fatal(err)
			}
			from := int64(c.WAL.InsertPos())
			base := copy4057(t, dir)
			g.EndRead(reader)
			purged4057(t, c)
			if err := c.WAL.Sync(); err != nil {
				t.Fatal(err)
			}
			full := copy4057(t, dir)
			if err := c.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			large := tc.node != values4057-1 // one value is freed in one record
			if large != (retires.Load() > 1) || large != (frees.Load() > 1) {
				t.Fatalf("%d records retired pages and %d freed them", retires.Load(), frees.Load())
			}
			finish := func(dir, what string) (c *paged.Components) {
				g, c := open4057(t, dir, nil)
				purged4057(t, c)
				if n, r := longValues4057(t, g, node, rel); n != tc.node || r != tc.rel {
					t.Errorf("%s: %d and %d long values, want %d and %d", what, n, r, tc.node, tc.rel)
				}
				return c
			}
			second := r.IntN(int(retires.Load()) + 3)
			n := crashes4057(t, base, full, from, func(crashed string, i int, at int64) {
				what := fmt.Sprintf("crash after record %d", i)
				again := copy4057(t, crashed)
				c := finish(crashed, what)
				if i == second {
					if err := c.WAL.Sync(); err != nil {
						t.Fatal(err)
					}
					full := copy4057(t, crashed)
					crashes4057(t, again, full, at, func(dir string, j int, _ int64) {
						what := fmt.Sprintf("%s, and after record %d of the open", what, j)
						c := finish(dir, what)
						if err := c.Close(t.Context()); err != nil {
							t.Fatal(err)
						}
						if n := sound4057(t, dir, what); n != 0 {
							t.Errorf("%s: %d pages stay RETIRED", what, n)
						}
					})
				}
				if err := c.Close(t.Context()); err != nil {
					t.Fatal(err)
				}
				if n := sound4057(t, crashed, what); n != 0 {
					t.Errorf("%s: %d pages stay RETIRED", what, n)
				}
			})
			t.Logf("%d records, %d retired and %d freed pages; second crash after record %d", n, retires.Load(), frees.Load(), second)
		})
	}
}

// TestLargeVersionPurgeInterrupted closes the store while purge is at each record of a large
// version, several times over: the checker finds a sound store each time, nothing that is still
// named is freed or handed out, and nothing is forgotten in the end.
func TestLargeVersionPurgeInterrupted(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	dir := create4057(t)
	g, c := open4057(t, dir, nil)
	node, rel := build4057(t, g)
	reader := g.BeginRead()
	update4057(t, g, func(tx *tx4057) error { return tx.SetNodeProperties(ctx, node, long4057(values4057, "b")) })
	stopAt := func(c **paged.Components, step record.Step, n int64) func(record.Step) {
		var seen atomic.Int64
		return func(at record.Step) {
			if at == step && seen.Add(1) == n {
				go (*c).Purger.Close() // ends the context of the purge that calls this
				time.Sleep(20 * time.Millisecond)
			}
		}
	}
	hook := stopAt(&c, record.StepRetire, 2)
	record.SetOnStep(c.Dyn, func(at record.Step, _ uint64) { hook(at) })
	g.EndRead(reader)
	time.Sleep(50 * time.Millisecond)
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
	for i, stop := range []struct {
		at record.Step
		n  int64
	}{{record.StepRetire, 3}, {record.StepRetire, 1}, {record.StepPurge, 1}, {record.StepFree, 1}, {record.StepFree, 3}} {
		what := fmt.Sprintf("open %d", i)
		retired := sound4057(t, dir, what)
		var next *paged.Components
		started := make(chan struct{})
		hook := stopAt(&next, stop.at, stop.n)
		g, c := open4057(t, dir, func(at record.Step) { <-started; hook(at) })
		next = c
		held := c.Reclaimer.Stats().Held
		if retired == 0 || held == 0 {
			t.Errorf("%s: %d pages RETIRED, %d held: the case proves nothing", what, retired, held)
		}
		// Purge waits in its first step: what is held stays, and new values take other pages.
		update4057(t, g, func(tx *tx4057) error { _, err := tx.CreateNode(ctx, nil, long4057(9, "c")); return err })
		time.Sleep(150 * time.Millisecond) // the reclaimer runs every 100 ms at least
		if r := c.Reclaimer.Stats(); i < 4 && r.Held != held {
			t.Errorf("%s: %d of %d held pages have gone before purge passed them", what, held-r.Held, held)
		}
		close(started)
		time.Sleep(100 * time.Millisecond)
		if n, r := longValues4057(t, g, node, rel); n != values4057 || r != values4057 {
			t.Errorf("%s: %d and %d long values", what, n, r)
		}
		if err := c.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}
	sound4057(t, dir, "before the last open")
	g, c = open4057(t, dir, nil)
	purged4057(t, c)
	if n, r := longValues4057(t, g, node, rel); n != values4057 || r != values4057 {
		t.Errorf("%d and %d long values", n, r)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if n := sound4057(t, dir, "in the end"); n != 0 {
		t.Errorf("%d pages stay RETIRED", n)
	}
}

// TestLargeVersionIDIsAnnounced: the id of a deleted node is free with the record that empties its
// slot. The allocator hears of it, also when the step after that record does not come to its end.
func TestLargeVersionIDIsAnnounced(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g, c := open4057(t, create4057(t), nil)
	node, _ := build4057(t, g)
	var once sync.Once
	record.SetOnStep(c.Dyn, func(at record.Step, _ uint64) {
		if at == record.StepFree {
			once.Do(func() {
				go c.Purger.Close() // ends the context of the purge that calls this
				time.Sleep(20 * time.Millisecond)
			})
		}
	})
	update4057(t, g, func(tx *tx4057) error { return tx.DetachDeleteNode(ctx, node) })
	for end := time.Now().Add(time.Minute); c.Purger.Stats().Running && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	// The first of the two large records of the transaction, the node or its relationship.
	if st := c.Purger.Stats(); st.Running || st.IDsReleased != 1 {
		t.Errorf("%d ids were announced, 1 is free; %+v", st.IDsReleased, st)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestLargeVersionPurgeAndTheNextWriter: two versions of one node are large, and the one above
// is committed, open while the one below is purged, or rolled back between two steps of it.
func TestLargeVersionPurgeAndTheNextWriter(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	for _, how := range []string{"committed", "open", "rolled back between the steps", "rolled back after the last step"} {
		t.Run(how, func(t *testing.T) {
			dir := create4057(t)
			g, c := open4057(t, dir, nil)
			node, rel := build4057(t, g)
			reader := g.BeginRead()
			set := func(ch string) func(tx *tx4057) error {
				return func(tx *tx4057) error { return tx.SetNodeProperties(ctx, node, long4057(values4057, ch)) }
			}
			update4057(t, g, set("b"))
			next, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := set("c")(next); err != nil {
				t.Fatal(err)
			}
			if how == "committed" {
				if err := next.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			}
			at := map[string]record.Step{"rolled back between the steps": record.StepRetire, "rolled back after the last step": record.StepFree}
			var once sync.Once
			record.SetOnStep(c.Dyn, func(s record.Step, _ uint64) {
				if want, ok := at[how]; ok && s == want {
					once.Do(func() {
						if err := next.Rollback(ctx); err != nil {
							t.Error(err)
						}
					})
				}
			})
			g.EndRead(reader)
			if how == "open" {
				for end := time.Now().Add(10 * time.Second); c.Purger.Stats().History > 0; time.Sleep(time.Millisecond) {
					if time.Now().After(end) {
						t.Fatal("the version below an open transaction is not purged")
					}
				}
				if err := next.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
			}
			purged4057(t, c)
			if n, r := longValues4057(t, g, node, rel); n != values4057 || r != values4057 {
				t.Errorf("%d and %d long values", n, r)
			}
			if err := c.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if n := sound4057(t, dir, how); n != 0 {
				t.Errorf("%d pages stay RETIRED", n)
			}
		})
	}
}

// TestLargeVersionManyMapPages: chain pages on more space-map pages than one record has room
// for are freed in steps, however few they are.
func TestLargeVersionManyMapPages(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	dir := create4057(t)
	var retires atomic.Int64
	g, c := open4057(t, dir, func(at record.Step) {
		if at == record.StepRetire {
			retires.Add(1)
		}
	})
	record.SetPurgeLimits(c.Dyn, 1<<20, 0)
	node, _ := build4057(t, g)
	update4057(t, g, func(tx *tx4057) error { return tx.DetachDeleteNode(ctx, node) })
	purged4057(t, c)
	if retires.Load() == 0 {
		t.Error("the purge took no steps")
	}
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if n := sound4057(t, dir, "deleted"); n != 0 {
		t.Errorf("%d pages stay RETIRED", n)
	}
}

// TestLargeVersionBackup takes a backup at a record of each step: it opens to the same graph.
func TestLargeVersionBackup(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	dir := create4057(t)
	o := opts4057()
	o.NoSync = false // a backup lists the directory of the store
	g, c := openWith4057(t, dir, o, nil)
	node, rel := build4057(t, g)
	for _, at := range []record.Step{record.StepRetire, record.StepPurge, record.StepFree} {
		reader := g.BeginRead()
		update4057(t, g, func(tx *tx4057) error {
			return tx.SetNodeProperties(ctx, node, long4057(values4057, fmt.Sprint(at)))
		})
		copied := filepath.Join(t.TempDir(), "b")
		done := make(chan error, 1)
		var seen atomic.Int64
		record.SetOnStep(c.Dyn, func(s record.Step, _ uint64) {
			if s == at && seen.Add(1) == 2 || s == at && at == record.StepPurge && seen.Load() == 1 {
				_, err := g.Backup(ctx, copied, paged.BackupOptions{})
				done <- err
			}
		})
		g.EndRead(reader)
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("no backup")
		}
		purged4057(t, c)
		record.SetOnStep(c.Dyn, nil)
		bg, bc := open4057(t, copied, nil)
		purged4057(t, bc)
		if n, r := longValues4057(t, bg, node, rel); n != values4057 || r != values4057 {
			t.Errorf("step %d: %d and %d long values in the backup", at, n, r)
		}
		if err := bc.Close(ctx); err != nil {
			t.Fatal(err)
		}
		if n := sound4057(t, copied, "backup"); n != 0 {
			t.Errorf("step %d: %d pages of the backup stay RETIRED", at, n)
		}
	}
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestLargeVersionUnderABusyWriter: a writer that changes the node and rolls back at every
// attempt of purge, more often than purge tries in one pass, delays it and does not stop it.
func TestLargeVersionUnderABusyWriter(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	dir := create4057(t)
	g, c := open4057(t, dir, nil)
	node, rel := build4057(t, g)
	reader := g.BeginRead()
	update4057(t, g, func(tx *tx4057) error { return tx.SetNodeProperties(ctx, node, long4057(values4057, "b")) })
	var purges, retires atomic.Int64
	var open *tx4057 // of the purge goroutine
	record.SetOnStep(c.Dyn, func(at record.Step, _ uint64) {
		if at == record.StepRetire {
			retires.Add(1)
		}
		if at != record.StepPurge || purges.Add(1) > 150 {
			return
		}
		if open != nil { // the slot goes back to the version of the transaction being purged
			if err := open.Rollback(ctx); err != nil {
				t.Error(err)
			}
			open = nil
			return
		}
		tx, err := g.Begin(ctx)
		if err == nil {
			err = tx.SetNodeProperty(ctx, node, "p1", value.Int64Value(1))
		}
		if err != nil {
			t.Error(err)
		}
		open = tx
	})
	g.EndRead(reader)
	purged4057(t, c)
	t.Logf("%d attempts, %d records that retired pages", purges.Load(), retires.Load())
	if n, r := longValues4057(t, g, node, rel); n != values4057 || r != values4057 {
		t.Errorf("%d and %d long values", n, r)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if n := sound4057(t, dir, "in the end"); n != 0 {
		t.Errorf("%d pages stay RETIRED", n)
	}
}

// TestLongVersionChainIsPurged: a reader keeps more versions of one node than purge once walked
// (65,536), which the default options allow, since every statement makes one. All of them are
// purged, with what they alone name, in the store and in its indexes.
func TestLongVersionChainIsPurged(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	for _, tc := range []struct{ txs, statements int }{{40_000, 2}, {1, 70_000}} {
		t.Run(fmt.Sprintf("%d transactions of %d statements", tc.txs, tc.statements), func(t *testing.T) {
			dir := create4057(t)
			o := opts4057()
			o.Streams = 0 // the default
			g, c := openWith4057(t, dir, o, nil)
			var node uint64
			update4057(t, g, func(tx *tx4057) (err error) {
				node, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "body", Value: value.StringValue(strings.Repeat("b", 200))}})
				return err
			})
			if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "i", Token: "L", PropKey: "v", Entity: record.SchemaNodes, Kind: 2}); err != nil {
				t.Fatal(err)
			}
			reader := g.BeginRead()
			undoBefore := c.Undo.LiveUndoBytes()
			for tx := range tc.txs {
				update4057(t, g, func(w *tx4057) error {
					for st := range tc.statements {
						w.NextStatement()
						at := tx*tc.statements + st
						if err := w.SetNodeProperty(ctx, node, "v", value.StringValue(fmt.Sprint(strings.Repeat("v", at%60), at))); err != nil {
							return err
						}
					}
					return nil
				})
			}
			if n := c.Undo.LiveUndoBytes() - undoBefore; n < int64(tc.txs*tc.statements)*200 {
				t.Fatalf("%d bytes of undo: not every statement made a version", n)
			}
			g.EndRead(reader)
			start := time.Now()
			purged4057(t, c)
			t.Logf("purged in %v", time.Since(start))
			if err := c.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if n := sound4057(t, dir, "in the end"); n != 0 {
				t.Errorf("%d pages stay RETIRED", n)
			}
		})
	}
}

// TestCrashedStoreOpensWithSmallerOptions: a crash cuts a transaction with 11 MiB of undo while a
// large version waits for its purge. The next open rolls back and purges, whatever its options:
// a bound of today is no damage of the store.
func TestCrashedStoreOpensWithSmallerOptions(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	dir := create4057(t)
	o := opts4057()
	o.Streams = 64
	g, c := openWith4057(t, dir, o, nil)
	node, rel := build4057(t, g)
	reader := g.BeginRead()
	update4057(t, g, func(tx *tx4057) error { return tx.SetNodeProperties(ctx, node, long4057(values4057, "b")) })
	before := c.Undo.LiveUndoBytes()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	created := 0
	for c.Undo.LiveUndoBytes()-before < 11<<20 {
		if _, err := tx.CreateNode(ctx, []string{"L"}, nil); err != nil {
			t.Fatal(err)
		}
		created++
	}
	if err := c.Checkpoint.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	crashed := copy4057(t, dir)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	g.EndRead(reader)
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(o *paged.Options)
	}{
		{"undo of 1 MiB", func(o *paged.Options) { o.UndoSpaceLimit, o.MaxTxUndoBytes = 1<<20, 1<<20 }},
		{"undo of one page", func(o *paged.Options) { o.UndoSpaceLimit, o.MaxTxUndoBytes = pagefile.PageSize, pagefile.PageSize }},
		{"transaction undo of one byte", func(o *paged.Options) { o.MaxTxUndoBytes = 1 }},
		{"one stream", func(o *paged.Options) { o.Streams = 1 }},
		{"the smallest cache and log buffer", func(o *paged.Options) {
			o.PageCacheBytes, o.WALBufferBytes = paged.MinPageCacheBytes, wal.MinBufferBytes
		}},
		{"purge of one record at a time", func(o *paged.Options) { o.PurgeMaxTxs, o.PurgeMaxRecords = 1, 1 }},
		{"one byte of undo for readers", func(o *paged.Options) { o.UndoRetentionBytes = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := copy4057(t, crashed)
			o := opts4057()
			tc.change(o)
			g, c := openWith4057(t, dir, o, nil)
			for end := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
				st := c.Rollback.Stats()
				if st.Failed > 0 || time.Now().After(end) {
					t.Fatalf("the rollback has not ended: %+v, %v", st, c.Rollback.Err())
				}
				if st.Losers == 1 && st.Completed == 1 {
					break
				}
			}
			purged4057(t, c)
			if n, r := longValues4057(t, g, node, rel); n != values4057 || r != values4057 {
				t.Errorf("%d and %d long values", n, r)
			}
			if n, err := g.Order(ctx); err != nil || n != 2 {
				t.Errorf("%d nodes, %v; want 2, and none of the %d of the lost transaction", n, err, created)
			}
			// The idle store takes writes with these options, and not only once. One byte of undo
			// for a transaction is a limit that no write can keep.
			for i := range 40 {
				if o.MaxTxUndoBytes == 1 {
					break
				}
				if err := g.Update(ctx, func(tx *tx4057) error { return tx.SetNodeProperty(ctx, node, "x", value.Int64Value(int64(i))) }); err != nil {
					t.Fatalf("write %d: %v; %+v; purge %+v", i, err, c.Undo.SpaceStats(), c.Purger.Stats())
				}
				purged4057(t, c)
			}
			if err := c.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if n := sound4057(t, dir, tc.name); n != 0 {
				t.Errorf("%d pages stay RETIRED", n)
			}
		})
	}
}

// TestLargeVersionThatIsSmallAtTheNextOpen: a version whose pages were RETIRED is freed in one
// record by a build with a higher bound. The reclaimer, which found the pages, leaves them alone.
func TestLargeVersionThatIsSmallAtTheNextOpen(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	dir := create4057(t)
	g, c := open4057(t, dir, nil)
	node, rel := build4057(t, g)
	reader := g.BeginRead()
	update4057(t, g, func(tx *tx4057) error { return tx.SetNodeProperties(ctx, node, long4057(values4057, "b")) })
	var once sync.Once
	stopped := make(chan struct{})
	record.SetOnStep(c.Dyn, func(at record.Step, _ uint64) {
		if at == record.StepPurge {
			once.Do(func() {
				go func() { c.Purger.Close(); close(stopped) }()
				time.Sleep(20 * time.Millisecond)
			})
		}
	})
	g.EndRead(reader)
	<-stopped
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if n := sound4057(t, dir, "stopped"); n == 0 {
		t.Fatal("no page is RETIRED: the case proves nothing")
	}
	var steps atomic.Int64
	c, err := paged.Assemble(ctx, dir, opts4057())
	if err != nil {
		t.Fatal(err)
	}
	record.SetOnStep(c.Dyn, func(at record.Step, _ uint64) {
		if at == record.StepRetire || at == record.StepFree {
			steps.Add(1)
		}
	})
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	g, err = paged.New(c, paged.Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()})
	if err != nil {
		t.Fatal(err)
	}
	purged4057(t, c)
	if n := steps.Load(); n != 0 {
		t.Errorf("%d steps with the bound of the product", n)
	}
	if n, r := longValues4057(t, g, node, rel); n != values4057 || r != values4057 {
		t.Errorf("%d and %d long values", n, r)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if n := sound4057(t, dir, "in the end"); n != 0 {
		t.Errorf("%d pages stay RETIRED", n)
	}
}

// TestLargeVersionHoldsNobodyUp stops purge before a record of each step: reads, writes of the
// same node, and a checkpoint go on meanwhile.
func TestLargeVersionHoldsNobodyUp(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	dir := create4057(t)
	g, c := open4057(t, dir, nil)
	node, rel := build4057(t, g)
	for _, at := range []record.Step{record.StepRetire, record.StepFree} {
		reader := g.BeginRead()
		update4057(t, g, func(tx *tx4057) error {
			return tx.SetNodeProperties(ctx, node, long4057(values4057, fmt.Sprint(at)))
		})
		var seen atomic.Int64
		reached, release := make(chan struct{}), make(chan struct{})
		record.SetOnStep(c.Dyn, func(s record.Step, _ uint64) {
			if s == at && seen.Add(1) == 2 {
				close(reached)
				<-release
			}
		})
		g.EndRead(reader)
		<-reached
		done := make(chan struct{})
		go func() {
			defer close(done)
			if n, r := longValues4057(t, g, node, rel); n != values4057 || r != values4057 {
				t.Errorf("%d and %d long values", n, r)
			}
			if err := g.Update(ctx, func(tx *tx4057) error { return tx.SetNodeProperty(ctx, node, "x", value.Int64Value(1)) }); err != nil {
				t.Error(err)
			}
			if err := c.Checkpoint.RunOnce(ctx); err != nil {
				t.Error(err)
			}
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Errorf("step %d: a read, a write or a checkpoint waits for purge", at)
		}
		close(release)
		<-done
		purged4057(t, c)
		record.SetOnStep(c.Dyn, nil)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if n := sound4057(t, dir, "in the end"); n != 0 {
		t.Errorf("%d pages stay RETIRED", n)
	}
}

// TestRecoveryFitsTheBudgetOfTheStore: a store that works with a memory budget opens with the
// same one after a crash, however much was committed since the last checkpoint, and with a
// smaller one too. A budget that no open fits says what to raise.
func TestRecoveryFitsTheBudgetOfTheStore(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	budget := func(extra int64) *paged.Options {
		o := opts4057()
		o.Streams, o.PageCacheBytes, o.WALBufferBytes = 0, 16<<20, 4<<20
		o.MemoryBudgetBytes = o.PageCacheBytes + o.WALBufferBytes + extra
		return o
	}
	opens := func(dir string, extra int64) (*graph4057, *paged.Components, error) {
		c, err := paged.Assemble(ctx, dir, budget(extra))
		if err != nil {
			return nil, nil, err
		}
		if err := c.Start(ctx); err != nil {
			return nil, nil, errors.Join(err, c.Close(ctx))
		}
		g, err := paged.New(c, paged.Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()})
		return g, c, err
	}
	// The least that opens an empty store, in steps of 32 KiB.
	least := int64(1 << 20)
	for empty := create4057(t); ; least += 32 << 10 {
		_, c, err := opens(empty, least)
		if err == nil {
			if err := c.Close(ctx); err != nil {
				t.Fatal(err)
			}
			break
		}
		if !errors.Is(err, memtrack.ErrPoolExhausted) || !strings.Contains(err.Error(), "raise MemoryBudgetBytes") {
			t.Fatalf("a budget that no open fits: %v", err)
		}
	}
	t.Logf("an empty store opens with %d KiB beside the page cache and the WAL buffer", least>>10)
	for _, tc := range []struct {
		name            string
		commits, labels int
		works           int64
	}{{"many commits", 1500, 1, least + 1<<20}, {"many counters", 400, 400, least + 3<<20}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := create4057(t)
			// The buffers of ended transactions stay charged until they are collected, and the
			// race detector makes sync.Pool drop many: the writer has room for them. 16 MiB were too
			// little once, on a host under load.
			g, c := openWith4057(t, dir, budget(tc.works+64<<20), nil)
			for i := range tc.commits {
				update4057(t, g, func(tx *tx4057) error {
					_, err := tx.CreateNode(ctx, []string{fmt.Sprint("L", i%tc.labels)}, nil)
					return err
				})
			}
			if err := c.WAL.Sync(); err != nil {
				t.Fatal(err)
			}
			crashed := copy4057(t, dir)
			if err := c.Close(ctx); err != nil {
				t.Fatal(err)
			}
			for _, extra := range []int64{tc.works, least} {
				dir := copy4057(t, crashed)
				g, c, err := opens(dir, extra)
				if err != nil {
					t.Errorf("%d KiB: %v", extra>>10, err)
					continue
				}
				if n, err := g.Order(ctx); err != nil || n != uint64(tc.commits) {
					t.Errorf("%d KiB: %d nodes, %v; want %d", extra>>10, n, err, tc.commits)
				}
				if err := c.Close(ctx); err != nil {
					t.Fatal(err)
				}
				if extra == least {
					sound4057(t, dir, "the least budget") // counts every counter again
				}
			}
		})
	}
}

// TestBulkBuiltLargeVersions: bulk.Build, which the import and the migration use too, writes
// versions of any size. They are deleted and purged like others. The numbers are those around
// the bound that purge once had: 4,096 chains, the one of the property block included.
func TestBulkBuiltLargeVersions(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	sizes := []int{4095, 4096, 4097}
	if testfw.Layer() >= testfw.Soak {
		sizes = append(sizes, 70_000)
	}
	for _, n := range sizes {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			props := make([]bulk.Property, n)
			for i := range props {
				props[i] = bulk.Property{Key: fmt.Sprint("p", i), Value: value.StringValue(strings.Repeat("a", 2100))}
			}
			dir := filepath.Join(t.TempDir(), "s")
			if _, err := bulk.Build(ctx, dir, &bulk.Input{
				Nodes: func(yield func(*bulk.Node, error) bool) {
					_ = yield(&bulk.Node{Labels: []string{"L"}, Props: props}, nil) && yield(&bulk.Node{}, nil) && yield(&bulk.Node{}, nil)
				},
				Rels: func(yield func(*bulk.Rel, error) bool) {
					yield(&bulk.Rel{Type: "T", Src: 2, Dst: 3, Props: props}, nil)
				},
			}, bulk.BuildOptions{
				Codecs: pagefile.CodecNames{Key: codec.Name(codec.Int())}, Weight: pagefile.WeightEncoding{Kind: pagefile.WeightNone},
				MemoryBytes: 2*bulk.MinBuildPageCacheBytes + int64(n)<<10, PageCacheBytes: bulk.MinBuildPageCacheBytes,
			}); err != nil {
				t.Fatal(err)
			}
			c, err := paged.Assemble(ctx, dir, opts4057())
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Start(ctx); err != nil {
				t.Fatal(err)
			}
			g, err := paged.New(c, paged.Config[int, int64]{Codec: codec.Int(), Weightless: true})
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := longValues4057(t, g, 1, 1); got != n {
				t.Errorf("%d long values, want %d", got, n)
			}
			update4057(t, g, func(tx *tx4057) error { return tx.DeleteNode(ctx, 1) })
			update4057(t, g, func(tx *tx4057) error { return tx.DeleteRel(ctx, 1) })
			purged4057(t, c)
			if err := c.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if n := sound4057(t, dir, "deleted"); n != 0 {
				t.Errorf("%d pages stay RETIRED", n)
			}
		})
	}
}
