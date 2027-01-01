package keyident

import (
	"math"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

type bits struct{}

func (bits) Encode(b []byte, v float64) ([]byte, error) { return codec.Float64Weight().Encode(b, v) }
func (bits) Decode(b []byte) (float64, []byte, error)   { return codec.Float64Weight().Decode(b) }

// TestExact: types whose == is that of the bits need no codec.
func TestExact(t *testing.T) {
	testfw.Begin(t)
	type plain struct {
		a string   //nolint:unused // Exact reads the fields by reflection
		b [2]int32 //nolint:unused // Exact reads the fields by reflection
	}
	type blank struct {
		_ int
		a int //nolint:unused // Exact reads the fields by reflection
	}
	if !Exact[string]() || !Exact[int64]() || !Exact[[16]byte]() || !Exact[plain]() {
		t.Error("a type of strings and integers is not exact")
	}
	if Exact[float64]() || Exact[[2]float32]() || Exact[any]() || Exact[*int]() || Exact[struct{ c complex64 }]() || Exact[blank]() {
		t.Error("a type whose == is not that of its bits is exact")
	}
}

// TestFloatKeys: 0.0 and -0.0 are two keys and a NaN is one, alone and in a pair.
func TestFloatKeys(t *testing.T) {
	testfw.Begin(t)
	k := New[float64](bits{})
	neg, nan := math.Copysign(0, -1), math.NaN()
	if k.Same(0, neg) || !k.Same(nan, nan) || !k.Same(neg, neg) || k.EqualsItself(nan) || !k.EqualsItself(neg) {
		t.Error("the keys are compared as Go compares them")
	}
	m, p := NewMap[float64, int](k), NewPairMap[float64, int](k)
	for i, key := range []float64{0, neg, nan} {
		m.Set(key, i)
		p.Set([2]float64{key, 0}, i)
	}
	m.Delete(neg)
	if v, ok := m.Get(nan); !ok || v != 2 || m.Len() != 2 {
		t.Errorf("NaN holds %d, %v in a map of %d", v, ok, m.Len())
	}
	if _, ok := m.Get(neg); ok {
		t.Error("-0.0 is still there")
	}
	if v, ok := p.Get([2]float64{neg, 0}); !ok || v != 1 || p.Len() != 3 {
		t.Errorf("the pair of -0.0 holds %d, %v in a map of %d", v, ok, p.Len())
	}
	m.Clear()
	if m.Len() != 0 {
		t.Error("the map is not empty")
	}
}
