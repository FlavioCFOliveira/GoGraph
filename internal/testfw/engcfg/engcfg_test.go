package engcfg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// storageFields returns the storage fields the task lists, by Go field
// name; Streams is drawn for paged.Options only.
func storageFields() []string {
	return []string{
		"PageCacheBytes", "MemoryBudgetBytes", "EvictionReserve", "WriteBackWorkers",
		"PrefetchWorkers", "PrefetchQueueLen", "Streams", "CheckpointWALBytes",
		"CheckpointInterval", "CheckpointRateBytesPerSec", "WALBufferBytes",
		"UndoRetentionBytes", "PurgeMaxTxs", "PurgeMaxRecords", "IOMode", "WeightCopy",
		"SyncLatency",
	}
}

// engineFields returns the Cypher fields the task lists.
func engineFields() []string {
	return []string{
		"PlanCacheCapacity", "ParallelScanThreshold",
		"DisableHashJoin", "DisableRangeIndexSeek", "DisableIndexSeek",
		"DisableRelationshipIndexSeek", "DisablePrefixIndexSeek", "DisableBitmapIntersection",
		"DisableMinLabelScan", "DisableExpandLabelPush", "DisableExpandIntoSeek",
		"DisableJoinReorder", "DisableAnchorSwap", "DisableVarLengthPruning",
		"DisableParallelScan", "DisableParallelBackfill", "DisableAdjacencyCountRewrites",
		"EnableCyclicIntersect",
	}
}

// listedFields returns every field the task lists, GOMAXPROCS included.
func listedFields() []string {
	return append(append(storageFields(), engineFields()...), "GOMAXPROCS")
}

// allSuppressed returns every suppressible choice.
func allSuppressed() []string {
	return []string{ChoiceTinyCache, ChoiceDirectIO, ChoiceMultiWorker, ChoiceSmallWAL}
}

// checkFloors fails when o breaks a neutrality floor or a suppression of the
// package documentation.
func checkFloors(o *paged.Options, forStore, osBackend bool, suppressed []string) error {
	walBuf := o.WALBufferBytes
	if walBuf == 0 {
		walBuf = wal.DefaultBufferBytes
	}
	switch {
	case o.Streams != 0 && o.Streams < minStreams:
		return fmt.Errorf("streams %d below %d", o.Streams, minStreams)
	case o.UndoRetentionBytes > 0 && o.UndoRetentionBytes < minRetention:
		return fmt.Errorf("undo retention %d below %d", o.UndoRetentionBytes, minRetention)
	case o.MaxTxUndoBytes != 0 || o.UndoSpaceLimit != 0 || o.PageSize != 0:
		return errors.New("a semantic limit was drawn")
	case o.WeightCopy == record.WeightCopyOn:
		return errors.New("WeightCopyOn drawn")
	case o.IOMode != nil && *o.IOMode == pagefile.DirectIO && !osBackend:
		return errors.New("DirectIO drawn without the OS backend")
	}
	if o.MemoryBudgetBytes != 0 {
		arena := o.PageCacheBytes
		switch {
		case arena == 0 && forStore:
			arena = (o.MemoryBudgetBytes - walBuf) / 2
		case arena == 0:
			arena = paged.DefaultPageCacheBytes
		}
		if shared := o.MemoryBudgetBytes - arena; shared < walBuf+minHeadroom {
			return fmt.Errorf("budget %d leaves %d shared, below WAL %d + %d", o.MemoryBudgetBytes, shared, walBuf, minHeadroom)
		}
	}
	for _, s := range suppressed {
		switch s {
		case ChoiceTinyCache:
			if o.PageCacheBytes != 0 && o.PageCacheBytes < tinyCacheBytes {
				return fmt.Errorf("tinycache suppressed, page cache %d", o.PageCacheBytes)
			}
		case ChoiceDirectIO:
			if o.IOMode != nil && *o.IOMode == pagefile.DirectIO {
				return errors.New("directio suppressed, DirectIO drawn")
			}
		case ChoiceMultiWorker:
			if o.WriteBackWorkers != 1 || o.PrefetchWorkers != 1 {
				return fmt.Errorf("multiworker suppressed, %d write-back and %d prefetch workers", o.WriteBackWorkers, o.PrefetchWorkers)
			}
		case ChoiceSmallWAL:
			if o.WALBufferBytes != 0 && o.WALBufferBytes < wal.DefaultBufferBytes {
				return fmt.Errorf("smallwal suppressed, WAL buffer %d", o.WALBufferBytes)
			}
		}
	}
	return nil
}

