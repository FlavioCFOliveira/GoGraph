// Package testfw is GoGraph's deterministic test framework, modelled on the
// Apache Lucene test framework (RandomizedRunner, LuceneTestCase and its rule
// chain).
//
// # Responsibility
//
// testfw owns the test-time concerns that every GoGraph test shares:
//
//   - Seeded randomness. One master seed per test process, printed by [Main]
//     at start-up, from which every test derives its own seed
//     (fmix64(master ^ fnv64a(importPath + "/" + t.Name()))), independent of
//     test order, filtering and -shuffle. [Begin] returns an [Env] whose
//     [Env.Rand] is the only randomness a test draws.
//   - Reproduction. When a test fails, a copy-paste line
//     "REPRODUCE: GOGRAPH_TEST_SEED=<MASTER>:<TESTSEED> ... go test ..."
//     and a "NOTE: env ..." line are written to standard error. The command
//     targets the package of the running test binary, so a subtest whose
//     [Env] a base-suite package created reruns in the package under test.
//   - Intensity and gating: [AtLeast], [Rarely], [Usually] scale with the
//     multiplier (GOGRAPH_TEST_MULTIPLIER, default 1 short, 2 soak,
//     4 nightly); [Iterate] repeats a test body GOGRAPH_TEST_ITERS times with
//     fresh seeds; [Layer], [RequireMonster] and [AwaitsFix] gate tests.
//   - Lifecycle and leak checks. Temporary directories kept on failure
//     ([Env.TempDir]), resources that must be closed ([Env.CloseAfter],
//     [Env.RequireClosed]), process-global settings restored at test end
//     ([Env.SetGOMAXPROCS], [Env.SetMemoryLimit], [Env.SetGCPercent]),
//     goroutine-leak checks per test and per package (go.uber.org/goleak),
//     and a failure budget (GOGRAPH_TEST_MAXFAILURES).
//
// It does not generate domain values, configure the storage engine, or track
// file handles; those belong to other parts of the framework.
//
// # Usage
//
//	func TestMain(m *testing.M) { testfw.Main(m) }
//
//	func TestSomething(t *testing.T) {
//		env := testfw.Begin(t)
//		n := testfw.AtLeast(env.Rand(), 100)
//		...
//	}
//
// # Environment
//
// The configuration is read once per process from GOGRAPH_TEST_SEED
// (hexadecimal MASTER or MASTER:SUB, printed upper-case; SUB pins every test
// seed),
// GOGRAPH_TEST_MULTIPLIER, GOGRAPH_TEST_ITERS, GOGRAPH_TEST_VERBOSE,
// GOGRAPH_TEST_MAXFAILURES, GOGRAPH_TEST_LEAVE_TEMP, GOGRAPH_TEST_PIN,
// GOGRAPH_TEST_AWAITSFIX and GOGRAPH_TEST_MONSTER. An unparsable value makes
// [Main] name the variable and exit with status 2; it is never replaced by a
// default.
//
// # Concurrency contract
//
// [Main], [Layer] and the package-level helpers are safe for concurrent use.
// An [Env] and the *rand.Rand returned by [Env.Rand] are NOT safe for
// concurrent use: they belong to the test goroutine. A goroutine spawned by a
// test receives its own generator from [Env.Fork], called on the test
// goroutine before the goroutine starts, so the derivation order is
// deterministic and independent of scheduling.
//
// The per-test goroutine-leak check compares against a snapshot taken by
// [Begin]; it is disabled by [Env.Parallel], because goroutines of other
// tests running concurrently would be reported. A non-parallel subtest of a
// parallel test also runs concurrently with other tests, so its own per-test
// check can report their goroutines: in that position call [Env.Parallel] in
// the subtest, or call [Begin] only in the parallel test itself. The
// package-level check in [Main] covers every test either way.
package testfw
