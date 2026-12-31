package nodeseam

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestRegistration checks what a mistake in the registration does. This test binary links none
// of the packages that register, so every slot is empty; the test changes package state and is
// not parallel.
func TestRegistration(t *testing.T) {
	if tokenVersion != nil || setTaker != nil {
		t.Fatal("something is registered already")
	}
	t.Cleanup(func() { tokenVersion, propVersion, tokenCandidates = nil, nil, nil })
	mustPanic := func(name string, f func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s did not panic", name)
			}
		}()
		f()
	}
	mustPanic("a call without a registration", func() { TokenVersion(new(int), new(Version)) })
	reg := func() {
		RegisterIndex(func(*int, *Version) bool { return true }, func(*string, *Version) bool { return false }, Candidates[int](nil))
	}
	reg()
	if !TokenVersion(new(int), new(Version)) {
		t.Error("the registered function was not called")
	}
	mustPanic("a call for another type", func() { TokenVersion(new(string), new(Version)) })
	mustPanic("a second registration", reg)
}

// TestVersionOf: the parts of a body are handed on when its reader has them all.
func TestVersionOf(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec record.NodeBodySpec
		want bool
	}{
		{"inline", record.NodeBodySpec{Labels: []uint32{3, 9}}, true},
		{"empty", record.NodeBodySpec{}, true},
		{"properties in a chain", record.NodeBodySpec{PropsChain: record.ChainRef{Ptr: record.PagePtr(31 << 16), Total: record.PropBlockMaxBytes + 8}}, false},
	} {
		tc.spec.Adjacency = record.EmptyAdjBlock(record.InlineEntryBytesWeighted)
		body, d, err := record.AppendNodeBody(nil, &tc.spec)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		b, err := record.ParseNodeBody(d, body, record.InlineEntryBytesWeighted, 1)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var v Version
		ok := VersionOf(&b, &v)
		if ok != tc.want || v.Labels.Count() != len(tc.spec.Labels) {
			t.Errorf("%s: %v with %d labels", tc.name, ok, v.Labels.Count())
		}
	}
}
