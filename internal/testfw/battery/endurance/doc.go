// Package endurance is the endurance battery of GoGraph's test framework: hours
// of mixed load on a persistent paged store whose working set has a fixed size,
// with exact checks of the data and a verdict on growth.
//
// # Responsibility and boundaries
//
// A parent test starts child processes ("lives", internal/subproc) one after the
// other on one store directory with fsync on. A life opens the store, checks it,
// closes it, checks the files with storecheck at level 3, opens it again and runs
// the load. It closes and reopens the store several times and ends with a clean
// close or with a SIGKILL. The battery proves:
//
//   - Durability and Atomicity. Each writer runs a sequence of operations that
//     its seed and the operation number alone decide. The operation and the
//     writer's counters commit in one transaction; then the number goes to the
//     acknowledgement file, which outlives the process. After every open the
//     expected content is computed again from the numbers and compared with the
//     store, value by value: a lost, extra or torn write fails.
//     While the load runs, each writer also reads its item back after every
//     acknowledged operation, so a loss that a later write covers fails too.
//   - Isolation, while the load runs. The balances of the shared accounts, which
//     transfers change under write conflicts, have a constant sum; the counters
//     of a writer match its items; an acknowledged operation is visible to every
//     later statement; an index and a scan agree; a long read transaction always
//     reads the same.
//   - Boundedness. Samples go to samples.csv. After a warm-up no measure may
//     grow: live heap, resident memory, goroutines, file descriptors and undo
//     over each life, the store files and the WAL over the whole run. The rule
//     is the median slope of all pairs of samples (Theil and Sen), not the
//     difference of two points.
//
// TestChecksDetectDefects injects one defect at a time (an acknowledged write
// that never ran, a torn one, a goroutine leak, a file leak, a heap leak, a
// snapshot that is never released) and requires the battery to report it.
//
// The battery holds test files only. Random crash points are the crash
// battery's (internal/testfw/battery/crash).
//
// # Running it
//
// The short layer runs a few seconds, the soak layer two minutes. For a longer
// run set the duration and, if needed, the rest:
//
//	GOGRAPH_ENDURANCE=4h                the duration of the load
//	GOGRAPH_ENDURANCE_MIX=write         write, read, smallcache or balanced
//	GOGRAPH_ENDURANCE_DIR=/data/run1    an empty or absent directory for the store
//	                                    and the results; kept after the run
//	GOGRAPH_ENDURANCE_MAXDISK=20        the limit of the store directory in GiB
//
//	GOGRAPH_ENDURANCE_MAXWRITE=60       the most the run may write in GiB: the writers
//	                                    slow down to keep within it over the duration
//
// The results are samples.csv, lives.log (what each life did) and verdict.txt.
//
// # Concurrency contract
//
// The tests run one at a time. The package holds no mutable package-level state
// beyond the subproc registration made in an init function.
package endurance
