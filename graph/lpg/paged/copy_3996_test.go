package paged_test

// Checkpoint stamps, copies of a store, and files that do not belong together (rmp #3996,
// storage format §5.5 and §5.6).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

const nodes3996 = 300

type opened3996 = store.Opened[int, int64]

func open3996(dir string, change func(*paged.Options)) (*opened3996, error) {
	o := &paged.Options{PageCacheBytes: 4 << 20, Streams: 4, CheckpointInterval: 1 << 50, CheckpointWALBytes: 1 << 40}
	if change != nil {
		change(o)
	}
	return store.OpenPagedCtx(context.Background(), dir, intStoreOptions(), o)
}

func must3996(t *testing.T, dir string, change func(*paged.Options)) *opened3996 {
	t.Helper()
	o, err := open3996(dir, change)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func close3996(t *testing.T, o *opened3996) {
	t.Helper()
	if err := o.CloseCtx(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// set3996 gives every node the value v, in one transaction; it creates them at first.
func set3996(g *paged.Graph[int, int64], v int) error {
	ctx := context.Background()
	return g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		for k := range nodes3996 {
			id, ok, err := tx.NodeID(ctx, k+1)
			if err != nil {
				return err
			}
			if !ok {
				if id, _, err = tx.CreateKeyedNode(ctx, k+1, []string{"L"}, nil); err != nil {
					return err
				}
			}
			if err := tx.SetNodeProperty(ctx, id, "v", value.StringValue(fmt.Sprintf("%0200d", v))); err != nil {
				return err
			}
		}
		return nil
	})
}

// get3996 returns the value all nodes have. Different values are a state that no commit
// left.
func get3996(g *paged.Graph[int, int64]) (v string, err error) {
	ctx := context.Background()
	err = g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		for k := range nodes3996 {
			id, ok, err := tx.NodeID(ctx, k+1)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("node %d is missing", k+1)
			}
			p, ok, err := tx.View().NodePropertyOf(ctx, graph.NodeID(id), "v")
			if err != nil {
				return err
			}
			s, _ := p.String()
			if !ok || k > 0 && s != v {
				return fmt.Errorf("node %d has another value than the nodes before it", k+1)
			}
			v = s
		}
		return nil
	})
	return v, err
}

func check3996(t *testing.T, in storecheck.Input) {
	t.Helper()
	rep, err := storecheck.Check(t.Context(), in, storecheck.LevelCrossRef)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK() {
		t.Fatalf("the store does not check: %v", rep)
	}
}

func osInput3996(dir string) storecheck.Input {
	return storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: dir}
}

// TestPowerFailureInCheckpoint: the power fails at any operation of a checkpoint, the
// first one included, with any part of the unsynced sectors on the disk. The store always
// opens, never as a copy, and nothing ever writes to the header of a data file.
func TestPowerFailureInCheckpoint(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	crashes := 0
	for range testfw.AtLeast(r, 25) {
		d := simdisk.NewDisk(r.Uint64(), 0)
		if err := errors.Join(d.MkdirAll("/sim", 0), d.DirSync("/")); err != nil {
			t.Fatal(err)
		}
		const dir = "/sim/s"
		acked := ""
		for range 3 {
			c := faultfs.NewController(faultfs.Config{Rand: env.Fork(), CheckPageZero: true})
			armed, dead, left := false, false, 0
			c.FailOn(func(op faultfs.Op) error {
				switch {
				case dead:
					return errors.New("the machine is off")
				case !armed || op.Kind == faultfs.KindRead || op.Kind == faultfs.KindClose:
					return nil
				}
				left--
				if left > 0 {
					return nil
				}
				dead = true
				crashes++
				share := r.IntN(5)
				d.CrashHostSectors(func(string, int64) bool { return r.IntN(4) < share }, func(string) bool { return r.IntN(2) == 0 })
				return errors.New("the power failed")
			})
			o, err := open3996(dir, func(o *paged.Options) { o.FS, o.WALFS = c.PageFS(d.PageFS()), c.WALFS(d.WALFS()) })
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			g := o.Paged()
			if out := o.PagedRecovery(); out != nil && out.CopyCheck != "" {
				t.Fatalf("the open after a power failure takes the store for a copy: %s", out.CopyCheck)
			}
			if acked != "" {
				if got, err := get3996(g); err != nil || got != acked {
					t.Fatalf("after the power failure: %.10q (%v), want %.10q", got, err, acked)
				}
			}
			v := r.IntN(1000)
			if err := set3996(g, v); err != nil {
				t.Fatal(err)
			}
			acked = fmt.Sprintf("%0200d", v)
			left, armed = 1+r.IntN(45), true
			err = g.Components().Checkpoint.RunOnce(t.Context())
			if err == nil && dead {
				// The control file was in force before the power failed.
				t.Log("the checkpoint had ended")
			}
			_ = o.CloseCtx(context.Background())
			if v := c.Violations(); len(v) > 0 {
				t.Fatalf("a write to the header of a data file: %+v", v[0])
			}
			if !dead {
				d.CrashHost()
			}
		}
		close3996(t, must3996(t, dir, func(o *paged.Options) { o.FS, o.WALFS = d.PageFS(), d.WALFS() }))
		check3996(t, storecheck.Input{FS: d.PageFS(), WALFS: d.WALFS(), Dir: dir})
	}
	if crashes == 0 {
		t.Error("the power never failed: the test proves nothing")
	}
}

