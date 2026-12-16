// Command crashinject-helper is the child process spawned by the
// crashinject harness during crash-injection tests. It should never
// be run directly; it is always invoked by [crashinject.Run] with the
// environment variables GOGRAPH_CRASH_AT and GOGRAPH_CRASH_DIR set.
//
// Each scenario writes a specific artefact (WAL file, paged store, …)
// to GOGRAPH_CRASH_DIR and then calls [crashinject.Breakpoint] at
// the named execution point. [crashinject.Breakpoint] sends SIGKILL
// to the process when GOGRAPH_CRASH_AT matches the breakpoint name,
// leaving the artefact in a deterministically torn state.
//
// Registered scenarios:
//
//	wal.mid-frame  — writes one complete WAL frame, appends a partial
//	                 second-frame header, then crashes. The resulting
//	                 WAL file has a torn tail that wal.Reader must
//	                 detect as ErrTornFrame.
//
//	wal.control.tmp-written-pre-rename
//	wal.control.renamed-pre-dirfsync
//	wal.segment.spare-created-pre-dirfsync
//	               — opens a WAL in an empty directory and crashes while it
//	                 creates the control file or the first segment.
//
// The paged-engine workloads (GOGRAPH_CRASH_WORKLOAD=paged-*, paged.go) drive
// the disk-primary store into a crashpoint named by GOGRAPH_CRASH_AT.
//
// The scenarios that drove the deleted in-memory engine, its checkpointer or
// its recovery (the checkpoint.*, recovery.*, constraint.*, edgehandle.*,
// mvcc.* and wal.rollover/appendrun/sync/migrate scenarios and the
// checkpoint-concurrent, legacy-migration, prea-migration, hub-byhandle and
// paged-migrate workloads) were retired with that engine (task 3532, D645).
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/internal/crashinject"
	"github.com/FlavioCFOliveira/GoGraph/internal/waltest"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("crashinject-helper: ")
	// run owns the deferred cleanup; main translates its return value
	// into an exit code via os.Exit only after run's defers have all
	// fired. This avoids the exitAfterDefer pitfall where os.Exit inside
	// run would silently skip the temp-dir RemoveAll.
	os.Exit(run())
}

// envWorkload selects the workload independently of the breakpoint name; see
// the override in run().
const envWorkload = "GOGRAPH_CRASH_WORKLOAD"

// run executes the requested crash-injection scenario and returns a
// process exit code. Any deferred cleanup registered here runs before
// the caller invokes os.Exit.
func run() int {
	scenario := os.Getenv(crashinject.EnvCrashAt)
	if scenario == "" {
		fmt.Fprintln(os.Stderr, "crashinject-helper: GOGRAPH_CRASH_AT is not set; refusing to run")
		return 1
	}

	dir := os.Getenv(crashinject.EnvCrashDir)
	if dir == "" {
		var err error
		dir, err = os.MkdirTemp("", "crashinject-*")
		if err != nil {
			log.Printf("MkdirTemp: %v", err)
			return 1
		}
		// Clean up when the helper exits normally (non-crash path).
		// dir originates from os.MkdirTemp ("" prefix forces $TMPDIR), so
		// the path is process-local and not user-tainted; gosec G703
		// otherwise flags every os.RemoveAll(variable) call.
		defer func() { _ = os.RemoveAll(dir) }() //nolint:gosec // G703: dir is from MkdirTemp, not user input
	}

	// A WORKLOAD OVERRIDE, checked before the breakpoint switch (rmp #2310):
	// the workload selects the engine path driven into the crashpoint that
	// GOGRAPH_CRASH_AT names, so one crashpoint can be reached by several
	// workloads.
	if w := os.Getenv(envWorkload); w != "" {
		switch w {
		case workloadPagedWriters, workloadPagedRollback, workloadPagedLoser, workloadPagedReopen,
			workloadPagedPurge, workloadPagedAbort, workloadPagedBulk:
			// The disk-primary engine (paged.go): the scenario names the
			// crashpoint, the workload the engine path driven into it.
			runPaged(dir, w)
			return 0
		default:
			fmt.Fprintf(os.Stderr, "crashinject-helper: unknown workload %q\n", w)
			return 1
		}
	}

	switch scenario {
	case "wal.mid-frame":
		runWALMidFrame(dir)
	case "wal.control.tmp-written-pre-rename",
		"wal.control.renamed-pre-dirfsync",
		"wal.segment.spare-created-pre-dirfsync":
		runCreateCrash(dir, scenario)
	default:
		fmt.Fprintf(os.Stderr, "crashinject-helper: unknown scenario %q\n", scenario)
		return 1
	}
	return 0
}

