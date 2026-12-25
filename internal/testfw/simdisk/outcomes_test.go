package simdisk

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// host is a disk with the durable directories /d, /e and /d/s, for tests whose steps must succeed.
type host struct {
	*Disk
	t *testing.T
}

func newHost(t *testing.T, seed uint64, allowed ...Outcome) host {
	t.Helper()
	h := host{NewDisk(seed, 0), t}
	h.ForbidOutcomes()
	for _, o := range allowed {
		h.SetOutcome(o, true)
	}
	h.ok(h.MkdirAll("/d/s", 0), h.MkdirAll("/e", 0), h.DirSync("/d"))
	return h
}

func (h host) ok(errs ...error) {
	h.t.Helper()
	if err := errors.Join(errs...); err != nil {
		h.t.Fatal(err)
	}
}

// file makes a file with synced content; its name is not synced.
func (h host) file(path, text string) {
	h.t.Helper()
	f := h.open(path)
	h.write(f, 0, text)
	h.ok(f.Sync(), f.Close())
}

func (h host) open(path string) *FileHandle {
	h.t.Helper()
	f, err := h.OpenFile(path, os.O_CREATE|os.O_RDWR)
	h.ok(err)
	return f
}

func (h host) write(f *FileHandle, at int64, text string) {
	h.t.Helper()
	_, err := f.Seek(at, 0)
	h.ok(err)
	_, err = f.Write([]byte(text))
	h.ok(err)
}

// failDirSync is an fsync of the directory that fails and loses its changes.
func (h host) failDirSync(dir string) {
	h.t.Helper()
	h.SetDirSyncFaultLoses(true)
	h.ArmDirSyncFaultForPath(dir)
	if err := h.DirSync(dir); !errors.Is(err, ErrFault) {
		h.t.Fatalf("the armed fsync returned %v", err)
	}
}

// files returns the paths of all files, or their content when that is asked.
func (h host) files(content bool) string {
	img := h.Snapshot()
	out := make([]string, 0, len(img))
	for _, p := range slices.Sorted(maps.Keys(img)) {
		if content {
			p += "=" + string(img[p])
		}
		out = append(out, p)
	}
	return strings.Join(out, " ")
}

// size returns the size of the file at path.
func (h host) size(path string) string {
	h.t.Helper()
	b, err := h.ReadFile(path)
	h.ok(err)
	return strconv.Itoa(len(b))
}

// sector is a sector full of c.
func sector(c string) string { return strings.Repeat(c, sectorSize) }

// everything keeps every sector and the new size.
func everything(h host) {
	h.CrashHostSectors(func(string, int64) bool { return true }, func(string) bool { return true })
}

