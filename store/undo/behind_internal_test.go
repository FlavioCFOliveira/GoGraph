package undo

import (
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestBehind: purge is behind when it has not come, for more than a minute, to a horizon it set out
// for. History that a snapshot holds does not count, and neither does a queue that keeps moving.
func TestBehind(t *testing.T) {
	testfw.Begin(t)
	p := &Purger{clock: new(mvcc.Clock)}
	p.running.Store(true)
	later := func() { p.aimSince.Add(-int64(behindAfter + time.Second)) }
	for _, step := range []struct {
		what            string
		horizon, oldest uint64 // of a pass; oldest 0: nothing is left
		behind          bool
	}{
		{"the first pass", 100, 40, false},
		{"a minute later the same is left", 200, 60, true},
		{"it has come to its aim, and more is left", 200, 101, false},
		{"it moves on", 300, 250, false},
		{"nothing is left", 300, 0, false},
		{"a snapshot holds the rest", 300, 301, false},
		{"and still does", 300, 301, false},
	} {
		p.noteBehind(step.horizon, step.oldest)
		err := p.Behind()
		if (err != nil) != step.behind {
			t.Errorf("%s: %v, want behind %t", step.what, err, step.behind)
		}
		if err != nil && !strings.Contains(err.Error(), "behind for 1m") {
			t.Errorf("%s: %v names no time", step.what, err)
		}
		later()
	}
}