// runWALMidFrame writes one complete WAL frame to the store log at
// dir/crash.wal, then appends a 10-byte partial frame header (magic +
// version + length, without the rest of the header or payload) to the
// end of the tail segment to leave the log in a torn state, and finally
// calls [crashinject.Breakpoint]("wal.mid-frame") to self-kill via
// SIGKILL.
//
// A wal.Reader opened on dir/crash.wal must:
//   - Decode exactly one complete frame.
//   - Return ErrTornFrame (or ErrCRCMismatch) on the partial second frame.
func runWALMidFrame(dir string) {
	walPath := filepath.Join(dir, "crash.wal")

	// Write one complete frame via the WAL writer.
	w, err := wal.Open(walPath)
	if err != nil {
		log.Fatalf("wal.Open: %v", err)
	}
	if err := w.Append(bytes.Repeat([]byte{0xAA}, 100)); err != nil {
		log.Fatalf("Append frame1: %v", err)
	}
	if err := w.Sync(); err != nil {
		log.Fatalf("Sync frame1: %v", err)
	}
	if err := w.Close(); err != nil {
		log.Fatalf("Close writer: %v", err)
	}

	// Append a partial second-frame header:
	//   magic (4B) + version (2B) + length (4B) = 10 bytes
	// Fewer bytes than the shortest frame header are present, so the
	// WAL reader surfaces ErrTornFrame at the end of the tail segment.
	tail, err := waltest.TailSegmentPath(walPath)
	if err != nil {
		log.Fatalf("locate tail segment: %v", err)
	}
	f, err := os.OpenFile(tail, os.O_RDWR|os.O_APPEND, 0o644) //nolint:gosec // G304: tail is a segment of the WAL this helper just wrote, not external input
	if err != nil {
		log.Fatalf("open WAL for partial write: %v", err)
	}
	partial := make([]byte, 10)
	copy(partial[0:4], wal.Magic[:])                  // magic
	binary.LittleEndian.PutUint16(partial[4:6], 2)    // version = 2
	binary.LittleEndian.PutUint32(partial[6:10], 100) // payload length = 100
	if _, err := f.Write(partial); err != nil {
		_ = f.Close()
		log.Fatalf("write partial header: %v", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		log.Fatalf("sync partial header: %v", err)
	}
	_ = f.Close()

	// Crash here — SIGKILL will be delivered immediately.
	crashinject.Breakpoint("wal.mid-frame")

	// Reached only when GOGRAPH_CRASH_AT != "wal.mid-frame"
	// (non-crash self-test path).
	fmt.Println("runWALMidFrame: completed without crash (GOGRAPH_CRASH_AT != wal.mid-frame)")
}

// runCreateCrash opens a WAL in an empty directory, which creates the control
// file, the first segment and the seal stub, and crashes at the named point.
func runCreateCrash(dir, scenario string) {
	w, err := wal.Open(filepath.Join(dir, "wal"))
	if err != nil {
		log.Fatalf("wal.Open: %v", err)
	}
	_ = w.Close()
	fmt.Printf("runCreateCrash: completed without crash (GOGRAPH_CRASH_AT != %s)\n", scenario)
}

// envInt reads a positive integer from the environment, falling back to def for
// an unset, malformed, or non-positive value.
func envInt(name string, def int) int {
	v, err := strconv.Atoi(os.Getenv(name))
	if err != nil || v <= 0 {
		return def
	}
	return v
}
