package testfw

import (
	"fmt"
	"os"
	"testing"

	"go.uber.org/goleak"
)

// Main runs the tests of a package under the framework; call it from
// TestMain:
//
//	func TestMain(m *testing.M) { testfw.Main(m) }
//
// It parses the configuration (an invalid GOGRAPH_TEST_* value prints the
// variable and exits with status 2), prints "gograph test seed=<HEX>" to
// standard error, runs the tests, then fails the package (exit status 1, leak
// report on standard error) when goroutines started during the run are still
// alive. Main does not return.
func Main(m *testing.M) {
	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "testfw: %v\n", err)
		os.Exit(2)
	}
	fmt.Fprintf(os.Stderr, "gograph test seed=%016X\n", cfg.Master)
	if !cfg.MasterFromEnv {
		// go test caches results keyed on the environment variables a test
		// reads; a random seed is not part of that key.
		fmt.Fprintf(os.Stderr, "seed drawn at random; run with -count=1 or export %s\n", envSeed)
	}
	// Goroutines alive before the first test (package init) are not leaks.
	before := goleak.IgnoreCurrent()
	code := m.Run()
	if err := goleak.Find(append([]goleak.Option{before}, LeakIgnores...)...); err != nil {
		fmt.Fprintf(os.Stderr, "testfw: goroutines leaked by the package's tests: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// Parallel marks the test as parallel (t.Parallel) and disables its per-test
// goroutine-leak check, which compares against a snapshot and would report
// goroutines of tests running concurrently; [Main] still checks the package.
// Like t.Parallel after t.Setenv, it panics after a process-global setter.
func (e *Env) Parallel() {
	e.t.Helper()
	if len(e.globals) > 0 {
		panic("testfw: Env.Parallel called after a process-global setter (SetGOMAXPROCS, SetMemoryLimit, SetGCPercent)")
	}
	p, ok := e.t.(interface{ Parallel() })
	if !ok {
		e.t.Fatalf("testfw: Env.Parallel: %T cannot run in parallel", e.t)
		return
	}
	p.Parallel()
	e.parallel = true
}
