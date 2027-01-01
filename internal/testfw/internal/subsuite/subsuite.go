// Package subsuite is a test-only base suite for the testfw tests. Like the
// suites under internal/testfw/conform, it calls [testfw.Begin] from its own
// package inside a subtest of a test that lives in another package; the
// testfw tests use it to prove that the reproduce line of such a subtest
// reruns it in the package under test.
//
// The package holds no state; [Run] is safe for concurrent use.
package subsuite

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// SubtestName is the name of the subtest [Run] starts.
const SubtestName = "sub"

// Run runs fn in a subtest of t named [SubtestName], passing the Env that
// testfw.Begin, called from this package, returns for the subtest.
func Run(t *testing.T, fn func(t *testing.T, env *testfw.Env)) {
	t.Helper()
	t.Run(SubtestName, func(t *testing.T) {
		fn(t, testfw.Begin(t))
	})
}
