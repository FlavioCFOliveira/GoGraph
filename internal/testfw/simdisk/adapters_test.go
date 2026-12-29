package simdisk

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	pathpkg "path"
	"slices"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/csrfile"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// These tests prove each fidelity property of the package documentation
// through every adapter a store reaches the disk by — PageFS, WALFS and CSRFS —
// rather than through Disk alone, so a property an adapter fails to forward is
// caught. Every adapter call takes a fresh adapter from the disk, which is what
// a reopening store does after a crash.

// adFile is the write surface the three adapters' files share.
type adFile interface {
	Write(p []byte) (int, error)
	Sync() error
	Close() error
}

// pageWriter turns a positional pagefile.File into a sequential writer.
type pageWriter struct {
	f   pagefile.File
	off int64
}

func (w *pageWriter) Write(p []byte) (int, error) {
	n, err := w.f.WriteAt(p, w.off)
	w.off += int64(n)
	return n, err
}
func (w *pageWriter) Sync() error  { return w.f.Sync() }
func (w *pageWriter) Close() error { return w.f.Close() }

// adapter drives one filesystem seam of a Disk.
type adapter struct {
	name string
	// rewrite opens path for writing from offset 0, creating it if absent.
	// CSRFS can only create-and-truncate; the others keep existing bytes.
	rewrite    func(d *Disk, path string) (adFile, error)
	rename     func(d *Disk, oldPath, newPath string) error
	remove     func(d *Disk, path string) error
	syncParent func(d *Disk, child string) error
	mkdirAll   func(d *Disk, dir string) error // nil: the seam has none
	read       func(d *Disk, path string) ([]byte, error)
}

func adapters() []adapter {
	return []adapter{
		{
			name: "PageFS",
			rewrite: func(d *Disk, p string) (adFile, error) {
				f, err := d.PageFS().OpenFile(p, os.O_CREATE|os.O_RDWR, pagefile.Buffered)
				if err != nil {
					return nil, err
				}
				return &pageWriter{f: f}, nil
			},
			rename:     func(d *Disk, o, n string) error { return d.PageFS().Rename(o, n) },
			remove:     func(d *Disk, p string) error { return d.PageFS().Remove(p) },
			syncParent: func(d *Disk, c string) error { return d.PageFS().SyncDir(pathpkg.Dir(c)) },
			mkdirAll:   func(d *Disk, dir string) error { return d.PageFS().MkdirAll(dir) },
			read: func(d *Disk, p string) ([]byte, error) {
				f, err := d.PageFS().OpenFile(p, os.O_RDONLY, pagefile.Buffered)
				if err != nil {
					return nil, err
				}
				defer func() { _ = f.Close() }()
				st, err := f.Stat()
				if err != nil {
					return nil, err
				}
				b := make([]byte, st.Size())
				if _, err := f.ReadAt(b, 0); err != nil && !errors.Is(err, io.EOF) {
					return nil, err
				}
				return b, nil
			},
		},
		{
			name: "WALFS",
			rewrite: func(d *Disk, p string) (adFile, error) {
				return d.WALFS().OpenFile(p, os.O_CREATE|os.O_RDWR)
			},
			rename:     func(d *Disk, o, n string) error { return d.WALFS().Rename(o, n) },
			remove:     func(d *Disk, p string) error { return d.WALFS().Remove(p) },
			syncParent: func(d *Disk, c string) error { return d.WALFS().ParentDirSync(c) },
			mkdirAll:   func(d *Disk, dir string) error { return d.WALFS().MkdirAll(dir) },
			read: func(d *Disk, p string) ([]byte, error) {
				f, err := d.LogFS().Open(p)
				if err != nil {
					return nil, err
				}
				defer func() { _ = f.Close() }()
				return io.ReadAll(f)
			},
		},
		{
			name:       "CSRFS",
			rewrite:    func(d *Disk, p string) (adFile, error) { return d.CSRFS().Create(p) },
			rename:     func(d *Disk, o, n string) error { return d.CSRFS().Rename(o, n) },
			remove:     func(d *Disk, p string) error { return d.CSRFS().Remove(p) },
			syncParent: func(d *Disk, c string) error { return d.CSRFS().ParentDirSync(c) },
			read:       func(d *Disk, p string) ([]byte, error) { return d.CSRFS().ReadFile(p) },
		},
	}
}

