//go:build !gograph_testpoint

package crash_test

import (
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// testPoints reports that the binary carries the gograph_testpoint tag; without
// it production test points are no-ops and every crash point is an operation
// count.
const testPoints = false

// installCrashPoint is never called without the gograph_testpoint tag.
func installCrashPoint(t testing.TB, _ *testfw.Env, _ *rand.Rand, _ func()) string {
	t.Helper()
	t.Fatalf("installCrashPoint needs the gograph_testpoint build tag")
	return ""
}
