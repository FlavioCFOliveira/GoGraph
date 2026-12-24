package storecheck

// The checker's contract: invalid input and cancellation are errors, not
// findings; a report is OK with benign findings only; a level-2 check reads
// every byte of every data file and WAL file (Lucene
// BaseIndexFileFormatTestCase.testCheckIntegrityReadsAllBytes).
//
// Layer: short.

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// TestCheckInvalidInput: a missing seam, directory or level is refused with
// ErrInvalidInput before any I/O.
func TestCheckInvalidInput(t *testing.T) {
	env := testfw.Begin(t)
	b := simBackend(t, env)
	cases := []struct {
		name  string
		in    Input
		level Level
	}{
		{"no-fs", Input{WALFS: b.wal, Dir: b.dir}, LevelChecksum},
		{"no-walfs", Input{FS: b.fs, Dir: b.dir}, LevelChecksum},
		{"no-dir", Input{FS: b.fs, WALFS: b.wal}, LevelChecksum},
		{"level-0", b.input(), 0},
		{"level-4", b.input(), LevelCrossRef + 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Check(t.Context(), tc.in, tc.level); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("Check = %v, want ErrInvalidInput", err)
			}
		})
	}
}

// TestCheckNoStore: an empty directory yields findings (no control file, no
// data files), not an error.
func TestCheckNoStore(t *testing.T) {
	env := testfw.Begin(t)
	b := osBackend(t, env)
	rep := check(t, b.input(), LevelCrossRef)
	requireFinding(t, rep, KindWALControl, "", NoPage)
	requireFinding(t, rep, KindFile, fileName(pagefile.FileKindNodes), NoPage)
}

// TestCheckCancelled: a cancelled context stops a check with ctx's error.
func TestCheckCancelled(t *testing.T) {
	env := testfw.Begin(t)
	b := simBackend(t, env)
	closeStore(t, openStore(t, env, b))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Check(ctx, b.input(), LevelStructure); !errors.Is(err, context.Canceled) {
		t.Fatalf("Check with a cancelled context = %v, want context.Canceled", err)
	}
}

// TestReportVerdict: benign findings keep a report OK; corruption or a
// truncated report does not; String names level, kind, file, page and
// offset.
func TestReportVerdict(t *testing.T) {
	testfw.Begin(t)
	torn := Finding{Level: LevelChecksum, File: walFile, Page: NoPage, Offset: 10, Kind: KindTornTail, Detail: "torn"}
	bad := Finding{Level: LevelStructure, File: "pages/index.bin", Page: 7, Offset: 64, Kind: KindBTreeOrder, Detail: "keys"}
	cases := []struct {
		name string
		rep  Report
		ok   bool
	}{
		{"empty", Report{}, true},
		{"benign", Report{Findings: []Finding{torn}}, true},
		{"corrupt", Report{Findings: []Finding{torn, bad}}, false},
		{"truncated", Report{Truncated: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.rep.OK(); got != tc.ok {
				t.Fatalf("OK = %v, want %v", got, tc.ok)
			}
		})
	}
	if s := bad.String(); s != "L2 btree-order pages/index.bin page 7 off 64: keys" {
		t.Fatalf("String = %q", s)
	}
	if s := torn.String(); strings.Contains(s, "page") {
		t.Fatalf("String of a page-less finding = %q", s)
	}
}

// TestCheckFindingsBounded: a report keeps at most MaxFindings findings.
func TestCheckFindingsBounded(t *testing.T) {
	testfw.Begin(t)
	c := newChecker(t.Context(), Input{}, LevelChecksum)
	for range MaxFindings + 10 {
		c.add(KindChecksum, "f", 1, 0, "x")
	}
	if len(c.rep.Findings) != MaxFindings || !c.rep.Truncated {
		t.Fatalf("%d findings, truncated %v; want %d and true", len(c.rep.Findings), c.rep.Truncated, MaxFindings)
	}
}

// TestCheckReadsAllBytes: a level-2 check reads every byte of every data
// file, of the WAL control file and of every WAL segment, proved by the
// read log of faultfs wrappers around both seams.
func TestCheckReadsAllBytes(t *testing.T) {
	env := testfw.Begin(t)
	b := simBackend(t, env)
	o := openStore(t, env, b)
	applyWorkload(t, o, workload(env.Rand(), 80))
	closeStore(t, o)
	ctl := faultfs.NewController(faultfs.Config{Rand: env.Fork(), LogSize: 1 << 22})
	in := Input{FS: ctl.PageFS(b.fs), WALFS: ctl.WALFS(b.wal), Dir: b.dir}
	requireOK(t, check(t, in, LevelStructure))
	reads := map[string][][2]int64{}
	for _, op := range ctl.Log() {
		if op.Kind == faultfs.KindRead && op.Off >= 0 {
			reads[op.Path] = append(reads[op.Path], [2]int64{op.Off, op.Off + int64(op.Len)})
		}
	}
	if uint64(len(ctl.Log())) >= 1<<22 {
		t.Fatal("faultfs read log full: coverage cannot be proved")
	}
	segs := walSegments(t, b)
	kinds := pagefile.FileKinds()
	files := make([]string, 0, 1+len(kinds)+len(segs))
	files = append(files, filepath.Join(b.dir, walBaseName+".control"))
	for _, k := range kinds {
		files = append(files, dataPath(b, k))
	}
	files = append(files, segs...)
	for _, p := range files {
		size := fileSize(t, b, p)
		if gap, ok := uncovered(reads[p], size); !ok {
			t.Errorf("%s (%d bytes): byte %d never read", p, size, gap)
		}
	}
}

// uncovered returns the first byte of [0, size) no interval covers.
func uncovered(iv [][2]int64, size int64) (int64, bool) {
	slices.SortFunc(iv, func(a, b [2]int64) int {
		switch {
		case a[0] < b[0]:
			return -1
		case a[0] > b[0]:
			return 1
		}
		return 0
	})
	next := int64(0)
	for _, r := range iv {
		if r[0] > next {
			break
		}
		next = max(next, r[1])
	}
	if next >= size {
		return 0, true
	}
	return next, false
}

// TestBenignFindingsHideNoDamage: a power failure can tear more pages than a report holds, and
// a damaged page behind them is still in the report (rmp #4049).
func TestBenignFindingsHideNoDamage(t *testing.T) {
	testfw.Begin(t)
	c := &checker{rep: &Report{}}
	for range 2 * MaxFindings {
		c.add(KindTornPage, "pages/nodes.bin", 1, 8, "torn")
	}
	if !c.rep.OK() || c.rep.Truncated {
		t.Errorf("torn pages alone: %d findings, truncated %t; want a sound store", len(c.rep.Findings), c.rep.Truncated)
	}
	c.add(KindChecksum, "pages/nodes.bin", 2, 8, "damaged")
	if c.rep.OK() || c.rep.Truncated || c.rep.Findings[len(c.rep.Findings)-1].Kind != KindChecksum {
		t.Errorf("the damage behind the torn pages is not reported: %d findings, truncated %t", len(c.rep.Findings), c.rep.Truncated)
	}
}
