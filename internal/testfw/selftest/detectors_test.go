package selftest_test

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// row is one detector and the inner test that must trip it.
type row struct {
	name string
	// run executes the inner test, faulty or healthy.
	run func(t *testing.T, env *testfw.Env, isFaulty bool) outcome
	// want lists texts the detector reports on the faulty run; none may appear
	// on the healthy one.
	want []string
}

// minRows guards the table against a silently lost group of rows.
const minRows = 24

// TestDetectors runs every row twice: the detector must accept the healthy
// inner test and reject the faulty one with its own text.
func TestDetectors(t *testing.T) {
	testfw.Begin(t)
	var rows []row
	for _, group := range [][]row{frameworkRows(), storageRows(), checkerRows()} {
		rows = append(rows, group...)
	}
	if len(rows) < minRows {
		t.Fatalf("%d rows, want at least %d", len(rows), minRows)
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			env := testfw.Begin(t)
			if len(r.want) == 0 {
				t.Fatal("the row names no text the detector must report")
			}
			good := r.run(t, env, false)
			if good.failed {
				t.Fatalf("the healthy inner test is rejected:\n%s", good.out)
			}
			bad := r.run(t, env, true)
			if !bad.failed {
				t.Fatalf("the detector accepts the faulty inner test:\n%s", bad.out)
			}
			for _, w := range r.want {
				if !strings.Contains(bad.out, w) {
					t.Errorf("the report on the faulty inner test lacks %q:\n%s", w, bad.out)
				}
				if strings.Contains(good.out, w) {
					t.Errorf("the healthy inner test also reports %q:\n%s", w, good.out)
				}
			}
		})
	}
}
