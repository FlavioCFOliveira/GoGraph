package pagecache

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestCheckMark: a check is remembered for the version of the frame it was made
// for and for nothing else, whatever changes the frame, and a late mark is not
// taken (rmp #4175).
func TestCheckMark(t *testing.T) {
	testfw.Begin(t)
	ft, err := NewFrameTable(3, nil)
	if err != nil {
		t.Fatal(err)
	}
	const f, last = 1, pagefile.PageSize/8 - 1
	page := MakeBinding(uint8(pagefile.FileKindProps), 7)
	// change runs fn under the exclusive latch, as every path that changes a
	// frame does, and returns the version after it.
	change := func(fn func()) Version {
		if !ft.ExclusiveTryAcquire(f) {
			t.Fatal("the frame is latched")
		}
		fn()
		ft.ExclusiveRelease(f)
		return Version(uint64(ft.State(f)) & validateMask)
	}
	v := change(func() { ft.Bind(f, page); ft.SetFrameState(f, FrameBound) })
	for _, word := range []int{1, last} {
		if ft.Checked(f, v, word) {
			t.Fatalf("word %d is marked before any check", word)
		}
		ft.MarkChecked(f, v, word)
		if !ft.Checked(f, v, word) {
			t.Fatalf("word %d: the mark is lost", word)
		}
	}
	if ft.Checked(f, v, 2) || ft.Checked(f, v, last-1) || ft.Checked(0, v, 1) || ft.Checked(2, v, 1) {
		t.Fatal("a mark answers for another word or frame")
	}
	ft.MarkChecked(f, v, 2) // the first check of a quarter of the page keeps the mark
	if ft.Checked(f, v, 2) || !ft.Checked(f, v, 1) {
		t.Fatal("a second check took the mark of the same version")
	}
	for name, fn := range map[string]func(){
		"write":        func() {},
		"eviction":     func() { ft.Bind(f, Unbound); ft.SetFrameState(f, FrameFree) },
		"another page": func() { ft.Bind(f, MakeBinding(uint8(pagefile.FileKindProps), 8)); ft.SetFrameState(f, FrameBound) },
		"same page":    func() { ft.Bind(f, page); ft.SetFrameState(f, FrameBound) },
	} {
		old := v
		v = change(fn)
		if ft.Checked(f, v, 1) || ft.Checked(f, v, last) {
			t.Fatalf("%s: a mark outlived the version it was made for", name)
		}
		ft.MarkChecked(f, old, 1)
		if ft.Checked(f, v, 1) || ft.Checked(f, old, 1) && old != v && ft.Validate(f, old) {
			t.Fatalf("%s: a late mark was taken", name)
		}
		ft.MarkChecked(f, v, 1)
		ft.MarkChecked(f, v, last)
		if !ft.Checked(f, v, 1) || !ft.Checked(f, v, last) {
			t.Fatalf("%s: the new version takes no mark", name)
		}
	}
	if !ft.ExclusiveTryAcquire(f) {
		t.Fatal("the frame is latched")
	}
	defer ft.ExclusiveRelease(f)
	ft.MarkChecked(f, v, 600)
	if ft.Checked(f, v, 600) {
		t.Fatal("a mark was taken while a writer held the frame")
	}
}
