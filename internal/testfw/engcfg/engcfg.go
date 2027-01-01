package engcfg

import (
	"math/rand/v2"
	"strconv"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Choices a test can declare unsupported with [Drawer.Suppress].
const (
	// ChoiceTinyCache is a page cache below 4 MiB (256 pages), the size the
	// module's test graphs use (internal/lpgtest.PageCacheBytes).
	ChoiceTinyCache = "tinycache"
	// ChoiceDirectIO is the pagefile.DirectIO I/O mode.
	ChoiceDirectIO = "directio"
	// ChoiceMultiWorker is more than one page-cache write-back or prefetch
	// worker (a zero worker count selects a default above one).
	ChoiceMultiWorker = "multiworker"
	// ChoiceSmallWAL is a WAL buffer below wal.DefaultBufferBytes (16 MiB),
	// which lowers the largest committable transaction (half the buffer).
	ChoiceSmallWAL = "smallwal"
)

// Suppression bits, one per Choice* name.
const (
	bitTinyCache uint8 = 1 << iota
	bitDirectIO
	bitMultiWorker
	bitSmallWAL
)

// Draw bounds. Validity bounds come from paged.Options.Validate and the
// component constants it reads; the others bound the drawn range inside the
// valid one and keep the floors the package documentation states.
const (
	// tinyCacheBytes is the [ChoiceTinyCache] threshold.
	tinyCacheBytes = 256 * pagefile.PageSize
	// maxCacheFrames bounds a drawn page cache: 8192 pages, 128 MiB. The
	// arena is an anonymous mapping that becomes resident only as pages are
	// read, so the bound limits address space, not memory.
	maxCacheFrames = 8192
	// storeSizedMinFrames is the smallest arena a store-sized cache
	// (store.Options.PageCacheBytes 0) can get on any host:
	// paged.MinPageCacheBytes.
	storeSizedMinFrames = paged.MinPageCacheBytes / pagefile.PageSize
	// maxWorkers bounds the drawn write-back and prefetch workers.
	maxWorkers = 4
	// minStreams and maxStreams bound the drawn undo streams; the floor keeps
	// 64 concurrent writers possible.
	minStreams = 64
	maxStreams = 1024
	// minCkptWAL is the smallest drawn WAL checkpoint trigger outside the
	// extreme branch, which uses 1 byte.
	minCkptWAL = 64 << 10
	// minCkptRate and maxCkptRate bound a drawn positive checkpoint rate.
	minCkptRate = 1 << 20
	maxCkptRate = 256 << 20
	// maxWALBuffer bounds the drawn WAL buffer, allocated at open.
	maxWALBuffer = 32 << 20
	// minHeadroom is the smallest drawn memory-budget remainder above the
	// page cache and the WAL buffer: 256 MiB admits 64 concurrent writers
	// (paged write admission: shared / 16 / 256 KiB).
	minHeadroom = 256 << 20
	// minRetention keeps undo-retention revocation away from test workloads.
	minRetention = 1 << 30
	// maxPurgeTxs and minPurgeRecords, maxPurgeRecords bound the drawn purge
	// batch.
	maxPurgeTxs     = 2 * undo.DefaultPurgeMaxTxs
	minPurgeRecords = 64
	maxPurgeRecords = 2 * undo.DefaultPurgeMaxRecords
	// maxGOMAXPROCS bounds the drawn GOMAXPROCS.
	maxGOMAXPROCS = 4
	// toggleOneIn is the inverse probability of flipping a planner toggle.
	toggleOneIn = 8
)

// Drawer draws engine configurations for one test from its testfw.Env, under
// the test's pins and suppressions. Build it with [New].
//
// A Drawer is NOT safe for concurrent use: it belongs to the test goroutine.
type Drawer struct {
	t          testing.TB
	env        *testfw.Env
	pinStr     string
	pins       pinSet
	suppressed uint8
	osBackend  bool
	drawn      bool
}

// New returns the Drawer of the test t, whose Env env was returned by
// testfw.Begin(t). It parses GOGRAPH_TEST_PIN and fails t when the value
// names an unknown key or does not parse.
func New(t testing.TB, env *testfw.Env) *Drawer {
	t.Helper()
	return newWithPins(t, env, env.Config().Pin)
}

// newWithPins is [New] with an explicit pin string.
func newWithPins(t testing.TB, env *testfw.Env, pinStr string) *Drawer {
	t.Helper()
	pins, err := parsePins(pinStr)
	if err != nil {
		t.Fatalf("engcfg: %v", err)
	}
	return &Drawer{t: t, env: env, pinStr: pinStr, pins: pins}
}

// Suppress declares choices the test cannot support, by their Choice* names.
// Later draws avoid them; a GOGRAPH_TEST_PIN value that forces one skips the
// test with a message naming the pin. An unknown name, or a call after a
// draw, fails the test. It returns d.
func (d *Drawer) Suppress(names ...string) *Drawer {
	d.t.Helper()
	d.requireNoDraw("Suppress")
	for _, name := range names {
		bit, ok := choiceBit(name)
		if !ok {
			d.t.Fatalf("engcfg: Suppress(%q): unknown choice, want %s, %s, %s or %s",
				name, ChoiceTinyCache, ChoiceDirectIO, ChoiceMultiWorker, ChoiceSmallWAL)
		}
		d.suppressed |= bit
		if raw, forced := d.forcingPin(bit); forced {
			d.t.Skipf("engcfg: GOGRAPH_TEST_PIN %s selects choice %s, which this test suppresses", raw, name)
		}
	}
	return d
}

// OSBackend declares that the drawn storage options will run on the
// operating-system filesystem: draws may then select pagefile.DirectIO
// (rarely) and set SyncLatency from internal/synclatency. Without it a pin
// iomode=directio skips the test. A call after a draw fails the test. It
// returns d.
func (d *Drawer) OSBackend() *Drawer {
	d.t.Helper()
	d.requireNoDraw("OSBackend")
	d.osBackend = true
	return d
}

// FS returns the value of the fs pin, the storage backend the test's store
// factory must use, and whether it is pinned.
func (d *Drawer) FS() (string, bool) {
	p, ok := d.pins.get(pinFS)
	return p.str, ok
}

// Paged draws paged-engine options. Only the fields the package
// documentation lists are set; the caller fills the rest (FS, WALFS, NoSync,
// Label and so on). The options pass paged.Options.Validate; a pinned
// combination that does not fails the test. The choice is added to the NOTE
// line.
func (d *Drawer) Paged() (paged.Options, Choice) {
	d.t.Helper()
	o, c := d.drawStorage("paged", false)
	if err := o.Validate(); err != nil {
		d.t.Fatalf("engcfg: drawn %s invalid: %v (GOGRAPH_TEST_PIN=%q)", c, err, d.pinStr)
	}
	d.env.AddNote(c.String())
	return o, c
}

// Store draws the paged-engine fields of store.Options; Codec, WeightCodec
// and MaxTxnOps are the caller's. PageCacheBytes may be 0, which sizes the
// arena to the store at open. A pinned combination that paged.Options.Validate
// refuses fails the test. The choice is added to the NOTE line.
//
// WeightCopy is fixed when a store is created: a test that reopens a store
// reuses the options of its first open.
func Store[N comparable, W any](d *Drawer) (store.Options[N, W], Choice) {
	d.t.Helper()
	o, c := d.drawStorage("store", true)
	if err := validateStoreSized(&o); err != nil {
		d.t.Fatalf("engcfg: drawn %s invalid: %v (GOGRAPH_TEST_PIN=%q)", c, err, d.pinStr)
	}
	d.env.AddNote(c.String())
	return store.Options[N, W]{
		SyncLatency:               o.SyncLatency,
		IOMode:                    o.IOMode,
		PageCacheBytes:            o.PageCacheBytes,
		MemoryBudgetBytes:         o.MemoryBudgetBytes,
		EvictionReserve:           o.EvictionReserve,
		WriteBackWorkers:          o.WriteBackWorkers,
		PrefetchWorkers:           o.PrefetchWorkers,
		PrefetchQueueLen:          o.PrefetchQueueLen,
		UndoRetentionBytes:        o.UndoRetentionBytes,
		PurgeMaxTxs:               o.PurgeMaxTxs,
		PurgeMaxRecords:           o.PurgeMaxRecords,
		CheckpointWALBytes:        o.CheckpointWALBytes,
		CheckpointInterval:        o.CheckpointInterval,
		CheckpointRateBytesPerSec: o.CheckpointRateBytesPerSec,
		WALBufferBytes:            o.WALBufferBytes,
		WeightCopy:                o.WeightCopy,
	}, c
}

// Engine draws Cypher engine options: PlanCacheCapacity,
// ParallelScanThreshold and every planner toggle, each flipped from its
// default with probability 1/8. Every other field is zero (its default). The
// choice is added to the NOTE line.
func (d *Drawer) Engine() (cypher.EngineOptions, Choice) {
	d.t.Helper()
	d.drawn = true
	r := d.env.Rand()
	var o cypher.EngineOptions
	c := Choice{kind: "engine"}

	switch r.IntN(4) {
	case 0:
		o.PlanCacheCapacity = 0
	case 1:
		o.PlanCacheCapacity = 1
	default:
		o.PlanCacheCapacity = logUniformInt(r, 1, cypher.DefaultPlanCacheCapacity)
	}
	d.pinInt(pinPlanCache, &o.PlanCacheCapacity)
	c.add("PlanCacheCapacity", strconv.Itoa(o.PlanCacheCapacity))

	switch r.IntN(4) {
	case 0, 1:
		o.ParallelScanThreshold = 0
	case 2:
		o.ParallelScanThreshold = 1
	default:
		o.ParallelScanThreshold = logUniformInt(r, 1, cypher.DefaultParallelScanThreshold)
	}
	d.pinInt(pinParallelThreshold, &o.ParallelScanThreshold)
	c.add("ParallelScanThreshold", strconv.Itoa(o.ParallelScanThreshold))

	for _, f := range toggleFields(&o) {
		*f.p = r.IntN(toggleOneIn) == 0
		if p, ok := d.pins.get(pinTogglePrefix + f.name); ok {
			*f.p = p.num == 1
		}
		c.add(f.name, strconv.FormatBool(*f.p))
	}
	d.env.AddNote(c.String())
	return o, c
}

// GOMAXPROCS draws a GOMAXPROCS value in [1, 4], or the gomaxprocs pin,
// applies it with testfw.Env.SetGOMAXPROCS (restored when the test ends) and
// returns it. Like SetGOMAXPROCS it panics in a parallel test.
func (d *Drawer) GOMAXPROCS() int {
	d.t.Helper()
	d.drawn = true
	n := testfw.IntBetween(d.env.Rand(), 1, maxGOMAXPROCS)
	d.pinInt(pinGOMAXPROCS, &n)
	d.env.SetGOMAXPROCS(n)
	c := Choice{kind: "runtime"}
	c.add("GOMAXPROCS", strconv.Itoa(n))
	d.env.AddNote(c.String())
	return n
}

// drawStorage draws the storage fields shared by paged.Options and
// store.Options; forStore omits Streams and lets PageCacheBytes be 0 with
// the store-sized meaning. Pins are applied field by field, so a dependent
// field (the eviction reserve, the memory budget) is drawn against the
// pinned value. One Rarely draw selects the extreme branch: the smallest
// page cache, one write-back worker, a 1-byte WAL checkpoint trigger and a
// 1 ms checkpoint interval.
func (d *Drawer) drawStorage(kind string, forStore bool) (paged.Options, Choice) {
	d.t.Helper()
	d.drawn = true
	r := d.env.Rand()
	var o paged.Options
	c := Choice{kind: kind}
	extreme := testfw.Rarely(r)
	tinyOK := !d.has(bitTinyCache)
	multiOK := !d.has(bitMultiWorker)

	switch {
	case extreme && tinyOK:
		o.PageCacheBytes = paged.MinPageCacheBytes
	case extreme:
		o.PageCacheBytes = tinyCacheBytes
	case r.IntN(4) == 0:
		o.PageCacheBytes = 0
	default:
		lo := int64(paged.MinPageCacheBytes / pagefile.PageSize)
		if !tinyOK {
			lo = tinyCacheBytes / pagefile.PageSize
		}
		o.PageCacheBytes = logUniform(r, lo, maxCacheFrames) * pagefile.PageSize
	}
	d.pinSize(pinPageCache, &o.PageCacheBytes)
	c.add("PageCacheBytes", formatSize(o.PageCacheBytes))

	if r.IntN(2) == 0 {
		o.EvictionReserve = 0
	} else {
		o.EvictionReserve = logUniformInt(r, 1, int(max(1, cacheFrames(o.PageCacheBytes, forStore)/2)))
	}
	d.pinInt(pinEvictReserve, &o.EvictionReserve)
	c.add("EvictionReserve", strconv.Itoa(o.EvictionReserve))

	o.WriteBackWorkers = 1
	if !extreme && multiOK {
		o.WriteBackWorkers = testfw.IntBetween(r, 1, maxWorkers)
	}
	d.pinInt(pinWBWorkers, &o.WriteBackWorkers)
	c.add("WriteBackWorkers", strconv.Itoa(o.WriteBackWorkers))

	o.PrefetchWorkers = 1
	if multiOK {
		o.PrefetchWorkers = testfw.IntBetween(r, 1, maxWorkers)
	}
	d.pinInt(pinPFWorkers, &o.PrefetchWorkers)
	c.add("PrefetchWorkers", strconv.Itoa(o.PrefetchWorkers))

	if r.IntN(2) == 0 {
		o.PrefetchQueueLen = 0
	} else {
		o.PrefetchQueueLen = logUniformInt(r, 1, pagecache.MaxPrefetchQueue)
	}
	d.pinInt(pinPFQueue, &o.PrefetchQueueLen)
	c.add("PrefetchQueueLen", strconv.Itoa(o.PrefetchQueueLen))

	if !forStore {
		if r.IntN(2) == 0 {
			o.Streams = 0
		} else {
			o.Streams = testfw.IntBetween(r, minStreams, maxStreams)
		}
		d.pinInt(pinStreams, &o.Streams)
		c.add("Streams", strconv.Itoa(o.Streams))
	}

	switch {
	case extreme:
		o.CheckpointWALBytes = 1
	case r.IntN(4) == 0:
		o.CheckpointWALBytes = 0
	default:
		o.CheckpointWALBytes = logUniform(r, minCkptWAL, paged.DefaultCheckpointWALBytes)
	}
	d.pinSize(pinCkptWAL, &o.CheckpointWALBytes)
	c.add("CheckpointWALBytes", formatSize(o.CheckpointWALBytes))

	if extreme {
		o.CheckpointInterval = time.Millisecond
	} else {
		intervals := [...]time.Duration{0, 10 * time.Millisecond, 100 * time.Millisecond, time.Second, 10 * time.Second, time.Minute}
		o.CheckpointInterval = intervals[r.IntN(len(intervals))]
	}
	if p, ok := d.pins.get(pinCkptInterval); ok {
		o.CheckpointInterval = time.Duration(p.num)
	}
	c.add("CheckpointInterval", o.CheckpointInterval.String())

	switch r.IntN(3) {
	case 0:
		o.CheckpointRateBytesPerSec = 0
	case 1:
		o.CheckpointRateBytesPerSec = -1
	default:
		o.CheckpointRateBytesPerSec = logUniform(r, minCkptRate, maxCkptRate)
	}
	d.pinSize(pinCkptRate, &o.CheckpointRateBytesPerSec)
	c.add("CheckpointRateBytesPerSec", formatSize(o.CheckpointRateBytesPerSec))

	if r.IntN(3) == 0 {
		o.WALBufferBytes = 0
	} else {
		lo := wal.MinBufferBytes
		if d.has(bitSmallWAL) {
			lo = wal.DefaultBufferBytes
		}
		o.WALBufferBytes = logUniform(r, lo, maxWALBuffer)
	}
	d.pinSize(pinWALBuf, &o.WALBufferBytes)
	c.add("WALBufferBytes", formatSize(o.WALBufferBytes))

	if r.IntN(2) == 0 {
		o.MemoryBudgetBytes = 0
	} else {
		o.MemoryBudgetBytes = budgetFor(o.PageCacheBytes, o.WALBufferBytes, int64(minHeadroom)<<r.IntN(3), forStore)
	}
	d.pinSize(pinMemBudget, &o.MemoryBudgetBytes)
	c.add("MemoryBudgetBytes", formatSize(o.MemoryBudgetBytes))

	switch r.IntN(3) {
	case 0:
		o.UndoRetentionBytes = 0
	case 1:
		o.UndoRetentionBytes = -1
	default:
		o.UndoRetentionBytes = logUniform(r, minRetention, undo.DefaultUndoSpaceLimit)
	}
	d.pinSize(pinUndoRetention, &o.UndoRetentionBytes)
	c.add("UndoRetentionBytes", formatSize(o.UndoRetentionBytes))

	if r.IntN(2) == 0 {
		o.PurgeMaxTxs = 0
	} else {
		o.PurgeMaxTxs = logUniformInt(r, 1, maxPurgeTxs)
	}
	d.pinInt(pinPurgeTxs, &o.PurgeMaxTxs)
	c.add("PurgeMaxTxs", strconv.Itoa(o.PurgeMaxTxs))

	if r.IntN(2) == 0 {
		o.PurgeMaxRecords = 0
	} else {
		o.PurgeMaxRecords = logUniformInt(r, minPurgeRecords, maxPurgeRecords)
	}
	d.pinInt(pinPurgeRecords, &o.PurgeMaxRecords)
	c.add("PurgeMaxRecords", strconv.Itoa(o.PurgeMaxRecords))

	o.IOMode = d.drawIOMode(r)
	if o.IOMode == nil {
		c.add("IOMode", "default")
	} else {
		c.add("IOMode", o.IOMode.String())
	}

	o.WeightCopy = record.WeightCopyDefault
	if r.IntN(2) == 1 {
		o.WeightCopy = record.WeightCopyOff
	}
	if p, ok := d.pins.get(pinWeightCopy); ok {
		o.WeightCopy = p.wc
	}
	c.add("WeightCopy", weightCopyName(o.WeightCopy))

	if d.osBackend {
		o.SyncLatency = synclatency.ForTest(d.t)
	}
	c.add("SyncLatency", strconv.FormatBool(o.SyncLatency != nil))
	return o, c
}

// drawIOMode draws nil (the platform default), Buffered or NoCache; on a
// declared OS backend that does not suppress it, DirectIO rarely. A pin
// iomode=directio without an OS backend skips the test.
func (d *Drawer) drawIOMode(r *rand.Rand) *pagefile.IOMode {
	d.t.Helper()
	var mode *pagefile.IOMode
	switch r.IntN(3) {
	case 1:
		mode = ioMode(pagefile.Buffered)
	case 2:
		mode = ioMode(pagefile.NoCache)
	}
	if d.osBackend && !d.has(bitDirectIO) && testfw.Rarely(r) {
		mode = ioMode(pagefile.DirectIO)
	}
	if p, ok := d.pins.get(pinIOMode); ok {
		if p.mode != nil && *p.mode == pagefile.DirectIO && !d.osBackend {
			d.t.Skipf("engcfg: GOGRAPH_TEST_PIN %s needs the operating-system backend, which this test does not declare (Drawer.OSBackend)", p.raw)
		}
		mode = p.mode
	}
	return mode
}

// ioMode returns a pointer to a fresh copy of m.
func ioMode(m pagefile.IOMode) *pagefile.IOMode { return &m }

// weightCopyName renders a WeightCopy as the weightcopy pin reads it.
func weightCopyName(w record.WeightCopy) string {
	switch w {
	case record.WeightCopyDefault:
		return "default"
	case record.WeightCopyOn:
		return "on"
	case record.WeightCopyOff:
		return "off"
	}
	return "WeightCopy(" + strconv.Itoa(int(w)) + ")"
}

// cacheFrames returns the smallest frame count the arena of a page-cache
// setting can have: the rounded setting, the default arena for 0, or for a
// store-sized cache (forStore and 0) the smallest arena any host gives it.
func cacheFrames(pageCacheBytes int64, forStore bool) int64 {
	switch {
	case pageCacheBytes != 0:
		return pageCacheBytes / pagefile.PageSize
	case forStore:
		return storeSizedMinFrames
	}
	return paged.DefaultPageCacheBytes / pagefile.PageSize
}

// budgetFor returns a memory budget whose shared remainder (budget minus the
// arena, which the WAL buffer is charged to) holds the WAL buffer plus
// headroom. A store-sized arena is at most (budget − WAL buffer) / 2, so its
// budget is the WAL buffer plus twice the headroom.
func budgetFor(pageCacheBytes, walBufferBytes, headroom int64, forStore bool) int64 {
	walBuf := walBufferBytes
	if walBuf == 0 {
		walBuf = wal.DefaultBufferBytes
	}
	switch {
	case pageCacheBytes == 0 && forStore:
		return walBuf + 2*headroom
	case pageCacheBytes == 0:
		return paged.DefaultPageCacheBytes + walBuf + headroom
	}
	return pageCacheBytes/pagefile.PageSize*pagefile.PageSize + walBuf + headroom
}

// validateStoreSized validates storage options drawn for store.Options with
// paged.Options.Validate. A store-sized cache (PageCacheBytes 0) is checked at
// both ends of the arena store.Open can give it: the smallest arena on any
// host, and the largest the memory budget allows ((budget − WAL buffer) / 2,
// or the 64 MiB floor without a budget).
func validateStoreSized(o *paged.Options) error {
	if o.PageCacheBytes != 0 {
		return o.Validate()
	}
	walBuf := o.WALBufferBytes
	if walBuf == 0 {
		walBuf = wal.DefaultBufferBytes
	}
	largest := paged.DefaultPageCacheBytes
	if o.MemoryBudgetBytes > 0 {
		largest = max(paged.MinPageCacheBytes, (o.MemoryBudgetBytes-walBuf)/2)
	}
	for _, arena := range [...]int64{paged.MinPageCacheBytes, largest} {
		v := *o
		v.PageCacheBytes = arena
		if err := v.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// has reports whether the test suppressed the choice of bit.
func (d *Drawer) has(bit uint8) bool { return d.suppressed&bit != 0 }

// requireNoDraw fails the test when a draw already happened: declarations
// must precede the draws they govern.
func (d *Drawer) requireNoDraw(method string) {
	d.t.Helper()
	if d.drawn {
		d.t.Fatalf("engcfg: Drawer.%s called after a draw; declare it before Paged, Store, Engine or GOMAXPROCS", method)
	}
}

// forcingPin returns the pin, as written, that forces the suppressed choice
// of bit, and whether one does.
func (d *Drawer) forcingPin(bit uint8) (string, bool) {
	switch bit {
	case bitTinyCache:
		if p, ok := d.pins.get(pinPageCache); ok && p.num > 0 && p.num < tinyCacheBytes {
			return p.raw, true
		}
	case bitDirectIO:
		if p, ok := d.pins.get(pinIOMode); ok && p.mode != nil && *p.mode == pagefile.DirectIO {
			return p.raw, true
		}
	case bitMultiWorker:
		for _, key := range [...]string{pinWBWorkers, pinPFWorkers} {
			if p, ok := d.pins.get(key); ok && p.num != 1 {
				return p.raw, true
			}
		}
	case bitSmallWAL:
		if p, ok := d.pins.get(pinWALBuf); ok && p.num > 0 && p.num < wal.DefaultBufferBytes {
			return p.raw, true
		}
	}
	return "", false
}

// choiceBit maps a Choice* name to its suppression bit.
func choiceBit(name string) (uint8, bool) {
	switch name {
	case ChoiceTinyCache:
		return bitTinyCache, true
	case ChoiceDirectIO:
		return bitDirectIO, true
	case ChoiceMultiWorker:
		return bitMultiWorker, true
	case ChoiceSmallWAL:
		return bitSmallWAL, true
	}
	return 0, false
}

// pinSize overrides *dst with the size pinned under key.
func (d *Drawer) pinSize(key string, dst *int64) {
	if p, ok := d.pins.get(key); ok {
		*dst = p.num
	}
}

// pinInt overrides *dst with the integer pinned under key; parsePinValue
// parsed it with strconv.ParseInt(s, 10, 0), so it fits an int.
func (d *Drawer) pinInt(key string, dst *int) {
	if p, ok := d.pins.get(key); ok {
		*dst = int(p.num)
	}
}

// logUniform returns a random integer in [lo, hi] (1 <= lo <= hi < 2^62)
// whose bit length is uniform, so small and large values are drawn alike.
func logUniform(r *rand.Rand, lo, hi int64) int64 {
	bl, bh := bitLen(lo), bitLen(hi)
	b := bl + r.IntN(bh-bl+1)
	from := max(lo, int64(1)<<(b-1))
	to := min(hi, int64(1)<<b-1)
	return from + r.Int64N(to-from+1)
}

// bitLen returns the number of bits needed to represent v > 0.
func bitLen(v int64) int {
	n := 0
	for ; v > 0; v >>= 1 {
		n++
	}
	return n
}

// logUniformInt is [logUniform] over int.
func logUniformInt(r *rand.Rand, lo, hi int) int {
	return int(logUniform(r, int64(lo), int64(hi)))
}

// toggleField is one planner toggle of cypher.EngineOptions.
type toggleField struct {
	name string
	p    *bool
}

// numToggles is the number of planner toggles engcfg draws.
const numToggles = 16

// toggleFields returns the planner toggles of o, by field name, in a fixed
// order (cypher/api.go).
func toggleFields(o *cypher.EngineOptions) [numToggles]toggleField {
	return [numToggles]toggleField{
		{"DisableHashJoin", &o.DisableHashJoin},
		{"DisableRangeIndexSeek", &o.DisableRangeIndexSeek},
		{"DisableIndexSeek", &o.DisableIndexSeek},
		{"DisableRelationshipIndexSeek", &o.DisableRelationshipIndexSeek},
		{"DisablePrefixIndexSeek", &o.DisablePrefixIndexSeek},
		{"DisableBitmapIntersection", &o.DisableBitmapIntersection},
		{"DisableMinLabelScan", &o.DisableMinLabelScan},
		{"DisableExpandLabelPush", &o.DisableExpandLabelPush},
		{"DisableExpandIntoSeek", &o.DisableExpandIntoSeek},
		{"DisableJoinReorder", &o.DisableJoinReorder},
		{"DisableAnchorSwap", &o.DisableAnchorSwap},
		{"DisableVarLengthPruning", &o.DisableVarLengthPruning},
		{"DisableParallelScan", &o.DisableParallelScan},
		{"DisableParallelBackfill", &o.DisableParallelBackfill},
		{"DisableAdjacencyCountRewrites", &o.DisableAdjacencyCountRewrites},
		{"EnableCyclicIntersect", &o.EnableCyclicIntersect},
	}
}

// toggleIndex returns the position of the toggle named name in
// toggleFields, or -1.
func toggleIndex(name string) int {
	var o cypher.EngineOptions
	for i, f := range toggleFields(&o) {
		if f.name == name {
			return i
		}
	}
	return -1
}
