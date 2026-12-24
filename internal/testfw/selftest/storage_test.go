package selftest_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// storageRows cover the filesystem wrappers and the store checks.
func storageRows() []row {
	return []row{
		{name: "faultfs/handle-leak", run: handleRow, want: []string{"file handle leak", "leaked.bin", "selftest_test.handleRow"}},
		{name: "simdisk/crash-loses-unsynced-data", run: crashRow, want: []string{"differs from its pre-crash image"}},
		{name: "storecheck/level-1-checksum", run: checkRow(storecheck.LevelChecksum), want: []string{string(storecheck.KindChecksum), "nodes.bin"}},
		{name: "storecheck/level-2-structure", run: checkRow(storecheck.LevelStructure), want: []string{string(storecheck.KindMeta), "unused meta slot"}},
		{name: "storecheck/level-3-cross-reference", run: checkRow(storecheck.LevelCrossRef), want: []string{string(storecheck.KindDanglingEndpoint), "is not a live node"}},
		{name: "storetest/unclosed-store", run: unclosedRow, want: []string{"was not closed by the test", "selftest_test.unclosedRow"}},
		{name: "storetest/lying-fsync", run: lieRow, want: []string{"storetest: epilogue"}},
	}
}

// diskWithDir returns a simulated disk holding the durable directory d.
func diskWithDir(tb testing.TB, env *testfw.Env) *simdisk.Disk {
	tb.Helper()
	d := simdisk.NewDisk(env.Rand().Uint64(), 0)
	if err := d.MkdirAll("d", 0); err != nil {
		tb.Fatalf("MkdirAll: %v", err)
	}
	return d
}

// handleRow leaves a data file open.
func handleRow(t *testing.T, env *testfw.Env, isFaulty bool) outcome {
	return recorded(t, func(tb testing.TB) {
		c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
		f, err := c.PageFS(diskWithDir(tb, env).PageFS()).OpenFile("d/leaked.bin", os.O_CREATE|os.O_RDWR, pagefile.Buffered)
		if err != nil {
			tb.Fatalf("OpenFile: %v", err)
		}
		if !isFaulty {
			if err := f.Close(); err != nil {
				tb.Fatalf("Close: %v", err)
			}
		}
		c.CheckClosed(tb)
	})
}

// crashRow crashes the host after a write that was not synced.
func crashRow(t *testing.T, env *testfw.Env, isFaulty bool) outcome {
	return recorded(t, func(tb testing.TB) {
		const name = "d/data"
		d := diskWithDir(tb, env)
		f, err := d.OpenFile(name, os.O_CREATE|os.O_RDWR)
		if err != nil {
			tb.Fatalf("OpenFile: %v", err)
		}
		step := func(what string, err error) {
			if err != nil {
				tb.Fatalf("%s: %v", what, err)
			}
		}
		write := func(b byte) {
			_, err := f.Write(bytes.Repeat([]byte{b}, 1000))
			step("write", err)
		}
		write(1)
		step("sync", f.Sync())
		step("directory sync", d.DirSync("d"))
		write(2)
		if !isFaulty {
			step("sync", f.Sync())
		}
		before, err := d.ReadFile(name)
		step("read", err)
		d.CrashHost()
		after, err := d.ReadFile(name)
		step("read after the crash", err)
		if !bytes.Equal(before, after) {
			tb.Errorf("%s: %d bytes after the crash, %d before: it differs from its pre-crash image", name, len(after), len(before))
		}
	})
}

// checkRow damages one structure of a small closed store so that only a check at
// level sees it, and checks the store.
func checkRow(level storecheck.Level) func(*testing.T, *testfw.Env, bool) outcome {
	return func(t *testing.T, env *testfw.Env, isFaulty bool) outcome {
		return recorded(t, func(tb testing.TB) {
			ctx := ctxFor(tb)
			d := diskWithDir(tb, env)
			if err := d.ParentDirSync("d"); err != nil {
				tb.Fatalf("directory sync: %v", err)
			}
			const dir = "d/store"
			node, rel := buildStore(tb, env, d, dir)
			// The second open makes the data files hold what the first close
			// left only in the log, where a check would not see the damage.
			closeStore(tb, openStore(tb, env, d, dir))
			if isFaulty {
				damage(tb, d, dir, level, node, rel)
			}
			in := storecheck.Input{FS: d.PageFS(), WALFS: d.WALFS(), Dir: dir}
			for l := storecheck.LevelChecksum; l <= level; l++ {
				rep, err := storecheck.Check(ctx, in, l)
				switch {
				case err != nil:
					tb.Fatalf("Check at level %d: %v", l, err)
				case l == level && !rep.OK():
					tb.Errorf("%s", rep)
				case !rep.OK():
					// Reported as skipped, which fails the row.
					tb.Skipf("the damage meant for level %d shows at level %d:\n%s", level, l, rep)
				}
			}
		})
	}
}

// openStore opens the store in dir on d.
func openStore(tb testing.TB, env *testfw.Env, d *simdisk.Disk, dir string) *store.Opened[string, int64] {
	tb.Helper()
	o, _ := engcfg.New(tb, env).Paged()
	o.FS, o.WALFS = d.PageFS(), d.WALFS()
	s, err := store.OpenPagedCtx(ctxFor(tb), dir, store.Options[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec()}, &o)
	if err != nil {
		tb.Fatalf("open the store: %v", err)
	}
	return s
}