// TestDrawsAreValid draws storage options many times and requires each to
// pass paged.Options.Validate (store draws: at both ends of the store-sized
// arena) and to keep the floors and suppressions.
func TestDrawsAreValid(t *testing.T) {
	testfw.Begin(t)
	cases := []struct {
		name     string
		forStore bool
		os       bool
		suppress []string
		draws    int
	}{
		{"paged", false, false, nil, 10_000},
		{"paged/os", false, true, nil, 2_000},
		{"paged/suppress-all", false, true, allSuppressed(), 2_000},
		{"store", true, false, nil, 2_000},
		{"store/os/suppress-all", true, true, allSuppressed(), 2_000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			d := newWithPins(t, env, "")
			if tc.os {
				d.OSBackend()
			}
			d.Suppress(tc.suppress...)
			for i := range tc.draws {
				o, c := d.drawStorage("x", tc.forStore)
				var err error
				if tc.forStore {
					err = validateStoreSized(&o)
				} else {
					err = o.Validate()
				}
				if err == nil {
					err = checkFloors(&o, tc.forStore, tc.os, tc.suppress)
				}
				if err != nil {
					t.Fatalf("draw %d: %v\n%s", i, err, c)
				}
			}
		})
	}
}

// TestEveryFieldVaries requires every listed field to take at least two
// distinct values over 1 000 draws through the public API. SyncLatency is
// not randomised (it follows the declared backend) and is checked separately.
func TestEveryFieldVaries(t *testing.T) {
	env := testfw.Begin(t)
	d := New(t, env).OSBackend()
	seen := make(map[string]map[string]bool)
	tally := func(c Choice) {
		for _, f := range c.fields {
			if seen[f.name] == nil {
				seen[f.name] = make(map[string]bool)
			}
			seen[f.name][f.value] = true
		}
	}
	const draws = 1000
	for range draws {
		_, pc := d.Paged()
		tally(pc)
		_, ec := d.Engine()
		tally(ec)
		n := d.GOMAXPROCS()
		tally(Choice{fields: []choiceField{{"GOMAXPROCS", strconv.Itoa(n)}}})
	}
	storeSeen := make(map[string]map[string]bool)
	for range draws {
		_, sc := Store[string, float64](d)
		for _, f := range sc.fields {
			if storeSeen[f.name] == nil {
				storeSeen[f.name] = make(map[string]bool)
			}
			storeSeen[f.name][f.value] = true
		}
	}
	for _, f := range listedFields() {
		want := 2
		if f == "SyncLatency" {
			want = 1
		}
		if got := len(seen[f]); got < want {
			t.Errorf("paged/engine field %s: %d distinct values over %d draws, want >= %d: %v", f, got, draws, want, seen[f])
		}
		if f == "Streams" || !slices.Contains(storageFields(), f) {
			continue
		}
		if got := len(storeSeen[f]); got < want {
			t.Errorf("store field %s: %d distinct values over %d draws, want >= %d", f, got, draws, want)
		}
	}
	if _, ok := storeSeen["Streams"]; ok {
		t.Error("Store drew Streams, a paged-only field")
	}
	if !seen["SyncLatency"]["true"] {
		t.Error("SyncLatency not set on a declared OS backend")
	}
}

// pinCase is one pin and the value it must force on every draw.
type pinCase struct {
	pin  string
	got  func(*Drawer) string
	want string
}

// pagedAndStore returns two pin cases for a storage field, one per draw kind.
func pagedAndStore(pin, want string, field func(o paged.Options) string, storeField func(o store.Options[string, float64]) string) []pinCase {
	return []pinCase{
		{pin, func(d *Drawer) string { o, _ := d.Paged(); return field(o) }, want},
		{pin, func(d *Drawer) string { o, _ := Store[string, float64](d); return storeField(o) }, want},
	}
}

