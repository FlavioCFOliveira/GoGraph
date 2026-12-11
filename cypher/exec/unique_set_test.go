package exec

// unique_set_test.go — the pointer-free UNIQUE value set (rmp #3359).
//
// Layer: short.

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"testing"
)

// TestUniqueSet_Operations pins each operation's contract, including the empty
// string and a value long enough to need a multi-byte length prefix.
func TestUniqueSet_Operations(t *testing.T) {
	t.Parallel()
	long := string(make([]byte, 300))
	for _, n := range []int{0, 1, 100} {
		t.Run(fmt.Sprintf("presized=%d", n), func(t *testing.T) {
			t.Parallel()
			s := newUniqueSet(n)
			for _, v := range []string{"", "a", "\x00s\x00a", long} {
				if s.has(v) {
					t.Fatalf("has(%q) on a set without it", v)
				}
				if !s.add(v) {
					t.Fatalf("add(%q) reported present", v)
				}
				if s.add(v) {
					t.Fatalf("second add(%q) reported absent", v)
				}
				if !s.has(v) {
					t.Fatalf("has(%q) false after add", v)
				}
			}
			if s.len() != 4 {
				t.Fatalf("len = %d, want 4", s.len())
			}
			if !s.remove("a") || s.remove("a") || s.has("a") || !s.has(long) || s.len() != 3 {
				t.Fatalf("remove contract broken: len=%d", s.len())
			}
			if !s.add("a") || !s.has("a") {
				t.Fatal("re-add after remove failed")
			}
		})
	}
}

// TestUniqueSet_EquivalentToMap is the property test: random sequences of add,
// remove and has, over key spaces small enough to revisit keys and large enough
// to force growth, shrink, tombstone reuse and arena compaction, must agree with
// a reference map[string]struct{} after every operation.
func TestUniqueSet_EquivalentToMap(t *testing.T) {
	t.Parallel()
	for seed := uint64(1); seed <= 8; seed++ {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewPCG(seed, seed*0x9e3779b97f4a7c15)) //nolint:gosec // G404: a seeded, reproducible test schedule
			keySpace := 16 << (seed % 8)                                // 16 .. 2048
			s := newUniqueSet(0)
			ref := map[string]struct{}{}
			for op := 0; op < 6000; op++ {
				k := "\x00s\x00" + strconv.Itoa(rng.IntN(keySpace)) + string(make([]byte, rng.IntN(40)))
				// Phases bias towards inserts then removals, so the set both grows and
				// drains, which exercises the shrink and compaction paths.
				insertBias := 70
				if (op/1500)%2 == 1 {
					insertBias = 25
				}
				switch r := rng.IntN(100); {
				case r < insertBias:
					_, had := ref[k]
					ref[k] = struct{}{}
					if got := s.add(k); got == had {
						t.Fatalf("op %d: add(%q) = %v, reference had=%v", op, k, got, had)
					}
				default:
					_, had := ref[k]
					delete(ref, k)
					if got := s.remove(k); got != had {
						t.Fatalf("op %d: remove(%q) = %v, reference had=%v", op, k, got, had)
					}
				}
				probe := "\x00s\x00" + strconv.Itoa(rng.IntN(keySpace))
				if _, want := ref[probe]; s.has(probe) != want {
					t.Fatalf("op %d: has(%q) = %v, want %v", op, probe, !want, want)
				}
				if s.len() != len(ref) {
					t.Fatalf("op %d: len = %d, reference %d", op, s.len(), len(ref))
				}
			}
			got := slices.Sorted(s.all())
			want := slices.Sorted(maps.Keys(ref))
			if !slices.Equal(got, want) {
				t.Fatalf("all() differs from reference: %d vs %d values", len(got), len(want))
			}
			assertUniqueSetBounded(t, s)
		})
	}
}

// TestUniqueSet_BoundedByLiveData proves that a set drained after a large
// insert gives its memory back: the table and the arena shrink to the live data.
func TestUniqueSet_BoundedByLiveData(t *testing.T) {
	t.Parallel()
	s := newUniqueSet(0)
	const n = 20000
	for i := 0; i < n; i++ {
		s.add("\x00s\x00value-" + strconv.Itoa(i))
	}
	assertUniqueSetBounded(t, s)
	for i := 10; i < n; i++ {
		s.remove("\x00s\x00value-" + strconv.Itoa(i))
	}
	if s.len() != 10 {
		t.Fatalf("len = %d, want 10", s.len())
	}
	assertUniqueSetBounded(t, s)
	if len(s.slots) > 32 || cap(s.arena) > uniqueSetDeadFloor*4 {
		t.Fatalf("drained set kept %d slots and %d arena bytes for 10 values", len(s.slots), cap(s.arena))
	}
	for i := 0; i < 10; i++ {
		if !s.has("\x00s\x00value-" + strconv.Itoa(i)) {
			t.Fatalf("value %d lost by a shrink", i)
		}
	}
}