// outcomeCases has for each outcome what the disk may leave after steps with it, and without it.
var outcomeCases = []struct {
	o       Outcome
	name    string
	run     func(h host) string
	without []string // all that is possible when every outcome is forbidden
	with    []string // and what this one adds
}{
	{OutcomeNamesSurvive, "new names", func(h host) string {
		h.file("/d/a", "")
		h.ok(h.MkdirAll("/d/n", 0))
		h.file("/d/n/b", "")
		h.CrashHost()
		return h.files(false)
	}, []string{""}, []string{"/d/a", "/d/a /d/n/b"}},

	{OutcomeDirsUnordered, "renames in two directories", func(h host) string {
		h.file("/d/a", "")
		h.file("/e/x", "")
		h.ok(h.DirSync("/d"), h.DirSync("/e"), h.Rename("/d/a", "/d/b"), h.Rename("/e/x", "/e/y"))
		h.CrashHost()
		return h.files(false)
	}, []string{"/d/a /e/x", "/d/b /e/x", "/d/b /e/y"}, []string{"/d/a /e/y"}},

	{OutcomeDirsUnordered, "fsync of the second", func(h host) string {
		h.file("/d/a", "")
		h.file("/e/x", "")
		h.ok(h.DirSync("/d"), h.DirSync("/e"), h.Rename("/d/a", "/d/b"), h.Rename("/e/x", "/e/y"), h.DirSync("/e"))
		h.CrashHost()
		return h.files(false)
	}, []string{"/d/b /e/y"}, []string{"/d/a /e/y"}},

	{OutcomeInnerNames, "rename inside, then of the directory", func(h host) string {
		h.file("/d/s/1", "")
		h.ok(h.DirSync("/d/s"), h.Rename("/d/s/1", "/d/s/2"), h.Rename("/d/s", "/d/r"), h.DirSync("/d"))
		h.CrashHost()
		return h.files(false)
	}, []string{"/d/r/2"}, []string{"/d/r/1"}},

	{OutcomeOldNameReturns, "lost rename, new name made anew", func(h host) string {
		h.file("/d/a", "old")
		h.ok(h.DirSync("/d"), h.Rename("/d/a", "/d/b"))
		h.failDirSync("/d")
		h.ok(h.Remove("/d/b"))
		h.file("/d/b", "new")
		h.ok(h.DirSync("/d"))
		h.CrashHost()
		return h.files(true)
	}, []string{"/d/b=new"}, []string{"/d/a=old /d/b=new"}},

	{OutcomeHalfRename, "failed fsync of the old directory", func(h host) string {
		h.file("/d/a", "")
		h.ok(h.DirSync("/d"), h.Rename("/d/a", "/e/a"))
		h.failDirSync("/d")
		h.ok(h.DirSync("/e"), h.DirSync("/d"))
		h.CrashHost()
		return h.files(false)
	}, []string{"/e/a"}, []string{"/d/a /e/a"}},

	{OutcomeOlderSector, "a sector written five times", func(h host) string {
		f := h.open("/d/f")
		h.write(f, 0, sector("0"))
		h.ok(f.Sync(), h.DirSync("/d"))
		for _, c := range []string{"1", "2", "3", "4", "5"} {
			h.write(f, 0, sector(c))
		}
		everything(h)
		return h.files(true)[4:6]
	}, []string{"=5"}, []string{"=1", "=2", "=3", "=4"}},

	{OutcomePartialSync, "fsync in flight", func(h host) string {
		f := h.open("/d/f")
		h.write(f, 0, sector("0"))
		h.ok(f.Sync(), h.DirSync("/d"))
		h.write(f, 0, sector("1")+sector("1"))
		h.SyncBegun("/d/f")
		h.CrashHost()
		s := h.files(true)[5:]
		if len(s) == sectorSize {
			return s[:1]
		}
		return strings.ReplaceAll(s[:1]+s[sectorSize:sectorSize+1], "\x00", "z")
	}, []string{"0"}, []string{"1", "01", "0z", "11", "1z"}},

	{OutcomeStaleBlocks, "a file grown over a removed one", func(h host) string {
		h.file("/d/o", sector("o"))
		h.ok(h.DirSync("/d"), h.Remove("/d/o"))
		f := h.open("/d/f")
		h.ok(f.Sync(), h.DirSync("/d"))
		h.write(f, 0, sector("1"))
		h.CrashHostSectors(func(string, int64) bool { return false }, func(string) bool { return true })
		return strings.ReplaceAll(h.files(true)[4:6], "\x00", "z")
	}, []string{"=z"}, []string{"=o"}},

	{OutcomeSegmentSize, "a segment grown by three blocks", func(h host) string {
		f := h.open("/d/1.wal")
		h.write(f, 0, sector("0"))
		h.ok(f.Sync(), h.DirSync("/d"))
		h.write(f, sectorSize, strings.Repeat("1", 3*blockSize))
		everything(h)
		return h.size("/d/1.wal")
	}, []string{"12800"}, []string{"4096", "8192", "12288"}},

	{OutcomeSegmentNames, "two segments removed", func(h host) string {
		h.file("/d/1.wal", "")
		h.file("/d/2.wal", "")
		h.ok(h.DirSync("/d"), h.Remove("/d/1.wal"), h.Remove("/d/2.wal"))
		h.CrashHost()
		return h.files(false)
	}, []string{"/d/1.wal /d/2.wal", "/d/2.wal", ""}, []string{"/d/1.wal"}},
}