func copyFile3996(t *testing.T, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src) //nolint:gosec // G304: the test's own store
	if err == nil {
		err = errors.Join(os.MkdirAll(filepath.Dir(dst), 0o700), os.WriteFile(dst, b, 0o600)) //nolint:gosec // G703: the test's own store
	}
	if err != nil {
		t.Fatal(err)
	}
}

// TestCopyOfAnOpenStore: the files of an open store are copied one after the other, while
// it commits, checkpoints and is opened again in between. The copy is refused, or it holds
// a state that a commit left.
func TestCopyOfAnOpenStore(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	refused, sound := 0, 0
	for range testfw.AtLeast(r, 12) {
		dir, dst := filepath.Join(t.TempDir(), "s"), filepath.Join(t.TempDir(), "copy")
		o := must3996(t, dir, nil)
		v := 1
		if err := errors.Join(set3996(o.Paged(), v), o.Paged().Components().Checkpoint.RunOnce(t.Context())); err != nil {
			t.Fatal(err)
		}
		parts := append(make([]string, 0, 8), "wal.control", "wal.d")
		for _, k := range pagefile.FileKinds() {
			parts = append(parts, filepath.Join(pagefile.PagesDir, k.String()))
		}
		r.Shuffle(len(parts), func(i, j int) { parts[i], parts[j] = parts[j], parts[i] })
		for _, p := range parts {
			for range r.IntN(3) {
				v++
				if err := set3996(o.Paged(), v); err != nil {
					t.Fatal(err)
				}
			}
			if r.IntN(3) == 0 {
				if err := o.Paged().Components().Checkpoint.RunOnce(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if r.IntN(6) == 0 {
				close3996(t, o)
				o = must3996(t, dir, nil)
			}
			if p != "wal.d" {
				copyFile3996(t, filepath.Join(dir, p), filepath.Join(dst, p))
				continue
			}
			ents, err := os.ReadDir(filepath.Join(dir, p))
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range ents {
				copyFile3996(t, filepath.Join(dir, p, e.Name()), filepath.Join(dst, p, e.Name()))
			}
		}
		close3996(t, o)
		c, err := open3996(dst, nil)
		if err != nil {
			if !errors.Is(err, store.ErrCorruption) && !errors.Is(err, store.ErrUncleanRecovery) {
				t.Fatalf("order %v: the copy is refused with %v", parts, err)
			}
			refused++
			continue
		}
		if _, err := get3996(c.Paged()); err != nil {
			t.Fatalf("order %v: the copy opens, and %v", parts, err)
		}
		sound++
		close3996(t, c)
		check3996(t, osInput3996(dst))
	}
	t.Logf("%d copies refused, %d sound", refused, sound)
	if refused == 0 {
		t.Error("no copy was refused: the test proves nothing")
	}
}

// TestCopyIsRecognised: each way to copy or restore a directory, and what the open says.
func TestCopyIsRecognised(t *testing.T) {
	testfw.Begin(t)
	if id, _, err := (wal.OSIdentity{}).Identity(t.TempDir()); err != nil || !id.Valid {
		t.Skipf("the file system gives no identity: %v", err)
	}
	root := t.TempDir()
	dir := filepath.Join(root, "s")
	o := must3996(t, dir, nil)
	if err := set3996(o.Paged(), 1); err != nil {
		t.Fatal(err)
	}
	close3996(t, o)
	reopen := func(what, dir, want string, change func(*paged.Options)) {
		t.Helper()
		o := must3996(t, dir, change)
		if got := o.PagedRecovery().CopyCheck; got != want {
			t.Errorf("%s: copy check %q, want %q", what, got, want)
		}
		close3996(t, o)
	}
	reopen("same store", dir, wal.CopyNone, nil)
	moved := filepath.Join(root, "moved")
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	dir = moved
	reopen("renamed directory", dir, wal.CopyNone, nil)

	other := filepath.Join(root, "other")
	copyStoreDir(t, dir, other)
	before := readControl(t, dir)
	reopen("copy, stated not to be one", other, wal.CopyNone, func(o *paged.Options) { o.AssertNotCopied = true })
	other2 := filepath.Join(root, "other2")
	copyStoreDir(t, dir, other2)
	reopen("copy", other2, wal.CopyInode, nil)
	if after := readControl(t, other2); after.Lineage == before.Lineage || after.StoreID != before.StoreID {
		t.Errorf("the copy has lineage %x of store %x, the original %x of %x", after.Lineage, after.StoreID, before.Lineage, before.StoreID)
	}
	reopen("copy, second open", other2, wal.CopyNone, nil)

	// Put back over the same files, so that the inode and the birth time stay.
	copyStoreDir(t, dir, dir+".backup")
	time.Sleep(5 * time.Millisecond) // the file system may keep time in coarse steps
	ctl := filepath.Join(dir, "wal.control")
	b, err := os.ReadFile(ctl) //nolint:gosec // G304: the test's own store
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(ctl, os.O_WRONLY, 0) //nolint:gosec // G304: as above
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	reopen("restored in place", dir, wal.CopyModTime, nil)

	// Hard links.
	if err := os.Link(filepath.Join(dir, "wal.control"), filepath.Join(root, "ctl")); err != nil {
		t.Skipf("no hard links here: %v", err)
	}
	reopen("linked control file", dir, wal.CopyLinks, nil)
	segs, err := filepath.Glob(filepath.Join(dir, "wal.d", "*.wal"))
	if err != nil || len(segs) == 0 {
		t.Fatal(segs, err)
	}
	for i, p := range []string{filepath.Join(dir, pagefile.PagesDir, pagefile.FileKindRels.String()), segs[0]} {
		link := filepath.Join(root, fmt.Sprint("link", i))
		if err := os.Link(p, link); err != nil {
			t.Fatal(err)
		}
		_, err := open3996(dir, nil)
		var shared *store.SharedFilesError
		if !errors.As(err, &shared) || shared.Path != p || shared.Links != 2 {
			t.Errorf("%s has a second link: open = %v", p, err)
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
	}
	close3996(t, must3996(t, dir, nil))
}

func readControl(t *testing.T, dir string) wal.Control {
	t.Helper()
	c, ok, err := wal.ReadControl(filepath.Join(dir, "wal"))
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	return c
}

// TestForeignDataFile: one data file is that of an earlier checkpoint, of a clone that
// went its own way, or of another store.
func TestForeignDataFile(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	root := t.TempDir()
	dir, old, clone, other := filepath.Join(root, "s"), filepath.Join(root, "old"), filepath.Join(root, "clone"), filepath.Join(root, "other")
	step := func(dir string, v int) {
		t.Helper()
		o := must3996(t, dir, nil)
		if err := set3996(o.Paged(), v); err != nil {
			t.Fatal(err)
		}
		close3996(t, o)
	}
	step(dir, 1)
	copyStoreDir(t, dir, old)
	copyStoreDir(t, dir, clone)
	step(dir, 2)
	step(clone, 3)
	step(clone, 4)
	step(other, 5)
	for _, from := range []string{old, clone, other} {
		k := testfw.Pick(r, func() []pagefile.FileKind { ks := pagefile.FileKinds(); return ks[:] }())
		x := filepath.Join(root, "x-"+filepath.Base(from))
		copyStoreDir(t, dir, x)
		rel := filepath.Join(pagefile.PagesDir, k.String())
		copyFile3996(t, filepath.Join(from, rel), filepath.Join(x, rel))
		_, err := open3996(x, nil)
		var mixed *store.MixedFilesError
		if from == other {
			if err == nil {
				t.Errorf("%s of another store: the open accepts it", k)
			}
		} else if !errors.As(err, &mixed) || mixed.File != k || !errors.Is(err, store.ErrCorruption) {
			t.Errorf("%s of %s: open = %v, want a MixedFilesError that names it", k, filepath.Base(from), err)
		}
	}
}

// TestTruncatedDataFile: a data file that lost its end since the last checkpoint.
func TestTruncatedDataFile(t *testing.T) {
	testfw.Begin(t)
	dir := filepath.Join(t.TempDir(), "s")
	o := must3996(t, dir, nil)
	if err := set3996(o.Paged(), 1); err != nil {
		t.Fatal(err)
	}
	close3996(t, o)
	path := filepath.Join(dir, pagefile.PagesDir, pagefile.FileKindProps.String())
	if err := os.Truncate(path, 4*pagefile.PageSize); err != nil {
		t.Fatal(err)
	}
	_, err := open3996(dir, nil)
	var mixed *store.MixedFilesError
	if !errors.As(err, &mixed) || mixed.File != pagefile.FileKindProps {
		t.Errorf("open = %v, want a MixedFilesError about props.bin", err)
	}
}
