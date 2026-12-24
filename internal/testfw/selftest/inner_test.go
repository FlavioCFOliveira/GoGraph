package selftest_test

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
)

// inner returns the mode of an inner test, which runs only in a child process.
func inner(t *testing.T) string {
	t.Helper()
	mode := os.Getenv(innerEnv)
	if mode == "" {
		t.Skip("inner test: runs only in a child process of TestDetectors")
	}
	return mode
}

// healthy and faulty prefix a mode with what the inner test does about it.
const (
	healthy = "healthy:"
	faulty  = "faulty:"
)

func modeOf(kind string, isFaulty bool) string {
	if isFaulty {
		return faulty + kind
	}
	return healthy + kind
}

// leak starts a goroutine that outlives the test, or one that has ended when
// faulty is not set.
func leak(isFaulty bool) {
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		<-stop
	}()
	if !isFaulty {
		close(stop)
		<-done
	}
}

// TestInner is the inner test of a child process.
func TestInner(t *testing.T) {
	mode := inner(t)
	env := testfw.Begin(t)
	kind, isFaulty := strings.CutPrefix(mode, faulty)
	if !isFaulty {
		kind = strings.TrimPrefix(mode, healthy)
	}
	switch kind {
	case "draw": // the faulty form fails on a draw from the test's generator
		draw := env.Rand().Uint64()
		if isFaulty {
			t.Errorf("failing draw %016X", draw)
		}
	case "stream": // the faulty form draws outside the test's generator
		for range 100 {
			n := env.Rand().Uint64()
			if isFaulty {
				n = outsideDraw(t)
			}
			fmt.Printf("DRAW %016X\n", n)
		}
	case "goroutine":
		leak(isFaulty)
	case "parallel-goroutine": // only Main can see this leak
		env.Parallel()
		leak(isFaulty)
	case "resource":
		env.RequireClosed("the inner resource", func() bool { return !isFaulty })
	case "tempdir": // the faulty form fails, so its directory must stay
		if err := os.WriteFile(filepath.Join(env.TempDir(), "data"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if isFaulty {
			t.Error("deliberate failure")
		}
	case "pagecache": // the drawn value must be the pinned one, 8 MiB
		if o, _ := engcfg.New(t, env).Paged(); o.PageCacheBytes != 8<<20 {
			t.Errorf("the page cache has %d bytes, want 8 MiB", o.PageCacheBytes)
		}
	default:
		t.Fatalf("unknown inner mode %q", mode)
	}
}

// outsideDraw returns a number no seed determines.
func outsideDraw(t *testing.T) uint64 {
	t.Helper()
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return binary.LittleEndian.Uint64(b[:])
}

// started counts the TestSeed functions that ran in this process.
var started atomic.Uint64

// printSeed prints the seed of the running test. The faulty form derives it
// from the position of the test in the run.
func printSeed(t *testing.T) {
	t.Helper()
	mode := inner(t)
	seed := testfw.Begin(t).Seed()
	if n := started.Add(1); strings.HasPrefix(mode, faulty) {
		seed = n
	}
	fmt.Printf("SEED %s %016X\n", t.Name(), seed)
}

func TestSeedA(t *testing.T) { printSeed(t) }
func TestSeedB(t *testing.T) { printSeed(t) }
func TestSeedC(t *testing.T) { printSeed(t) }
func TestSeedD(t *testing.T) { printSeed(t) }

// budgetTest fails in the faulty form.
func budgetTest(t *testing.T) {
	t.Helper()
	mode := inner(t)
	testfw.Begin(t)
	if strings.HasPrefix(mode, faulty) {
		t.Error("deliberate failure")
	}
}

func TestBudgetA(t *testing.T) { budgetTest(t) }
func TestBudgetB(t *testing.T) { budgetTest(t) }
func TestBudgetC(t *testing.T) { budgetTest(t) }