// assertUniqueSetBounded checks the documented bounds: table at most eight
// slots per live value (or the minimum), and dead arena bytes at most the live
// ones plus the floor.
func assertUniqueSetBounded(t *testing.T, s *uniqueSet) {
	t.Helper()
	if len(s.slots) > uniqueSetMinSlots && len(s.slots) > 8*s.live {
		t.Fatalf("table of %d slots for %d live values", len(s.slots), s.live)
	}
	if liveBytes := len(s.arena) - s.dead; s.dead > liveBytes+uniqueSetDeadFloor {
		t.Fatalf("arena holds %d dead bytes for %d live bytes", s.dead, liveBytes)
	}
}

// TestUniqueSet_BackingMemoryHoldsNoPointers is the reason the type exists: the
// set's heap objects must be noscan for the garbage collector. Every field is
// either pointer-free or a slice whose element type is pointer-free; the slice
// headers live in the one *uniqueSet object per constraint.
func TestUniqueSet_BackingMemoryHoldsNoPointers(t *testing.T) {
	t.Parallel()
	typ := reflect.TypeFor[uniqueSet]()
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		ft := f.Type
		if ft.Kind() == reflect.Slice {
			ft = ft.Elem()
		}
		if hasPointers(ft) {
			t.Errorf("field %s (%s) puts pointers in the set's backing memory", f.Name, f.Type)
		}
	}
}

// hasPointers reports whether a value of type t contains a pointer the garbage
// collector must scan.
func hasPointers(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		return false
	case reflect.Array:
		return t.Len() > 0 && hasPointers(t.Elem())
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if hasPointers(t.Field(i).Type) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

// FuzzUniqueSet drives the set with an arbitrary operation stream and checks it
// against a reference map after every operation.
func FuzzUniqueSet(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 0x81, 0x82, 0x41, 4, 4, 0x84})
	f.Fuzz(func(t *testing.T, ops []byte) {
		s := newUniqueSet(0)
		ref := map[string]struct{}{}
		for i, b := range ops {
			k := strconv.Itoa(int(b & 0x3f))
			_, had := ref[k]
			switch b >> 6 {
			case 0, 1:
				ref[k] = struct{}{}
				if s.add(k) == had {
					t.Fatalf("op %d: add(%q) disagrees with reference had=%v", i, k, had)
				}
			case 2:
				delete(ref, k)
				if s.remove(k) != had {
					t.Fatalf("op %d: remove(%q) disagrees with reference had=%v", i, k, had)
				}
			default:
				if s.has(k) != had {
					t.Fatalf("op %d: has(%q) disagrees with reference had=%v", i, k, had)
				}
			}
			if s.len() != len(ref) {
				t.Fatalf("op %d: len %d, reference %d", i, s.len(), len(ref))
			}
		}
	})
}

// BenchmarkUniqueSet compares insert and lookup of the pointer-free set with
// the map[string]struct{} it replaced, over the same canonical keys.
func BenchmarkUniqueSet(b *testing.B) {
	const n = 1 << 16
	keys := make([]string, n)
	for i := range keys {
		keys[i] = "\x00s\x00" + fmt.Sprintf("user-%08d@example.com", i)
	}
	b.Run("insert/uniqueSet", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			s := newUniqueSet(0)
			for _, k := range keys {
				s.add(k)
			}
		}
	})
	b.Run("insert/map", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			m := map[string]struct{}{}
			for _, k := range keys {
				m[k] = struct{}{}
			}
		}
	})
	s := newUniqueSet(0)
	m := map[string]struct{}{}
	for _, k := range keys {
		s.add(k)
		m[k] = struct{}{}
	}
	b.Run("lookup/uniqueSet", func(b *testing.B) {
		b.ReportAllocs()
		i := 0
		for b.Loop() {
			if !s.has(keys[i&(n-1)]) {
				b.Fatal("missing key")
			}
			i++
		}
	})
	b.Run("lookup/map", func(b *testing.B) {
		b.ReportAllocs()
		i := 0
		for b.Loop() {
			if _, ok := m[keys[i&(n-1)]]; !ok {
				b.Fatal("missing key")
			}
			i++
		}
	})
}