// TestOutcomes: across seeds, the disk leaves exactly what each outcome allows, all of it, and
// without the outcome exactly the rest. The same seed gives the same.
func TestOutcomes(t *testing.T) {
	testfw.Begin(t)
	covered := map[Outcome]bool{}
	for _, tc := range outcomeCases {
		covered[tc.o] = true
		t.Run(tc.name, func(t *testing.T) {
			for _, allowed := range []bool{false, true} {
				want, outcomes := tc.without, []Outcome{}
				if allowed {
					want, outcomes = append(slices.Clone(want), tc.with...), []Outcome{tc.o}
				}
				seen := map[string]bool{}
				var hits int64
				for seed := range uint64(300) {
					h := newHost(t, seed, outcomes...)
					got := tc.run(h)
					seen[got] = true
					hits += h.OutcomeCount(tc.o)
					if seed < 10 {
						if again := tc.run(newHost(t, seed, outcomes...)); again != got {
							t.Fatalf("seed %d gives %q and %q", seed, got, again)
						}
					}
				}
				slices.Sort(want)
				if got := slices.Sorted(maps.Keys(seen)); !slices.Equal(got, want) {
					t.Errorf("allowed %t: %q, want %q", allowed, got, want)
				}
				if (hits > 0) != allowed {
					t.Errorf("allowed %t: it happened %d times", allowed, hits)
				}
			}
		})
	}
	if len(covered) != int(outcomeCount) {
		t.Errorf("%d of %d outcomes have a case", len(covered), outcomeCount)
	}
	d := NewDisk(1, 0)
	for o := range outcomeCount {
		if d.outcomes.off[o] != (o == OutcomeStaleBlocks) {
			t.Errorf("outcome %d: off is %t on a new disk", o, d.outcomes.off[o])
		}
	}
}

