package undo

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestStreamMarks: a pass gets each marked stream once, in ascending order, and a mark set after the
// marks were taken is there for the next one.
func TestStreamMarks(t *testing.T) {
	testfw.Begin(t)
	var m streamMarks
	var s streamSet
	want := []int{0, 1, 63, 64, 700, MaxStreams - 1}
	for _, i := range []int{700, 0, 64, MaxStreams - 1, 1, 63, 0} {
		m.set(i)
	}
	m.moveTo(&s)
	m.set(2)
	var got []int
	for i := range s.all {
		got = append(got, i)
		s.clear(i) // as a pass does
	}
	if !slices.Equal(got, want) || !s.empty() {
		t.Errorf("the pass got %v, want %v", got, want)
	}
	m.moveTo(&s)
	if !s.has(2) || s.has(0) {
		t.Error("the next pass does not get the one new mark")
	}
}
