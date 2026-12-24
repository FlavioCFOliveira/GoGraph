package index_test

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/propeq"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
)

// zones are names of different lengths, one with the byte the encoding escapes.
var zones = []string{"", "Europe/Lisbon", "A\x00B", strings.Repeat("z", 255)}

// element returns a number or a zoned temporal of a small domain, so that two are often
// equal.
func element(r *rand.Rand) value.PropertyValue {
	switch r.IntN(5) {
	case 0:
		return value.Int64Value(r.Int64N(3))
	case 1:
		return value.StringValue(strings.Repeat("s", r.IntN(3)))
	case 2:
		return value.TemporalValue(value.Temporal{Kind: value.TemporalTime, Nanos: 40_000e9 + r.Int64N(2)})
	default:
		return value.TemporalValue(value.Temporal{Kind: value.TemporalDateTime, Seconds: r.Int64N(2)})
	}
}

// respell writes v in another way that is equal to it.
func respell(r *rand.Rand, v value.PropertyValue) value.PropertyValue {
	if i, ok := v.Int64(); ok && r.IntN(2) == 0 {
		return value.Float64Value(float64(i))
	}
	t, ok := v.Temporal()
	if !ok {
		return v
	}
	off := int32(r.IntN(5)-2) * 3600
	if t.Kind == value.TemporalTime {
		t.Nanos += int64(off-t.Offset) * 1e9
	} else {
		t.Zone = zones[r.IntN(len(zones))]
	}
	t.Offset = off
	return value.TemporalValue(t)
}

// TestUniqueFindsEveryForm: a UNIQUE constraint refuses a value that equals a stored one
// and no other, for lists of numbers and zoned temporals. Each element has several
// encodings of different lengths, so equal lists lie far apart in the index, some whole and
// some as prefix and hash (rmp #4025). The oracle compares the values, not their keys.
func TestUniqueFindsEveryForm(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := t.Context()
	g := openGraph(t)
	createConstraint(ctx, t, g, "u", "L", "p", index.ConstraintUnique, "")
	var held []value.PropertyValue
	create := func(v value.PropertyValue) error {
		return g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
			_, err := tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: v}})
			return err
		})
	}
	var refusals, whole, hashed int
	for i := range testfw.AtLeast(r, 500) {
		var elems []value.PropertyValue
		if len(held) > 0 && r.IntN(2) == 0 {
			// Another way to write a stored list, sometimes with one other element.
			from, _ := held[r.IntN(len(held))].List()
			for _, e := range from {
				elems = append(elems, respell(r, e))
			}
			if len(elems) > 0 && r.IntN(3) == 0 {
				elems[r.IntN(len(elems))] = element(r)
			}
		} else {
			n := r.IntN(5)
			if r.IntN(4) == 0 {
				n = 5 + r.IntN(100) // from 256 bytes up to beyond the longest whole key
			}
			for range n {
				elems = append(elems, respell(r, element(r)))
			}
		}
		v := value.ListValue(elems)
		want := false
		for _, h := range held {
			want = want || propeq.Equal(h, v)
		}
		err := create(v)
		var c *index.ConstraintError
		if err != nil && !errors.As(err, &c) {
			t.Fatal(err)
		}
		if got := err != nil; got != want {
			t.Fatalf("value %d: refused = %t, want %t: %d elements %v", i, got, want, len(elems), elems)
		}
		if want {
			refusals++
			continue
		}
		held = append(held, v)
		enc, err := index.AppendKey(nil, v)
		if err != nil {
			t.Fatal(err)
		}
		if len(enc) > index.MaxInlineValueBytes {
			hashed++
		} else {
			whole++
		}
	}
	t.Logf("%d refused, %d stored whole and %d as prefix and hash", refusals, whole, hashed)
	if refusals == 0 || whole == 0 || hashed == 0 {
		t.Error("a form was not covered")
	}
	// Every pair of keys agrees with the values.
	for i := range held {
		a, err := index.AppendFoldedKey(nil, held[i])
		if err != nil {
			t.Fatal(err)
		}
		again, _ := held[i].List()
		for k := range again {
			again[k] = respell(r, again[k])
		}
		b, err := index.AppendFoldedKey([]byte("x"), value.ListValue(again))
		if err != nil || !bytes.Equal(b[1:], a) {
			t.Fatalf("two ways to write list %d fold to different keys: %v", i, err)
		}
	}
}
