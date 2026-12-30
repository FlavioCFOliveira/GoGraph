package testfw

import (
	"math/rand/v2"
	"strconv"
	"testing"
)

// pcgIncrementMix decorrelates the two PCG seed words (the 64-bit golden
// ratio, as in SplitMix64).
const pcgIncrementMix = 0x9E3779B97F4A7C15

// Env is the per-test handle returned by [Begin]: the test's seed, its random
// generator, and the lifecycle state the framework checks at test end.
//
// An Env is not safe for concurrent use; it belongs to the test goroutine.
// Goroutines receive their own generator from [Env.Fork].
type Env struct {
	t          testing.TB
	cfg        *Config
	importPath string
	seed       uint64
	// reproSeed is the test seed printed on the REPRODUCE line: seed itself,
	// or for an [Iterate] iteration the seed of the enclosing test, from
	// which the iteration seed is re-derived.
	reproSeed uint64
	rnd       *rand.Rand
	notes     []string

	parallel  bool
	globals   []func()      // restore functions, in call order
	tracked   []trackedItem // CloseAfter and RequireClosed, in call order
	temps     []string      // the directories of TempDir in os.TempDir(), at most two
	tempCalls int           // of TempDir
}

// Begin starts the framework's lifecycle for t and returns its Env. It must
// be the first statement of the test.
//
// The test seed is fmix64(master ^ fnv64a(importPath + "/" + t.Name())),
// importPath being the package of Begin's caller (an external test package
// keeps its _test suffix), or the SUB of GOGRAPH_TEST_SEED=MASTER:SUB when
// pinned. Begin skips the test when the failure budget is spent, and fails it
// when the configuration is invalid.
//
// The reproduce line names the package of the running test binary, which
// owns the test, not the package of Begin's caller: a base suite that calls
// Begin in a subtest keeps its own package in the seed derivation, while the
// printed go test command targets the package under test.
//
// Begin registers cleanups that, after the test's own cleanups, run in this
// order: restore process globals, check tracked resources, keep or remove
// temporary directories, check goroutine leaks, and finally print the
// reproduce lines and count the failure when the test failed.
func Begin(t testing.TB) *Env {
	t.Helper()
	cfg := mustConfig(t)
	path := callerImportPath(1)
	seed := seedFor(cfg, path, t.Name())
	return begin(t, cfg, path, seed, seed)
}

// mustConfig returns the configuration or fails t when it is invalid.
func mustConfig(t testing.TB) *Config {
	t.Helper()
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("testfw: %v", err)
	}
	return cfg
}

// begin builds the Env and registers its cleanups. The registration order is
// the reverse of the execution order documented on [Begin].
func begin(t testing.TB, cfg *Config, path string, seed, reproSeed uint64) *Env {
	t.Helper()
	if n := int64(cfg.MaxFailures); n > 0 && failures.Load() >= n {
		t.Skipf("failure budget %d reached", n)
	}
	e := &Env{
		t:          t,
		cfg:        cfg,
		importPath: path,
		seed:       seed,
		reproSeed:  reproSeed,
		rnd:        rand.New(rand.NewPCG(seed, fmix64(seed^pcgIncrementMix))), //nolint:gosec // G404: reproducible seeded test randomness is the purpose; never used for secrets
	}
	t.Cleanup(e.reportFailure)
	t.Cleanup(e.leakCheck())
	t.Cleanup(e.cleanTemps)
	t.Cleanup(e.checkTracked)
	t.Cleanup(e.restoreGlobals)
	return e
}

// Seed returns the test seed.
func (e *Env) Seed() uint64 { return e.seed }

// Rand returns the test's generator, seeded from the test seed with
// PCG(seed, fmix64(seed ^ 0x9E3779B97F4A7C15)). It is the same generator on
// every call and must be used only on the test goroutine.
func (e *Env) Rand() *rand.Rand { return e.rnd }

// Fork returns a new generator seeded from two draws of [Env.Rand], for a
// goroutine the test is about to spawn. Call it on the test goroutine before
// starting the goroutine, so the derivation order is deterministic.
func (e *Env) Fork() *rand.Rand {
	return rand.New(rand.NewPCG(e.rnd.Uint64(), e.rnd.Uint64())) //nolint:gosec // G404: reproducible seeded test randomness; never used for secrets
}

// Logf logs through the test only when GOGRAPH_TEST_VERBOSE=1.
func (e *Env) Logf(format string, args ...any) {
	e.t.Helper()
	if e.cfg.Verbose {
		e.t.Logf(format, args...)
	}
}

// AddNote records a resolved random choice (for example "pagesize=8192"); the
// notes are appended to the NOTE line printed when the test fails.
func (e *Env) AddNote(s string) {
	e.notes = append(e.notes, s)
}

// Config returns a copy of the process configuration.
func (e *Env) Config() Config { return *e.cfg }

// Iterate runs fn in GOGRAPH_TEST_ITERS subtests named "iter=<i>", each with
// its own Env whose seed is testSeed ^ fmix64(uint64(i)), testSeed being the
// seed [Begin] would give the calling test. A failing iteration prints a
// reproduce line that pins the test seed and selects that iteration.
func Iterate(t *testing.T, fn func(t *testing.T, env *Env)) {
	t.Helper()
	cfg := mustConfig(t)
	path := callerImportPath(1)
	seed := seedFor(cfg, path, t.Name())
	for i := range cfg.Iters {
		t.Run("iter="+strconv.Itoa(i), func(t *testing.T) {
			fn(t, begin(t, cfg, path, iterSeed(seed, i), seed))
		})
	}
}
