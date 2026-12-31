package storecheck

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestZerosAfterTheLogAreNoFinding: a log that was in use ends with zeros (store/wal, fill.go).
func TestZerosAfterTheLogAreNoFinding(t *testing.T) {
	env := testfw.Begin(t)
	f := buildFixture(t, env, simBackend(t, env))
	segs := walSegments(t, f.b)
	editWAL(t, f.b, segs[len(segs)-1], func(data []byte) []byte { return append(data, make([]byte, 64<<10)...) })
	f.b.refresh()
	if rep := check(t, f.b.input(), LevelCrossRef); !rep.OK() || len(rep.Findings) != 0 {
		t.Errorf("zeros after the last frame give findings:\n%s", rep)
	}
}