// protocols are ways to write something durably, each in a right form and in a broken one that
// only one outcome finds out. A protocol returns what its reader takes for wrong after the crash.
var protocols = []struct {
	name string
	o    Outcome
	run  func(h host, broken bool) error
}{
	// A file says that the work is done. Broken: it is made before the work, on the ground that a
	// name is not there before its fsync, and that comes after the work.
	{"unsynced mark", OutcomeNamesSurvive, func(h host, broken bool) error {
		h.file("/d/f", "half")
		h.ok(h.DirSync("/d"))
		if !broken {
			h.file("/d/f", "full")
		}
		h.file("/d/done", "")
		h.CrashHost()
		if got, _ := h.ReadFile("/d/f"); h.Exists("/d/done") && string(got) != "full" {
			return errors.New("the mark is there without the work")
		}
		return nil
	}},
	// A commit file in one directory names data in another. Broken: no fsync of the first.
	{"data before commit", OutcomeDirsUnordered, func(h host, broken bool) error {
		h.file("/d/tmp", "data")
		h.ok(h.DirSync("/d"), h.Rename("/d/tmp", "/d/data"))
		if !broken {
			h.ok(h.DirSync("/d"))
		}
		h.file("/e/commit", "")
		h.ok(h.DirSync("/e"))
		h.CrashHost()
		if !h.Exists("/d/data") {
			return errors.New("the commit is there without the data")
		}
		return nil
	}},
	// A staging directory is filled, and published by a rename. Broken: no fsync of it.
	{"staging directory", OutcomeInnerNames, func(h host, broken bool) error {
		h.file("/d/s/tmp", "data")
		h.ok(h.DirSync("/d/s"), h.Rename("/d/s/tmp", "/d/s/data"))
		if !broken {
			h.ok(h.DirSync("/d/s"))
		}
		h.ok(h.Rename("/d/s", "/d/live"), h.DirSync("/d"))
		h.CrashHost()
		if !h.Exists("/d/live/data") {
			return errors.New("the published directory lacks its file")
		}
		return nil
	}},
	// The log moves to a new name; the fsync fails, and the move is done once more. A log
	// under the old name is taken for the store. Broken: the second time only the new name is
	// written again, and the old one is taken for gone.
	{"retried move", OutcomeOldNameReturns, func(h host, broken bool) error {
		h.file("/d/log", "old")
		h.ok(h.DirSync("/d"), h.Rename("/d/log", "/d/log.old"))
		h.failDirSync("/d")
		h.ok(h.Rename("/d/log.old", "/d/log.bak"))
		if !broken {
			h.file("/d/log", "")
			h.ok(h.Remove("/d/log"))
		}
		h.ok(h.DirSync("/d"))
		h.CrashHost()
		if h.Exists("/d/log") {
			return errors.New("the old log is back")
		}
		return nil
	}},
	// A file is moved out of a directory. Broken: the error of the fsync of that directory is
	// answered with another fsync.
	{"retried fsync of the old directory", OutcomeHalfRename, func(h host, broken bool) error {
		h.file("/d/a", "")
		h.ok(h.DirSync("/d"), h.Rename("/d/a", "/e/a"))
		h.failDirSync("/d")
		if !broken {
			h.file("/d/a", "")
			h.ok(h.Remove("/d/a"))
		}
		h.ok(h.DirSync("/e"), h.DirSync("/d"))
		h.CrashHost()
		if h.Exists("/d/a") {
			return errors.New("the moved file is still there")
		}
		return nil
	}},
	// A header is written with a mark for work in progress, and without it when the work is
	// done. Broken: it is written a third time in between, with a state that nobody reads.
	{"passing state", OutcomeOlderSector, func(h host, broken bool) error {
		f := h.open("/d/f")
		h.write(f, 0, sector("0"))
		h.ok(f.Sync(), h.DirSync("/d"))
		if broken {
			h.write(f, 0, sector("?"))
		}
		h.write(f, 0, sector("1"))
		everything(h)
		if got, _ := h.ReadFile("/d/f"); string(got) != sector("0") && string(got) != sector("1") {
			return errors.New("the header holds a state that was never meant to last")
		}
		return nil
	}},
	// A record of two sectors is replaced in place. Broken: without a copy of the old one.
	{"overwrite in place", OutcomePartialSync, func(h host, broken bool) error {
		f := h.open("/d/f")
		h.write(f, 0, sector("0")+sector("0"))
		h.ok(f.Sync())
		h.file("/d/copy", sector("0")+sector("0"))
		h.ok(h.DirSync("/d"))
		h.write(f, 0, sector("1")+sector("1"))
		h.SyncBegun("/d/f")
		h.CrashHost()
		got, _ := h.ReadFile("/d/f")
		if whole := got[0] == got[sectorSize]; !whole && broken {
			return errors.New("the record is half old and half new")
		}
		return nil
	}},
	// Records at the end of a file, as long as they are not zero. Broken: without a number in
	// them that says which file they belong to.
	{"end of a log", OutcomeStaleBlocks, func(h host, broken bool) error {
		record := func(file string) string {
			if broken {
				file = "r"
			}
			return sector(file)
		}
		h.file("/d/1", record("1"))
		h.ok(h.DirSync("/d"), h.Remove("/d/1"))
		f := h.open("/d/2")
		h.ok(f.Sync(), h.DirSync("/d"))
		h.write(f, 0, record("2"))
		h.CrashHostSectors(func(string, int64) bool { return false }, func(string) bool { return true })
		if got, _ := h.ReadFile("/d/2"); bytes.HasPrefix(got, []byte(record("2"))) {
			return errors.New("a record is read that never reached the disk")
		}
		return nil
	}},
	// A record of three blocks is appended to a log, whose size tells if it is there. Broken: the
	// space is not made before, durably.
	{"size as commit", OutcomeSegmentSize, func(h host, broken bool) error {
		const size = 3 * blockSize
		f := h.open("/d/1.wal")
		if !broken {
			h.ok(f.Truncate(size))
		}
		h.ok(f.Sync(), h.DirSync("/d"))
		h.write(f, 0, strings.Repeat("1", size))
		everything(h)
		if got := h.size("/d/1.wal"); got != "0" && got != strconv.Itoa(size) {
			return fmt.Errorf("%s bytes of the record are there", got)
		}
		return nil
	}},
	// The oldest segments of a log are removed, the lowest number first, and a gap between numbers is
	// taken for damage. Broken: no fsync after each.
	{"segments in a row", OutcomeSegmentNames, func(h host, broken bool) error {
		for _, p := range []string{"/d/1.wal", "/d/2.wal", "/d/3.wal"} {
			h.file(p, "")
		}
		h.ok(h.DirSync("/d"), h.Remove("/d/1.wal"))
		if !broken {
			h.ok(h.DirSync("/d"))
		}
		h.ok(h.Remove("/d/2.wal"))
		h.CrashHost()
		if h.Exists("/d/1.wal") && !h.Exists("/d/2.wal") {
			return errors.New("segment 2 is missing")
		}
		return nil
	}},
}

// TestSegmentNamesKeepTheOrderOfOneName: a segment that is removed, made anew and renamed is there
// under one name, with all that this needs, or as it was at one of these steps.
func TestSegmentNamesKeepTheOrderOfOneName(t *testing.T) {
	testfw.Begin(t)
	seen := map[string]bool{}
	for seed := range uint64(300) {
		h := newHost(t, seed, OutcomeNamesSurvive, OutcomeDirsUnordered, OutcomeSegmentNames)
		h.file("/d/1.wal", "old")
		h.ok(h.DirSync("/d"), h.Remove("/d/1.wal"))
		h.file("/d/1.wal", "new")
		h.ok(h.Rename("/d/1.wal", "/d/2.wal"))
		h.CrashHost()
		seen[h.files(true)] = true
	}
	want := []string{"", "/d/1.wal=new", "/d/1.wal=old", "/d/2.wal=new"}
	if got := slices.Sorted(maps.Keys(seen)); !slices.Equal(got, want) {
		t.Errorf("the disk leaves %q, want %q", got, want)
	}
}