// itoa64 renders an int64.
func itoa64(n int64) string { return strconv.FormatInt(n, 10) }

// modeName renders an IOMode pointer.
func modeName(m *pagefile.IOMode) string {
	if m == nil {
		return "default"
	}
	return m.String()
}

// pinCases covers every pin key.
func pinCases() []pinCase {
	type po = paged.Options
	type so = store.Options[string, float64]
	var cs []pinCase
	add := func(c ...pinCase) { cs = append(cs, c...) }
	add(pagedAndStore("pagecache=2MiB", "2097152",
		func(o po) string { return itoa64(o.PageCacheBytes) }, func(o so) string { return itoa64(o.PageCacheBytes) })...)
	add(pagedAndStore("membudget=2048MiB", "2147483648",
		func(o po) string { return itoa64(o.MemoryBudgetBytes) }, func(o so) string { return itoa64(o.MemoryBudgetBytes) })...)
	add(pagedAndStore("evictreserve=7", "7",
		func(o po) string { return strconv.Itoa(o.EvictionReserve) }, func(o so) string { return strconv.Itoa(o.EvictionReserve) })...)
	add(pagedAndStore("wbworkers=8", "8",
		func(o po) string { return strconv.Itoa(o.WriteBackWorkers) }, func(o so) string { return strconv.Itoa(o.WriteBackWorkers) })...)
	add(pagedAndStore("pfworkers=8", "8",
		func(o po) string { return strconv.Itoa(o.PrefetchWorkers) }, func(o so) string { return strconv.Itoa(o.PrefetchWorkers) })...)
	add(pagedAndStore("pfqueue=7", "7",
		func(o po) string { return strconv.Itoa(o.PrefetchQueueLen) }, func(o so) string { return strconv.Itoa(o.PrefetchQueueLen) })...)
	add(pinCase{"streams=4000", func(d *Drawer) string { o, _ := d.Paged(); return strconv.Itoa(o.Streams) }, "4000"})
	add(pagedAndStore("ckptwal=1KiB", "1024",
		func(o po) string { return itoa64(o.CheckpointWALBytes) }, func(o so) string { return itoa64(o.CheckpointWALBytes) })...)
	add(pagedAndStore("ckptinterval=3s", "3s",
		func(o po) string { return o.CheckpointInterval.String() }, func(o so) string { return o.CheckpointInterval.String() })...)
	add(pagedAndStore("ckptrate=5000000", "5000000",
		func(o po) string { return itoa64(o.CheckpointRateBytesPerSec) }, func(o so) string { return itoa64(o.CheckpointRateBytesPerSec) })...)
	add(pagedAndStore("walbuf=4100KiB", "4198400",
		func(o po) string { return itoa64(o.WALBufferBytes) }, func(o so) string { return itoa64(o.WALBufferBytes) })...)
	add(pagedAndStore("undoretention=1500MiB", "1572864000",
		func(o po) string { return itoa64(o.UndoRetentionBytes) }, func(o so) string { return itoa64(o.UndoRetentionBytes) })...)
	add(pagedAndStore("purgetxs=3", "3",
		func(o po) string { return strconv.Itoa(o.PurgeMaxTxs) }, func(o so) string { return strconv.Itoa(o.PurgeMaxTxs) })...)
	add(pagedAndStore("purgerecords=33", "33",
		func(o po) string { return strconv.Itoa(o.PurgeMaxRecords) }, func(o so) string { return strconv.Itoa(o.PurgeMaxRecords) })...)
	add(pagedAndStore("iomode=directio", "DirectIO",
		func(o po) string { return modeName(o.IOMode) }, func(o so) string { return modeName(o.IOMode) })...)
	add(pagedAndStore("iomode=default", "default",
		func(o po) string { return modeName(o.IOMode) }, func(o so) string { return modeName(o.IOMode) })...)
	add(pagedAndStore("weightcopy=on", "on",
		func(o po) string { return weightCopyName(o.WeightCopy) }, func(o so) string { return weightCopyName(o.WeightCopy) })...)
	add(pinCase{"gomaxprocs=3", func(d *Drawer) string { return strconv.Itoa(d.GOMAXPROCS()) }, "3"})
	add(pinCase{"fs=sim", func(d *Drawer) string { v, ok := d.FS(); return fmt.Sprintf("%s %t", v, ok) }, "sim true"})
	add(pinCase{"plancache=5", func(d *Drawer) string { o, _ := d.Engine(); return strconv.Itoa(o.PlanCacheCapacity) }, "5"})
	add(pinCase{"parallelthreshold=7", func(d *Drawer) string { o, _ := d.Engine(); return strconv.Itoa(o.ParallelScanThreshold) }, "7"})
	for i := range numToggles {
		name := toggleFields(&cypher.EngineOptions{})[i].name
		get := func(d *Drawer) string {
			o, _ := d.Engine()
			return strconv.FormatBool(*toggleFields(&o)[i].p)
		}
		add(pinCase{"toggle." + name + "=on", get, "true"})
	}
	add(pinCase{"toggle.DisableHashJoin=off", func(d *Drawer) string { o, _ := d.Engine(); return strconv.FormatBool(o.DisableHashJoin) }, "false"})
	return cs
}

