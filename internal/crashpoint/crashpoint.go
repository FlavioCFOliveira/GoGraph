// Package crashpoint holds the production-callable half of the
// crash-injection machinery: the [Breakpoint] hook and the environment
// variables that drive it. It deliberately depends on nothing beyond
// os and syscall so that production packages (for example store/wal and
// store/checkpoint) can embed crash-injection points without dragging
// the testing package — and the test-only subprocess runner — into
// their production binaries.
//
// # Build-tag gating
//
// [Breakpoint] is selected at compile time by two build tags,
// gograph_crashinject and gograph_testpoint:
//
//   - crashpoint_disabled.go (neither tag) — the default. Breakpoint is
//     an empty function that the compiler elides entirely: it reads no
//     environment variable, calls no hook, and links no syscall. This is
//     what every released binary contains, so GOGRAPH_CRASH_AT can never
//     make a production process kill itself, and there is no per-call
//     overhead on the WAL-truncate and checkpoint paths.
//   - crashpoint_enabled.go (gograph_crashinject) — the crash check.
//     Breakpoint reads GOGRAPH_CRASH_AT and, on a matching name, sends
//     SIGKILL to the current process. Only the deterministic
//     crash-injection battery (internal/crashinject and
//     cmd/crashinject-helper) is built with this tag.
//   - testpoint_enabled.go (gograph_testpoint) — the test-point hook.
//     Breakpoint calls the [Hook] installed by [SetHook], so an in-process
//     test can yield, inject a fault, or hold a barrier at a named
//     protocol boundary (internal/testfw/tpoint builds on it). With both
//     tags the hook runs first, then the crash check.
//
// The exported API ([Breakpoint], [Hook], [SetHook], [EnvCrashAt],
// [EnvCrashDir], [EnvCrashAfter]) is identical in every mode, so call sites
// never change. Without the gograph_testpoint tag [SetHook] stores nothing.
// To exercise the crash battery, build and test with -tags
// gograph_crashinject; to use test points, with -tags gograph_testpoint.
//
// The subprocess harness that spawns a child, sets these environment
// variables, and inspects the torn artefacts lives in the sibling
// package internal/crashinject; it re-exports the names defined here so
// existing call sites keep working.
package crashpoint

// EnvCrashAt is the environment variable read by [Breakpoint] (in the
// gograph_crashinject build) to decide which named point should trigger
// a crash. Without that build tag [Breakpoint] ignores the variable
// entirely.
const EnvCrashAt = "GOGRAPH_CRASH_AT"

// EnvCrashDir is the environment variable that tells the helper binary
// where to place its artefacts (WAL files, temp data).
const EnvCrashDir = "GOGRAPH_CRASH_DIR"

// EnvCrashAfter is the environment variable that delays the self-kill by a
// number of matching [Breakpoint] hits: with GOGRAPH_CRASH_AFTER=n the first n
// hits of the named point return normally and the (n+1)th kills. Unset, empty,
// malformed, or negative means "kill on the first hit" — the behaviour every
// scenario written before the countdown existed relies on.
//
// It exists because a breakpoint on a hot durability path is reached by the
// very first commit a process makes, where a crash is vacuous: nothing has
// been acknowledged, so there is nothing whose survival could be checked. See
// [Breakpoint] for the reasoning and the prior art.
//
// Without the gograph_crashinject build tag this variable is never read.
const EnvCrashAfter = "GOGRAPH_CRASH_AFTER"

// Hook is a test-point callback: [Breakpoint] calls it with the name of
// every test point reached while it is installed by [SetHook]. It runs on
// the goroutine that reached the point, inside the production code path
// (possibly with that path's locks held), and must be safe for concurrent
// use. Only builds with the gograph_testpoint tag ever call it.
type Hook func(name string)

// Breakpoint is the crash-injection and test-point hook embedded in
// production durability paths (for example store/wal.Writer.Truncate and
// store/checkpoint). Its behaviour is selected at compile time:
//
//   - Without the gograph_crashinject and gograph_testpoint build tags
//     (every released binary) it is a no-op the compiler elides — no
//     environment lookup, no hook, no signal. See crashpoint_disabled.go.
//   - With the gograph_crashinject build tag it reads GOGRAPH_CRASH_AT
//     and, when it equals name, sends SIGKILL to the current process to
//     simulate an abrupt crash at this exact execution point. See
//     crashpoint_enabled.go.
//   - With the gograph_testpoint build tag it first calls the [Hook]
//     installed by [SetHook], if any. See testpoint_enabled.go.
//
// name must be non-empty; an empty name is silently ignored so that
// callers cannot accidentally crash when the environment variable is
// unset.
//
// Breakpoint is safe for concurrent use: in the crash-injection build it
// reads an environment variable set once at process startup and takes no
// locks; in the test-point build it loads the hook atomically; in the
// default build it does nothing.
//
// The concrete implementations live in crashpoint_disabled.go,
// crashpoint_crashonly.go, crashpoint_enabled.go, testpoint_enabled.go and
// testpoint_nocrash.go.
