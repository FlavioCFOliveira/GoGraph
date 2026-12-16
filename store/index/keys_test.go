package index

import (
	"bytes"
	"cmp"
	"math"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// The §12.6 key encoding (task 3502, proving task 3438): order-preserving
// within each class, prefix-free, −0 and NaN canonical, the D21 oversize form
// at exactly MaxInlineValueBytes, and the decoder of stored VE1 bytes
// (appendEnc, run by every recheck and purge) agreeing with the value codec
// on every input (fuzzed).

// keyOf is AppendKey failing t.
func keyOf(t interface{ Fatalf(string, ...any) }, v value.PropertyValue) []byte {
	b, err := AppendKey(nil, v)
	if err != nil {
		t.Fatalf("AppendKey(%v): %v", v, err)
	}
	return b
}

// TestKeyOrderProperty checks, for random pairs of one class, that the
// memcmp order of the encodings is the value order (integers; floats with −0
// = 0 and NaN above +Inf; strings by bytes, NUL included; string lists
// element-wise, a prefix list first), and that distinct encodings are never
// a prefix of one another.
func TestKeyOrderProperty(t *testing.T) {
	str := rapid.StringOfN(rapid.SampledFrom([]rune{0, 'a', 'b', 0xFF, 'é'}), 0, 4, -1)
	rapid.Check(t, func(t *rapid.T) {
		var a, b value.PropertyValue
		var want int
		switch rapid.IntRange(0, 3).Draw(t, "class") {
		case 0:
			x, y := rapid.Int64().Draw(t, "x"), rapid.Int64().Draw(t, "y")
			a, b, want = value.Int64Value(x), value.Int64Value(y), cmp.Compare(x, y)
		case 1:
			fl := rapid.OneOf(rapid.Float64(), rapid.SampledFrom([]float64{0, math.Copysign(0, -1), math.NaN(), math.Inf(1), math.Inf(-1)}))
			x, y := fl.Draw(t, "x"), fl.Draw(t, "y")
			a, b = value.Float64Value(x), value.Float64Value(y)
			switch {
			case math.IsNaN(x) && math.IsNaN(y):
				want = 0
			case math.IsNaN(x):
				want = 1
			case math.IsNaN(y):
				want = -1
			default:
				want = cmp.Compare(x, y) // −0 == 0
			}
		case 2:
			x, y := str.Draw(t, "x"), str.Draw(t, "y")
			a, b, want = value.StringValue(x), value.StringValue(y), strings.Compare(x, y)
		default:
			xs := rapid.SliceOfN(str, 0, 3).Draw(t, "xs")
			ys := rapid.SliceOfN(str, 0, 3).Draw(t, "ys")
			list := func(ss []string) value.PropertyValue {
				out := make([]value.PropertyValue, len(ss))
				for i, s := range ss {
					out[i] = value.StringValue(s)
				}
				return value.ListValue(out)
			}
			a, b = list(xs), list(ys)
			want = cmpStrings(xs, ys)
		}
		ka, kb := keyOf(t, a), keyOf(t, b)
		if got := bytes.Compare(ka, kb); got != want {
			t.Fatalf("Compare(enc(%v), enc(%v)) = %d, want %d", a, b, got, want)
		}
		if want != 0 && (bytes.HasPrefix(ka, kb) || bytes.HasPrefix(kb, ka)) {
			t.Fatalf("enc(%v) and enc(%v) are prefixes of one another", a, b)
		}
	})
}

// cmpStrings compares string lists element-wise, a proper prefix first.
func cmpStrings(x, y []string) int {
	for i := range min(len(x), len(y)) {
		if c := strings.Compare(x[i], y[i]); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(x), len(y))
}

// TestEntryKeyForms pins the inline/oversize boundary of D21 (task 3438
// FINDING 4668) and the shape checks of splitEntryKey and formMatches.
func TestEntryKeyForms(t *testing.T) {
	tests := []struct {
		name     string
		bodyLen  int // a string body: encoding = 1 + body + 2
		oversize bool
	}{
		{"short", 10, false},
		{"exactly the inline limit", MaxInlineValueBytes - 3, false},
		{"one byte over", MaxInlineValueBytes - 2, true},
		{"far over", 3 * MaxInlineValueBytes, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := value.StringValue(strings.Repeat("x", tc.bodyLen))
			key, f, err := AppendEntryKey(nil, v, 42)
			if err != nil {
				t.Fatal(err)
			}
			if over := f&btree.FlagOversize != 0; over != tc.oversize {
				t.Fatalf("oversize flag %v, want %v", over, tc.oversize)
			}
			if len(key) > btree.MaxKeyBytes {
				t.Fatalf("key of %d bytes exceeds the tree limit %d", len(key), btree.MaxKeyBytes)
			}
			part, id, ok := splitEntryKey(key, f)
			if !ok || id != 42 {
				t.Fatalf("splitEntryKey: %v, %d", ok, id)
			}
			enc := keyOf(t, v)
			if !formMatches(part, f, enc) {
				t.Fatal("formMatches refused the entry's own value")
			}
			other := keyOf(t, value.StringValue(strings.Repeat("x", tc.bodyLen-1)+"y"))
			if formMatches(part, f, other) {
				t.Fatal("formMatches accepted another value")
			}
			if tc.oversize {
				if _, _, ok := splitEntryKey(key[:len(key)-1], f); ok {
					t.Fatal("splitEntryKey accepted an oversize key of the wrong length")
				}
			}
		})
	}
	if _, _, ok := splitEntryKey(make([]byte, idBytes), 0); ok {
		t.Fatal("splitEntryKey accepted a key without a value part")
	}
}

// FuzzAppendEnc feeds arbitrary stored VE1 bytes (kind byte, value bytes) to
// the decoder every recheck and purge runs on record bytes: it never panics,
// and whenever the value codec accepts the same bytes as exactly one value,
// appendEnc accepts them and yields that value's AppendKey encoding. The key
// helpers never panic on the result.
func FuzzAppendEnc(f *testing.F) {
	for _, v := range []value.PropertyValue{
		value.Int64Value(-5), value.Float64Value(math.Copysign(0, -1)), value.Float64Value(math.NaN()),
		value.StringValue("a\x00b"), value.BytesValue([]byte{0, 1}), value.BoolValue(true),
		value.ListValue([]value.PropertyValue{value.Int64Value(1), value.StringValue("x")}),
	} {
		b, err := record.AppendValue(nil, v)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) == 0 {
			return
		}
		enc, encErr := appendEnc(nil, record.Kind(b[0]), b[1:], true)
		if encErr == nil {
			part, flags := appendKeyForm(nil, enc)
			_ = formMatches(part, flags, enc) // must not panic
		}
		v, n, decErr := record.DecodeValuePrefix(b)
		if decErr != nil || n != len(b) {
			return
		}
		if encErr != nil {
			t.Fatalf("appendEnc refused bytes the value codec decodes as %v: %v", v, encErr)
		}
		want, err := AppendKey(nil, v)
		if err != nil {
			return // the value codec decodes what its encoder refuses: not this decoder's concern
		}
		if !bytes.Equal(enc, want) {
			t.Fatalf("appendEnc(%x) = %x, AppendKey(%v) = %x", b, enc, v, want)
		}
	})
}