// TestPinOverrides requires every pin key to force its field on every one of
// several draws, so a coincidental draw cannot pass for an override.
func TestPinOverrides(t *testing.T) {
	testfw.Begin(t)
	const repeats = 20
	for _, tc := range pinCases() {
		t.Run(tc.pin, func(t *testing.T) {
			env := testfw.Begin(t)
			d := newWithPins(t, env, tc.pin).OSBackend()
			for i := range repeats {
				if got := tc.got(d); got != tc.want {
					t.Fatalf("draw %d with pin %s: got %s, want %s", i, tc.pin, got, tc.want)
				}
			}
		})
	}
	t.Run("fs unpinned", func(t *testing.T) {
		env := testfw.Begin(t)
		if v, ok := newWithPins(t, env, "pagecache=2MiB").FS(); ok || v != "" {
			t.Fatalf("FS() = %q, %v without an fs pin", v, ok)
		}
	})
}

// TestParsePins checks the pin syntax: accepted forms and every refusal.
func TestParsePins(t *testing.T) {
	testfw.Begin(t)
	good := []struct {
		in   string
		key  string
		want int64
	}{
		{"pagecache=4KiB", pinPageCache, 4 << 10},
		{" pagecache = 3MiB , walbuf=8MiB", pinPageCache, 3 << 20},
		{"ckptrate=-1", pinCkptRate, -1},
		{"undoretention=-2MiB", pinUndoRetention, -2 << 20},
		{"ckptinterval=1ms", pinCkptInterval, int64(time.Millisecond)},
		{"toggle.EnableCyclicIntersect=off", "toggle.EnableCyclicIntersect", 0},
	}
	for _, tc := range good {
		t.Run("good/"+tc.in, func(t *testing.T) {
			testfw.Begin(t)
			ps, err := parsePins(tc.in)
			if err != nil {
				t.Fatalf("parsePins(%q): %v", tc.in, err)
			}
			if p, ok := ps.get(tc.key); !ok || p.num != tc.want {
				t.Fatalf("parsePins(%q)[%s] = %d, %v; want %d", tc.in, tc.key, p.num, ok, tc.want)
			}
		})
	}
	t.Run("good/enums", func(t *testing.T) {
		testfw.Begin(t)
		ps, err := parsePins("iomode=NoCache,weightcopy=OFF,fs=os")
		if err != nil {
			t.Fatalf("parsePins: %v", err)
		}
		if p, _ := ps.get(pinIOMode); p.mode == nil || *p.mode != pagefile.NoCache {
			t.Fatalf("iomode=NoCache parsed to %v", p.mode)
		}
		if p, _ := ps.get(pinWeightCopy); p.wc != record.WeightCopyOff {
			t.Fatalf("weightcopy=OFF parsed to %d", p.wc)
		}
		if p, _ := ps.get(pinFS); p.str != "os" {
			t.Fatalf("fs=os parsed to %q", p.str)
		}
		if ps, err = parsePins("iomode=default"); err != nil {
			t.Fatalf("parsePins: %v", err)
		}
		if p, ok := ps.get(pinIOMode); !ok || p.mode != nil {
			t.Fatalf("iomode=default parsed to %v, %v; want nil, true", p.mode, ok)
		}
	})
	bad := []struct{ in, mention string }{
		{"bogus=1", `unknown key "bogus"`},
		{"toggle.DisableNothing=on", `unknown key "toggle.DisableNothing"`},
		{"toggle.MaxResultRows=on", `unknown key "toggle.MaxResultRows"`},
		{"pagecache", "not key=value"},
		{"pagecache=", "not key=value"},
		{"=4", "not key=value"},
		{"pagecache=1MiB,,walbuf=8MiB", "not key=value"},
		{"pagecache=1MiB,pagecache=2MiB", "given twice"},
		{"pagecache=1GiB", "pagecache=1GiB"},
		{"pagecache=9223372036854775807MiB", "overflows"},
		{"wbworkers=two", "wbworkers=two"},
		{"gomaxprocs=0", ">= 1"},
		{"plancache=-1", ">= 0"},
		{"parallelthreshold=-5", ">= 0"},
		{"ckptinterval=5", "ckptinterval=5"},
		{"iomode=mmap", "want default, buffered"},
		{"weightcopy=maybe", "want default, on or off"},
		{"toggle.DisableHashJoin=yes", "want on or off"},
	}
	for _, tc := range bad {
		t.Run("bad/"+tc.in, func(t *testing.T) {
			testfw.Begin(t)
			_, err := parsePins(tc.in)
			if !errors.Is(err, errPin) {
				t.Fatalf("parsePins(%q) error %v, want one wrapping errPin", tc.in, err)
			}
			if !strings.Contains(err.Error(), tc.mention) {
				t.Fatalf("parsePins(%q) error %q does not mention %q", tc.in, err, tc.mention)
			}
		})
	}
}

