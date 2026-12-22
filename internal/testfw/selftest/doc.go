// Package selftest proves that the detectors of GoGraph's test framework fire
// (rmp #3692). A detector that never fires is indistinguishable from a passing
// system, so Apache Lucene tests its own framework by running deliberately
// faulty nested suites (TestFailIfDirectoryNotClosed, TestReproduceMessage,
// TestMaxFailuresRule and others); this package does the same for testfw and
// its subpackages, in one table.
//
// # Responsibility and boundaries
//
// Each row of TestDetectors names one detector and an inner test that runs
// twice: healthy, which the detector must accept, and faulty, which it must
// reject with the row's text. The healthy run proves that the rejection comes
// from the fault. Two mechanisms run the inner tests:
//
//   - a recording testing.TB, for a detector that accepts a testing.TB: an
//     inner failure is recorded and does not fail the row;
//   - a child process, the test binary executed again on TestInner, for a
//     detector that needs a real *testing.T or acts at process exit: the
//     reproduce line, the leak checks, the failure budget, temporary
//     directories, pins. The golden drift detector is itself a test, so its row
//     runs that test with the go command and a changed generator.
//
// The detailed behaviour of each detector is tested in its own package; those
// rows are test code no other package can call, so the inner tests here are
// written again, one per detector. The package holds test files only (and this
// documentation).
//
// # Concurrency contract
//
// Every test is serial, and the package holds no mutable package-level state.
package selftest