func closeStore(tb testing.TB, s *store.Opened[string, int64]) {
	tb.Helper()
	if err := s.CloseCtx(ctxFor(tb)); err != nil {
		tb.Fatalf("close the store: %v", err)
	}
}

// buildStore creates a store with two nodes and a relationship between them.
func buildStore(tb testing.TB, env *testfw.Env, d *simdisk.Disk, dir string) (node, rel uint64) {
	tb.Helper()
	s := openStore(tb, env, d, dir)
	ctx := ctxFor(tb)
	err := s.Paged().Update(ctx, func(tx *paged.Tx[string, int64]) error {
		a, err := tx.CreateNode(ctx, []string{"L"}, nil)
		if err != nil {
			return err
		}
		if node, err = tx.CreateNode(ctx, nil, nil); err != nil {
			return err
		}
		rel, err = tx.CreateRel(ctx, a, node, "R", 1, nil)
		return err
	})
	if err != nil {
		tb.Fatalf("fill the store: %v", err)
	}
	closeStore(tb, s)
	return node, rel
}

// damage edits one page. Levels 2 and 3 recompute its checksum, so the levels
// below find nothing.
func damage(tb testing.TB, d *simdisk.Disk, dir string, level storecheck.Level, node, rel uint64) {
	tb.Helper()
	switch level {
	case storecheck.LevelChecksum: // a flipped byte of a record page
		pg, slot, _ := record.NodeLocation(node)
		editPage(tb, d, dir, pagefile.FileKindNodes, pg, false, func(p []byte) { p[record.NodeSlotOffset(slot)+40] ^= 0xFF })
	case storecheck.LevelStructure: // a value in a meta slot no structure uses
		editPage(tb, d, dir, pagefile.FileKindNodes, pagefile.MetaPageNo, true, func(p []byte) {
			binary.LittleEndian.PutUint64(p[64+8*(pagefile.MetaSlots-1):], 7)
		})
	case storecheck.LevelCrossRef: // a relationship to a node that does not exist
		pg, slot, _ := record.RelLocation(rel)
		editPage(tb, d, dir, pagefile.FileKindRels, pg, true, func(p []byte) {
			binary.LittleEndian.PutUint64(p[record.RelSlotOffset(slot)+record.RecordHeaderBytes+8:], 1<<20)
		})
	}
}

// editPage applies fn to one page of a data file.
func editPage(tb testing.TB, d *simdisk.Disk, dir string, k pagefile.FileKind, pg uint64, checksum bool, fn func(p []byte)) {
	tb.Helper()
	f, err := d.PageFS().OpenFile(filepath.Join(dir, pagefile.PagesDir, k.String()), os.O_RDWR, pagefile.Buffered)
	if err != nil {
		tb.Fatalf("open %s: %v", k, err)
	}
	var p [pagefile.PageSize]byte
	off := int64(pg) * pagefile.PageSize
	if _, err := f.ReadAt(p[:], off); err != nil {
		tb.Fatalf("read %s page %d: %v", k, pg, err)
	}
	fn(p[:])
	var id [8]byte // the store id of page 0
	if _, err := f.ReadAt(id[:], 48); err != nil {
		tb.Fatalf("read the store id of %s: %v", k, err)
	}
	if checksum {
		pagefile.SetCRC(&p, pg, k, pagefile.SeedOf(binary.LittleEndian.Uint64(id[:])))
	}
	if _, err := f.WriteAt(p[:], off); err != nil {
		tb.Fatalf("write %s page %d: %v", k, pg, err)
	}
	if err := f.Close(); err != nil {
		tb.Fatalf("close %s: %v", k, err)
	}
}

// unclosedRow leaves a store open.
func unclosedRow(t *testing.T, env *testfw.Env, isFaulty bool) outcome {
	return recorded(t, func(tb testing.TB) {
		s := storetest.Open[string, int64](tb, env)
		if !isFaulty {
			if err := s.Close(ctxFor(tb)); err != nil {
				tb.Fatalf("close: %v", err)
			}
		}
	})
}

// lieRow commits nodes while every fsync of the log is answered without
// reaching the disk; the epilogue crashes the host and compares with the model.
func lieRow(t *testing.T, env *testfw.Env, isFaulty bool) outcome {
	return recorded(t, func(tb testing.TB) {
		ctx := ctxFor(tb)
		s := storetest.Open[string, int64](tb, env, storetest.WithBackend(storetest.BackendSim), storetest.WithModel(),
			storetest.WithEpilogueCrash(storetest.CrashHost))
		if isFaulty {
			log := filepath.Join(s.Dir(), paged.WALFileName)
			s.Faults().LieOnSync(func(p string) bool { return strings.HasPrefix(p, log) })
		}
		for i := range 5 {
			var id uint64
			labels := []string{fmt.Sprintf("L%d", i)}
			err := s.Graph().Update(ctx, func(tx *paged.Tx[string, int64]) (err error) {
				id, err = tx.CreateNode(ctx, labels, nil)
				return err
			})
			if err != nil {
				tb.Fatalf("commit %d: %v", i, err)
			}
			m := s.Model().Begin()
			if err := m.CreateNode(id, labels, nil); err != nil {
				tb.Fatalf("model: %v", err)
			}
			s.Ack(m.Commit())
		}
		if err := s.Close(ctx); err != nil {
			tb.Fatalf("close: %v", err)
		}
	})
}