// TestChoiceString checks the one-line rendering the NOTE line carries.
func TestChoiceString(t *testing.T) {
	env := testfw.Begin(t)
	d := newWithPins(t, env, "").OSBackend()
	_, pc := d.Paged()
	_, sc := Store[string, float64](d)
	_, ec := d.Engine()
	for _, c := range []Choice{pc, sc, ec} {
		s := c.String()
		if strings.ContainsAny(s, "\n;") {
			t.Fatalf("Choice.String() %q contains a newline or semicolon", s)
		}
		if !strings.HasPrefix(s, "engcfg."+c.kind+"{") || !strings.HasSuffix(s, "}") {
			t.Fatalf("Choice.String() %q: want engcfg.%s{...}", s, c.kind)
		}
	}
	if got := formatSize(3 << 20); got != "3MiB" {
		t.Fatalf("formatSize(3MiB) = %q", got)
	}
	if got := formatSize(5 << 10); got != "5KiB" {
		t.Fatalf("formatSize(5KiB) = %q", got)
	}
	if got := formatSize(-1); got != "-1" {
		t.Fatalf("formatSize(-1) = %q", got)
	}
}

// TestGOMAXPROCSRestored requires the drawn GOMAXPROCS to apply during the
// test and the previous value to return when it ends.
func TestGOMAXPROCSRestored(t *testing.T) {
	testfw.Begin(t)
	before := runtime.GOMAXPROCS(0)
	pinned := 1
	if before == 1 {
		pinned = 2
	}
	t.Run("pinned", func(t *testing.T) {
		env := testfw.Begin(t)
		d := newWithPins(t, env, "gomaxprocs="+strconv.Itoa(pinned))
		if n := d.GOMAXPROCS(); n != pinned || runtime.GOMAXPROCS(0) != pinned {
			t.Fatalf("GOMAXPROCS() = %d, runtime %d; want %d", n, runtime.GOMAXPROCS(0), pinned)
		}
	})
	if got := runtime.GOMAXPROCS(0); got != before {
		t.Fatalf("GOMAXPROCS after the pinned subtest = %d, want %d restored", got, before)
	}
	t.Run("drawn", func(t *testing.T) {
		env := testfw.Begin(t)
		n := newWithPins(t, env, "").GOMAXPROCS()
		if n < 1 || n > maxGOMAXPROCS || runtime.GOMAXPROCS(0) != n {
			t.Fatalf("GOMAXPROCS() = %d, runtime %d; want it applied in [1, %d]", n, runtime.GOMAXPROCS(0), maxGOMAXPROCS)
		}
	})
	if got := runtime.GOMAXPROCS(0); got != before {
		t.Fatalf("GOMAXPROCS after the drawn subtest = %d, want %d restored", got, before)
	}
}