// adWrite writes data to path through a, syncing the data when sync is set.
// For CSRFS the file is truncated first; for the other seams the write starts
// at offset 0 over any existing bytes.
func adWrite(t *testing.T, d *Disk, a adapter, path string, data []byte, sync bool) {
	t.Helper()
	f, err := a.rewrite(d, path)
	if err != nil {
		t.Fatalf("%s open %s: %v", a.name, path, err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatalf("%s write %s: %v", a.name, path, err)
	}
	if sync {
		if err := f.Sync(); err != nil {
			t.Fatalf("%s sync %s: %v", a.name, path, err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatalf("%s close %s: %v", a.name, path, err)
	}
}

// adAppend appends data to the existing file path without syncing it.
func adAppend(t *testing.T, d *Disk, a adapter, path string, prior, data []byte) {
	t.Helper()
	// CSRFS cannot append: rewrite the whole content, of which only the prior
	// prefix was ever synced.
	adWrite(t, d, a, path, slices.Concat(prior, data), false)
}

// adStage makes path durable through a: data synced and the name fsynced.
func adStage(t *testing.T, d *Disk, a adapter, path string, data []byte) {
	t.Helper()
	adWrite(t, d, a, path, data, true)
	if err := a.syncParent(d, path); err != nil {
		t.Fatalf("%s syncParent %s: %v", a.name, path, err)
	}
}

// adRead reads path through a and fails the test on any error.
func adRead(t *testing.T, d *Disk, a adapter, path string) []byte {
	t.Helper()
	b, err := a.read(d, path)
	if err != nil {
		t.Fatalf("%s read %s: %v", a.name, path, err)
	}
	return b
}

// randBytes returns n bytes drawn from r.
func randBytes(r *rand.Rand, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// TestAdapters_UnsyncedWriteLostOnCrashHost: a power loss reverts every file to
// its durable image, so bytes written but never synced are gone while the
// synced prefix survives.
func TestAdapters_UnsyncedWriteLostOnCrashHost(t *testing.T) {
	env := testfw.Begin(t)
	for _, a := range adapters() {
		t.Run(a.name, func(t *testing.T) {
			d := NewDisk(env.Rand().Uint64(), 0)
			synced := randBytes(env.Rand(), 1+env.Rand().IntN(3000))
			unsynced := randBytes(env.Rand(), 1+env.Rand().IntN(3000))
			adStage(t, d, a, "db/f", synced)
			adAppend(t, d, a, "db/f", synced, unsynced)
			if got := adRead(t, d, a, "db/f"); len(got) != len(synced)+len(unsynced) {
				t.Fatalf("live image before the crash = %d bytes, want %d", len(got), len(synced)+len(unsynced))
			}
			d.CrashHost()
			if got := adRead(t, d, a, "db/f"); !bytes.Equal(got, synced) {
				t.Fatalf("after CrashHost the file holds %d bytes, want exactly the %d synced bytes", len(got), len(synced))
			}
			if d.LastCrashDiscardedBytes() == 0 {
				t.Fatal("shape: the crash discarded nothing, so the verdict holds vacuously")
			}
		})
	}
}

// TestAdapters_UnsyncedWriteKeptOnCrashProcess: a SIGKILL loses nothing the
// process handed the kernel — neither unsynced bytes nor unsynced names.
func TestAdapters_UnsyncedWriteKeptOnCrashProcess(t *testing.T) {
	env := testfw.Begin(t)
	for _, a := range adapters() {
		t.Run(a.name, func(t *testing.T) {
			d := NewDisk(env.Rand().Uint64(), 0)
			synced := randBytes(env.Rand(), 1+env.Rand().IntN(3000))
			unsynced := randBytes(env.Rand(), 1+env.Rand().IntN(3000))
			adStage(t, d, a, "db/f", synced)
			adAppend(t, d, a, "db/f", synced, unsynced)
			fresh := randBytes(env.Rand(), 64)
			adWrite(t, d, a, "db/new", fresh, false) // neither data nor name synced
			d.CrashProcess()
			if got := adRead(t, d, a, "db/f"); !bytes.Equal(got, slices.Concat(synced, unsynced)) {
				t.Fatalf("after CrashProcess db/f holds %d bytes, want all %d written bytes", len(got), len(synced)+len(unsynced))
			}
			if got := adRead(t, d, a, "db/new"); !bytes.Equal(got, fresh) {
				t.Fatalf("after CrashProcess db/new holds %q, want the unsynced content", got)
			}
			if d.LastCrashKind() != CrashKindProcess {
				t.Fatalf("LastCrashKind = %v, want process", d.LastCrashKind())
			}
		})
	}
}

// TestAdapters_TornSectorPattern: CrashHostTorn persists exactly the chosen
// sectors of an unsynced in-place overwrite; every other sector reverts to the
// durable image.
func TestAdapters_TornSectorPattern(t *testing.T) {
	env := testfw.Begin(t)
	const sectors = 8
	for _, a := range adapters() {
		t.Run(a.name, func(t *testing.T) {
			d := NewDisk(env.Rand().Uint64(), 0)
			oldImg := bytes.Repeat([]byte{0x11}, sectors*sectorSize)
			newImg := bytes.Repeat([]byte{0x22}, sectors*sectorSize)
			adStage(t, d, a, "db/pages", oldImg)
			adWrite(t, d, a, "db/pages", newImg, false)
			first := env.Rand().IntN(sectors)
			count := 1 + env.Rand().IntN(sectors-first)
			if err := d.CrashHostTorn(SectorRun{Path: "db/pages", Off: int64(first * sectorSize), Sectors: count}); err != nil {
				t.Fatalf("CrashHostTorn: %v", err)
			}
			got := adRead(t, d, a, "db/pages")
			if len(got) != len(oldImg) {
				t.Fatalf("torn file is %d bytes, want %d", len(got), len(oldImg))
			}
			for s := range sectors {
				want := byte(0x11)
				if s >= first && s < first+count {
					want = 0x22
				}
				sec := got[s*sectorSize : (s+1)*sectorSize]
				if !bytes.Equal(sec, bytes.Repeat([]byte{want}, sectorSize)) {
					t.Fatalf("sector %d (torn run [%d,%d)) is not uniformly %#x", s, first, first+count, want)
				}
			}
			if got := d.LastCrashTornSectors(); got != int64(count) {
				t.Fatalf("LastCrashTornSectors = %d, want %d", got, count)
			}
		})
	}
}

// TestAdapters_DirentRollbackOrder: pending renames and removes form one
// ordered log of which a host crash keeps a prefix; unsynced creates and
// mkdirs are always lost. Across seeds every prefix occurs and nothing outside
// the four prefix states does.
func TestAdapters_DirentRollbackOrder(t *testing.T) {
	env := testfw.Begin(t)
	// The durable state after each kept prefix of the log
	// [rename a->c, remove b, rename e->f]. The renames touch distinct names:
	// a rename of a pending rename's target retires the earlier record, so a
	// chain would not leave three records pending.
	legal := []string{"a,b,e", "b,c,e", "c,e", "c,f"}
	for _, a := range adapters() {
		t.Run(a.name, func(t *testing.T) {
			seen := map[string]int{}
			const runs = 64
			for range runs {
				d := NewDisk(env.Rand().Uint64(), 0)
				d.SetOutcome(OutcomeNamesSurvive, false)
				payload := randBytes(env.Rand(), 100)
				adStage(t, d, a, "db/a", payload)
				adStage(t, d, a, "db/b", []byte("b"))
				adStage(t, d, a, "db/e", payload)
				if err := a.rename(d, "db/a", "db/c"); err != nil {
					t.Fatalf("rename a->c: %v", err)
				}
				if err := a.remove(d, "db/b"); err != nil {
					t.Fatalf("remove b: %v", err)
				}
				if err := a.rename(d, "db/e", "db/f"); err != nil {
					t.Fatalf("rename e->f: %v", err)
				}
				adWrite(t, d, a, "db/created", []byte("x"), true) // data synced, name not
				if a.mkdirAll != nil {
					if err := a.mkdirAll(d, "db/sub"); err != nil {
						t.Fatalf("mkdirAll: %v", err)
					}
				}
				d.CrashHost()
				if p, _ := d.LastCrashRenameOutcome(); p != 2 {
					t.Fatalf("shape: %d renames pending at the crash, want 2", p)
				}
				if p, _ := d.LastCrashRemoveOutcome(); p != 1 {
					t.Fatalf("shape: %d removes pending at the crash, want 1", p)
				}
				var names []string
				for _, n := range []string{"a", "b", "c", "e", "f"} {
					b, err := a.read(d, "db/"+n)
					switch {
					case err == nil:
						names = append(names, n)
						if n != "b" && !bytes.Equal(b, payload) {
							t.Fatalf("db/%s survived with the wrong content", n)
						}
					case !errors.Is(err, fs.ErrNotExist):
						t.Fatalf("read db/%s: %v", n, err)
					}
				}
				state := joinComma(names)
				if !slices.Contains(legal, state) {
					t.Fatalf("crash left {%s}, which is not a prefix state of the issue order %v", state, legal)
				}
				seen[state]++
				if d.Exists("db/created") {
					t.Fatal("an unsynced create survived a host crash")
				}
				if a.mkdirAll != nil && d.Exists("db/sub") {
					t.Fatal("an unsynced mkdir survived a host crash")
				}
			}
			for _, s := range legal {
				if seen[s] == 0 {
					t.Errorf("prefix state {%s} never occurred in %d runs: %v", s, runs, seen)
				}
			}
		})
	}
}

// joinComma joins names with commas.
func joinComma(names []string) string {
	var b bytes.Buffer
	for i, n := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(n)
	}
	return b.String()
}

// TestAdapters_ENOSPCAtCapacity: with a capacity set, a growing write
// transfers the bytes that fit and returns ENOSPC with the short count; in
// delayed-allocation mode the write succeeds and Sync reports ENOSPC.
func TestAdapters_ENOSPCAtCapacity(t *testing.T) {
	env := testfw.Begin(t)
	for _, a := range adapters() {
		t.Run(a.name+"/eager", func(t *testing.T) {
			d := NewDisk(env.Rand().Uint64(), 0)
			capacity := int64(512 + env.Rand().IntN(4096))
			d.SetCapacity(capacity, false)
			f, err := a.rewrite(d, "db/f")
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer func() { _ = f.Close() }()
			n, err := f.Write(make([]byte, capacity+100))
			if !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("Write past capacity returned %v, want ENOSPC", err)
			}
			if int64(n) != capacity {
				t.Fatalf("Write past capacity transferred %d bytes, want the %d that fit", n, capacity)
			}
		})
		t.Run(a.name+"/delayed", func(t *testing.T) {
			d := NewDisk(env.Rand().Uint64(), 0)
			capacity := int64(512 + env.Rand().IntN(4096))
			d.SetCapacity(capacity, true)
			f, err := a.rewrite(d, "db/f")
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer func() { _ = f.Close() }()
			if _, err := f.Write(make([]byte, capacity+100)); err != nil {
				t.Fatalf("delayed-allocation Write: %v", err)
			}
			if err := f.Sync(); !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("Sync over capacity returned %v, want ENOSPC", err)
			}
		})
	}
}

// TestAdapters_CorruptionDetectedByReader: CorruptRange damages the durable
// image, so after a host crash each store reader that checksums its data —
// the page CRC, the WAL frame CRC, the csrfile tail CRC — rejects it.
func TestAdapters_CorruptionDetectedByReader(t *testing.T) {
	env := testfw.Begin(t)

	t.Run("PageFS", func(t *testing.T) {
		d := NewDisk(env.Rand().Uint64(), 0)
		const pageNo = 2
		var page [pagefile.PageSize]byte
		copy(page[:], randBytes(env.Rand(), pagefile.PageSize))
		pagefile.SetCRC(&page, pageNo, pagefile.FileKindNodes, 0)
		f, err := d.PageFS().OpenFile("db/nodes", os.O_CREATE|os.O_RDWR, pagefile.Buffered)
		if err != nil {
			t.Fatalf("OpenFile: %v", err)
		}
		if _, err := f.WriteAt(page[:], pageNo*pagefile.PageSize); err != nil {
			t.Fatalf("WriteAt: %v", err)
		}
		if err := f.Sync(); err != nil {
			t.Fatalf("Sync: %v", err)
		}
		if err := d.PageFS().SyncDir("db"); err != nil {
			t.Fatalf("SyncDir: %v", err)
		}
		off := int64(pageNo*pagefile.PageSize + 64 + env.Rand().IntN(pagefile.PageSize-64))
		if err := d.CorruptRange("db/nodes", off, 1); err != nil {
			t.Fatalf("CorruptRange: %v", err)
		}
		d.CrashHost()
		g, err := d.PageFS().OpenFile("db/nodes", os.O_RDONLY, pagefile.Buffered)
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() { _ = g.Close() }()
		var got [pagefile.PageSize]byte
		if _, err := g.ReadAt(got[:], pageNo*pagefile.PageSize); err != nil {
			t.Fatalf("ReadAt: %v", err)
		}
		if _, err := pagefile.VerifyCRC(&got, pageNo, pagefile.FileKindNodes, 0); !errors.Is(err, pagefile.ErrCorrupt) {
			t.Fatalf("VerifyCRC on the corrupted page returned %v, want ErrCorrupt", err)
		}
	})

	t.Run("WALFS", func(t *testing.T) {
		d := NewDisk(env.Rand().Uint64(), 0)
		const walPath = "db/wal"
		w, err := wal.OpenFS(d.WALFS(), walPath)
		if err != nil {
			t.Fatalf("OpenFS: %v", err)
		}
		const frames = 8
		payloads := make([][]byte, frames)
		for i := range payloads {
			payloads[i] = randBytes(env.Rand(), 32)
			p := payloads[i]
			mark, err := w.AppendRun(func(emit func([]byte) error) error { return emit(p) })
			if err != nil {
				t.Fatalf("AppendRun: %v", err)
			}
			if err := w.SyncGroup(mark); err != nil {
				t.Fatalf("SyncGroup: %v", err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		seg := wal.SegmentPath(walPath, 1)
		img, err := d.DurableImage(seg)
		if err != nil {
			t.Fatalf("DurableImage: %v", err)
		}
		// Damage a byte inside one payload, located in the image.
		victim := env.Rand().IntN(frames)
		at := bytes.Index(img, payloads[victim])
		if at < 0 {
			t.Fatal("payload not found in the segment image")
		}
		if err := d.CorruptRange(seg, int64(at+env.Rand().IntN(32)), 1); err != nil {
			t.Fatalf("CorruptRange: %v", err)
		}
		d.CrashHost()
		log, err := wal.OpenLogFS(d.LogFS(), walPath)
		if err != nil {
			t.Fatalf("OpenLogFS: %v", err)
		}
		defer func() { _ = log.Close() }()
		var got [][]byte
		for f := range log.Frames() {
			got = append(got, slices.Clone(f.Payload))
		}
		if len(got) != victim {
			t.Fatalf("reader returned %d frames, want the %d before the corrupted frame %d (tail error %v)",
				len(got), victim, victim, log.TailError())
		}
		for i, p := range got {
			if !bytes.Equal(p, payloads[i]) {
				t.Fatalf("frame %d returned with altered payload", i)
			}
		}
	})

	t.Run("CSRFS", func(t *testing.T) {
		d := NewDisk(env.Rand().Uint64(), 0)
		const path = "bulk/graph.csr"
		if _, err := csrfile.WriteToFileWith(d.CSRFS(), path, pathCSR(64)); err != nil {
			t.Fatalf("WriteToFileWith: %v", err)
		}
		size, ok := d.DurableSize(path)
		if !ok {
			t.Fatal("published csr file is not durable")
		}
		// The upper half is CSR body, covered by the tail CRC and clear of the
		// header fields a magic or version check would catch first.
		off := size/2 + env.Rand().Int64N(size/2-4)
		if err := d.CorruptRange(path, off, 1); err != nil {
			t.Fatalf("CorruptRange: %v", err)
		}
		d.CrashHost()
		r, err := csrfile.OpenWith(d.CSRFS(), path)
		if err == nil {
			_ = r.Close()
			t.Fatalf("OpenWith accepted a file corrupted at byte %d of %d", off, size)
		}
		if !errors.Is(err, csrfile.ErrFileCorrupted) {
			t.Fatalf("OpenWith returned %v, want ErrFileCorrupted", err)
		}
	})
}

// faultTrace drives a fixed operation sequence through a over a disk with a
// non-zero fault rate and returns what the faults did: every Sync outcome, the
// faulted-sector count and the durable image.
func faultTrace(t *testing.T, a adapter, seed uint64, data []byte) (syncErrs []bool, faulted int, img []byte) {
	t.Helper()
	d := NewDisk(seed, 0.2)
	f, err := a.rewrite(d, "db/f")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for off := 0; off < len(data); off += 700 {
		if _, err := f.Write(data[off:min(off+700, len(data))]); err != nil {
			t.Fatalf("write: %v", err)
		}
		syncErrs = append(syncErrs, errors.Is(f.Sync(), ErrFault))
	}
	_ = f.Close() // in-memory close; never fails
	img, err = d.DurableImage("db/f")
	if err != nil {
		t.Fatalf("DurableImage: %v", err)
	}
	return syncErrs, d.FaultedSectorCount("db/f"), img
}

// TestAdapters_SameSeedSameFaults: the fault stream is a pure function of the
// seed and the operation sequence, and a different seed changes it.
func TestAdapters_SameSeedSameFaults(t *testing.T) {
	env := testfw.Begin(t)
	for _, a := range adapters() {
		t.Run(a.name, func(t *testing.T) {
			data := randBytes(env.Rand(), 64*sectorSize)
			seed := env.Rand().Uint64()
			s1, f1, i1 := faultTrace(t, a, seed, data)
			s2, f2, i2 := faultTrace(t, a, seed, data)
			if !slices.Equal(s1, s2) || f1 != f2 || !bytes.Equal(i1, i2) {
				t.Fatalf("same seed, different faults: syncs %v vs %v, faulted %d vs %d", s1, s2, f1, f2)
			}
			if f1 == 0 && !slices.Contains(s1, true) {
				t.Fatal("shape: no fault fired at rate 0.2, so the comparison is vacuous")
			}
			differs := false
			for range 4 {
				s3, f3, i3 := faultTrace(t, a, env.Rand().Uint64(), data)
				if !slices.Equal(s1, s3) || f1 != f3 || !bytes.Equal(i1, i3) {
					differs = true
					break
				}
			}
			if !differs {
				t.Fatal("four other seeds reproduced the same fault sequence: the seed does not drive the faults")
			}
		})
	}
}

// TestAdapters_StaleAdapterFailsAfterCrash: an adapter, like a file handle,
// belongs to the process that existed when it was built; after a crash of
// either kind it refuses every operation, so an abandoned store cannot touch
// the image the crash left.
func TestAdapters_StaleAdapterFailsAfterCrash(t *testing.T) {
	env := testfw.Begin(t)
	crashes := []struct {
		name  string
		crash func(*Disk)
	}{{"host", (*Disk).CrashHost}, {"process", (*Disk).CrashProcess}}
	for _, c := range crashes {
		t.Run(c.name, func(t *testing.T) {
			d := NewDisk(env.Rand().Uint64(), 0)
			pfs, wfs, lfs, cfs := d.PageFS(), d.WALFS(), d.LogFS(), d.CSRFS()
			c.crash(d)
			ops := map[string]error{}
			_, ops["PageFS.OpenFile"] = pfs.OpenFile("db/x", os.O_CREATE|os.O_RDWR, pagefile.Buffered)
			ops["PageFS.MkdirAll"] = pfs.MkdirAll("db/y")
			_, ops["WALFS.OpenFile"] = wfs.OpenFile("db/x", os.O_CREATE|os.O_RDWR)
			ops["WALFS.Rename"] = wfs.Rename("db/x", "db/z")
			_, ops["LogFS.ReadDir"] = lfs.ReadDir("db")
			_, ops["CSRFS.Create"] = cfs.Create("db/x")
			ops["CSRFS.Remove"] = cfs.Remove("db/x")
			for op, err := range ops {
				if !errors.Is(err, ErrCrashedDisk) {
					t.Errorf("%s through a pre-crash adapter returned %v, want ErrCrashedDisk", op, err)
				}
			}
			if d.Exists("db/x") || d.Exists("db/y") {
				t.Error("a pre-crash adapter mutated the post-crash image")
			}
			if _, err := d.PageFS().OpenFile("db/x", os.O_CREATE|os.O_RDWR, pagefile.Buffered); err != nil {
				t.Errorf("a fresh PageFS after the crash failed: %v", err)
			}
		})
	}
}

// TestDisk_ConcurrentPageIO drives one disk from 8 goroutines, each on its own
// file through PageFS, with syncs and a reader per goroutine; under -race it
// proves the disk's locking covers every path the adapters reach.
func TestDisk_ConcurrentPageIO(t *testing.T) {
	env := testfw.Begin(t)
	const workers = 8
	d := NewDisk(env.Rand().Uint64(), 0)
	errs := make(chan error, workers)
	for w := range workers {
		r := env.Fork()
		go func() {
			errs <- func() error {
				p := fmt.Sprintf("db/w%d", w)
				f, err := d.PageFS().OpenFile(p, os.O_CREATE|os.O_RDWR, pagefile.Buffered)
				if err != nil {
					return err
				}
				defer func() { _ = f.Close() }()
				want := randBytes(r, 4*sectorSize)
				for i := range 4 {
					if _, err := f.WriteAt(want[i*sectorSize:(i+1)*sectorSize], int64(i*sectorSize)); err != nil {
						return err
					}
					if err := f.Sync(); err != nil {
						return err
					}
				}
				got := make([]byte, len(want))
				if _, err := f.ReadAt(got, 0); err != nil {
					return err
				}
				if !bytes.Equal(got, want) {
					return fmt.Errorf("%s: read back differs from what was written", p)
				}
				return d.PageFS().SyncDir("db")
			}()
		}()
	}
	for range workers {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	d.CrashHost()
	for w := range workers {
		if n, ok := d.DurableSize(fmt.Sprintf("db/w%d", w)); !ok || n != 4*sectorSize {
			t.Errorf("db/w%d after the crash: present=%t size=%d, want %d synced bytes", w, ok, n, 4*sectorSize)
		}
	}
}