// TestOutcomesFindBrokenProtocols: each broken protocol fails with its outcome, and with no other;
// the right one never fails, with all of them.
func TestOutcomesFindBrokenProtocols(t *testing.T) {
	testfw.Begin(t)
	const seeds = 100
	for i, tc := range protocols {
		if tc.o != Outcome(i) {
			t.Fatalf("protocol %d is of outcome %d", i, tc.o)
		}
		t.Run(tc.name, func(t *testing.T) {
			all, others := make([]Outcome, 0, outcomeCount), make([]Outcome, 0, outcomeCount)
			for o := range outcomeCount {
				all = append(all, o)
				if o != tc.o {
					others = append(others, o)
				}
			}
			failures := func(broken bool, allowed ...Outcome) (n int) {
				for seed := range uint64(seeds) {
					if tc.run(newHost(t, seed, allowed...), broken) != nil {
						n++
					}
				}
				return n
			}
			if n := failures(false, all...); n != 0 {
				t.Errorf("the right protocol failed with %d of %d seeds", n, seeds)
			}
			if n := failures(true, others...); n != 0 {
				t.Errorf("the broken one failed with %d of %d seeds without its outcome", n, seeds)
			}
			if n := failures(true, tc.o); n == 0 {
				t.Errorf("no seed of %d found the broken one", seeds)
			}
		})
	}
}

// TestSyncedChangeCarriesTheRename: a file is renamed out of a directory, and its old name is made
// anew there. The fsync of that directory makes both durable: an undone rename would leave the
// file without a name, or take the new one away.
func TestSyncedChangeCarriesTheRename(t *testing.T) {
	testfw.Begin(t)
	for seed := range uint64(50) {
		h := host{NewDisk(seed, 0), t}
		h.ok(h.MkdirAll("/d", 0), h.MkdirAll("/e", 0))
		h.file("/d/a", "old")
		h.ok(h.DirSync("/d"), h.Rename("/d/a", "/e/a"))
		h.file("/d/a", "new")
		h.ok(h.DirSync("/d"))
		h.CrashHost()
		if got := h.files(true); got != "/d/a=new /e/a=old" {
			t.Fatalf("seed %d: %s", seed, got)
		}
	}
}

// TestDirectoryWithTwoNames: a rename of a directory of which only the new name reached the disk
// leaves two directories, each complete, and a change in one does not show in the other.
func TestDirectoryWithTwoNames(t *testing.T) {
	testfw.Begin(t)
	seen := false
	for seed := range uint64(20) {
		h := newHost(t, seed, OutcomeHalfRename)
		h.file("/d/s/f", "1")
		h.ok(h.DirSync("/d/s"), h.Rename("/d/s", "/e/s"))
		h.failDirSync("/d")
		h.ok(h.DirSync("/e"))
		h.CrashHost()
		if !h.Exists("/d/s") {
			continue
		}
		seen = true
		if _, links, err := h.identity("/d/s/f"); links != 2 || err != nil {
			t.Errorf("the file has %d links, %v, want 2", links, err)
		}
		h.ok(h.Remove("/d/s/f"), h.DirSync("/d/s"))
		h.CrashHost()
		if got := h.files(true); got != "/e/s/f=1" {
			t.Errorf("seed %d: %s, want /e/s/f=1", seed, got)
		}
	}
	if !seen {
		t.Error("no seed left the old name")
	}
}

// TestRenameEdges: a rename onto itself changes nothing, and a directory does not go into itself.
// The root stays, and there is nothing at the empty path.
func TestRenameEdges(t *testing.T) {
	testfw.Begin(t)
	h := newHost(t, 1)
	h.file("/d/s/f", "1")
	h.ok(h.DirSync("/d/s"), h.Rename("/d/s", "/d/s"), h.Rename("/d/s/f", "/d/s/f"))
	if err := h.Rename("/d/s", "/d/s/t"); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the rename of a directory into itself returned %v", err)
	}
	for _, p := range []string{"", ".", "/"} { // nothing, or the root
		h.ok(h.RemoveAll(p))
	}
	h.ok(h.Remove(""))
	h.CrashHost()
	if got := h.files(true); got != "/d/s/f=1" {
		t.Errorf("the disk holds %s", got)
	}
}