// ─── child-process tests ─────────────────────────────────────────────────────

const (
	// innerEnv selects the TestInner* tests and their mode; they run only in
	// a child process started by a parent test of this file.
	innerEnv = "GOGRAPH_ENGCFG_INNER"
	// childTimeout bounds every child process.
	childTimeout = 2 * time.Minute
)

// runChild runs TestInner in this test binary with GOGRAPH_TEST_PIN=pin and
// the inner mode, and returns its combined output and exit status.
func runChild(t *testing.T, env *testfw.Env, mode, pin string) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), childTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInner$", "-test.count=1", "-test.v") //nolint:gosec // G204: re-executes this test binary
	// atexit_sleep_ms=0 removes the race runtime's one-second exit sleep from
	// every passing child (racefini runs only on exit status 0); the parent's
	// other GORACE options are kept (rmp #3704).
	goRace := "atexit_sleep_ms=0"
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if k == "GORACE" {
			if v = strings.TrimSpace(v); v != "" {
				goRace = v + " " + goRace
			}
			continue
		}
		if strings.HasPrefix(k, "GOGRAPH_TEST_") || k == innerEnv || k == "TMPDIR" {
			continue
		}
		cmd.Env = append(cmd.Env, kv)
	}
	cmd.Env = append(cmd.Env, innerEnv+"="+mode, "GOGRAPH_TEST_PIN="+pin, "TMPDIR="+env.TempDir(), "GORACE="+goRace)
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return buf.String(), 0
	case errors.As(err, &exitErr):
		return buf.String(), exitErr.ExitCode()
	}
	t.Fatalf("run child: %v\n%s", err, buf.String())
	return "", 0
}

// TestInner runs in a child process only, in the mode named by innerEnv:
// "draw" (New and a draw), "suppress:<choice>", "note" (every draw, then a
// deliberate failure that prints the NOTE line), "late-suppress" and
// "bad-suppress".
func TestInner(t *testing.T) {
	env := testfw.Begin(t)
	mode := os.Getenv(innerEnv)
	if mode == "" {
		t.Skip("inner test: runs only as a child process of a parent test")
	}
	d := New(t, env)
	switch {
	case mode == "draw":
		d.Paged()
	case strings.HasPrefix(mode, "suppress:"):
		d.Suppress(strings.TrimPrefix(mode, "suppress:"))
		d.Paged()
	case mode == "note":
		d.OSBackend()
		d.Paged()
		Store[string, float64](d)
		d.Engine()
		d.GOMAXPROCS()
		t.Error("deliberate failure: prints the NOTE line")
	case mode == "late-suppress":
		d.Engine()
		d.Suppress(ChoiceTinyCache)
	case mode == "bad-suppress":
		d.Suppress("hugecache")
	default:
		t.Fatalf("unknown inner mode %q", mode)
	}
}

// TestUnknownPinKeyFailsTest requires an unknown GOGRAPH_TEST_PIN key to
// fail the test that builds a Drawer, and a valid pin to let it pass.
func TestUnknownPinKeyFailsTest(t *testing.T) {
	env := testfw.Begin(t)
	out, code := runChild(t, env, "draw", "pagecache=8MiB,bogus=1")
	if code == 0 || !strings.Contains(out, "--- FAIL: TestInner") || !strings.Contains(out, `unknown key "bogus"`) {
		t.Fatalf("unknown pin key: exit %d, want a failed TestInner naming the key:\n%s", code, out)
	}
	out, code = runChild(t, env, "draw", "pagecache=8MiB")
	if code != 0 || !strings.Contains(out, "--- PASS: TestInner") {
		t.Fatalf("valid pin: exit %d, want TestInner to pass:\n%s", code, out)
	}
}

// TestSuppressedPinSkips requires a pin that forces a suppressed choice to
// skip the test with the pin named, and a pin that does not to let it run.
func TestSuppressedPinSkips(t *testing.T) {
	env := testfw.Begin(t)
	cases := []struct {
		pin, choice string
		skip        bool
	}{
		{"pagecache=1MiB", ChoiceTinyCache, true},
		{"iomode=directio", ChoiceDirectIO, true},
		{"wbworkers=2", ChoiceMultiWorker, true},
		{"pfworkers=0", ChoiceMultiWorker, true},
		{"walbuf=4MiB", ChoiceSmallWAL, true},
		{"pagecache=8MiB", ChoiceTinyCache, false},
		{"wbworkers=1,pfworkers=1", ChoiceMultiWorker, false},
	}
	for _, tc := range cases {
		t.Run(tc.pin+"/"+tc.choice, func(t *testing.T) {
			out, code := runChild(t, env, "suppress:"+tc.choice, tc.pin)
			if code != 0 {
				t.Fatalf("exit %d, want 0:\n%s", code, out)
			}
			skipped := strings.Contains(out, "--- SKIP: TestInner")
			named := strings.Contains(out, "GOGRAPH_TEST_PIN ") && strings.Contains(out, "selects choice "+tc.choice)
			switch {
			case tc.skip && (!skipped || !named || !strings.Contains(out, strings.Split(tc.pin, ",")[0])):
				t.Fatalf("want a skip naming pin %s and choice %s:\n%s", tc.pin, tc.choice, out)
			case !tc.skip && (skipped || !strings.Contains(out, "--- PASS: TestInner")):
				t.Fatalf("want TestInner to run and pass:\n%s", out)
			}
		})
	}
	t.Run("directio without OS backend", func(t *testing.T) {
		out, code := runChild(t, env, "draw", "iomode=directio")
		if code != 0 || !strings.Contains(out, "--- SKIP: TestInner") || !strings.Contains(out, "iomode=directio needs the operating-system backend") {
			t.Fatalf("exit %d, want a skip naming the pin:\n%s", code, out)
		}
	})
}

// TestDeclarationErrorsFailTest requires Suppress after a draw, and an
// unknown choice name, to fail the test.
func TestDeclarationErrorsFailTest(t *testing.T) {
	env := testfw.Begin(t)
	for _, tc := range []struct{ mode, mention string }{
		{"late-suppress", "Drawer.Suppress called after a draw"},
		{"bad-suppress", `Suppress("hugecache"): unknown choice`},
	} {
		out, code := runChild(t, env, tc.mode, "")
		if code == 0 || !strings.Contains(out, "--- FAIL: TestInner") || !strings.Contains(out, tc.mention) {
			t.Fatalf("mode %s: exit %d, want a failure mentioning %q:\n%s", tc.mode, code, tc.mention, out)
		}
	}
}

// TestReproduceNoteNamesEveryField requires the NOTE line of a failing test
// to carry every drawn field name of every draw kind.
func TestReproduceNoteNamesEveryField(t *testing.T) {
	env := testfw.Begin(t)
	out, code := runChild(t, env, "note", "")
	if code == 0 {
		t.Fatalf("child passed, want the deliberate failure:\n%s", out)
	}
	var note string
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, "NOTE: ") {
			note = line
		}
	}
	if note == "" {
		t.Fatalf("no NOTE line:\n%s", out)
	}
	for _, kind := range []string{"engcfg.paged{", "engcfg.store{", "engcfg.engine{", "engcfg.runtime{"} {
		if !strings.Contains(note, kind) {
			t.Errorf("NOTE line lacks %s: %s", kind, note)
		}
	}
	for _, f := range listedFields() {
		if !strings.Contains(note, " "+f+"=") && !strings.Contains(note, "{"+f+"=") {
			t.Errorf("NOTE line lacks field %s: %s", f, note)
		}
	}
}
