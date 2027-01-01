package jsontext

import (
	"errors"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestMain(m *testing.M) { testfw.Main(m) }

func TestEach(t *testing.T) {
	testfw.Begin(t)
	for _, c := range []struct {
		text string
		want []string // nil: refused
	}{
		{`null`, []string{}},
		{` [ ] `, []string{}},
		{`[["a","b"],["","\u00e9"]]`, []string{"a", "b", "", "é"}},
		{`[["a","b"]`, nil},
		{`[["a","b"`, nil},
		{``, nil},
		{`[["a","b"]] x`, nil},
		{`[["a","b"]] []`, nil},
		{`{"a":"b"}`, nil},
		{`"a"`, nil},
		{`[["a"]]`, nil},
		{`[["a","b","c"]]`, nil},
		{`[["a","b"],null]`, nil},
		{`[["a",1]]`, nil},
		{`[["a","\ud800"]]`, nil},
	} {
		got := []string{}
		err := EachPair([]byte(c.text), func(i int, k, v string) error {
			if 2*i != len(got) {
				t.Errorf("%s: index %d after %d strings", c.text, i, len(got))
			}
			got = append(got, k, v)
			return nil
		})
		if (err == nil) != (c.want != nil) || err == nil && !reflect.DeepEqual(got, c.want) {
			t.Errorf("EachPair(%s) = %q, %v; want %q", c.text, got, err, c.want)
		}
	}
	if err := EachString(nil, nil); err != nil {
		t.Errorf("an absent array: %v", err)
	}
	if err := EachString([]byte(`["a",2]`), func(string) error { return nil }); err == nil {
		t.Error("a number passed for a string")
	}
}

// TestEachHoldsOneElement: a text of many tiny elements takes no memory of its own when
// the caller stops at the first. As one slice it took some 9 times its size.
func TestEachHoldsOneElement(t *testing.T) {
	testfw.Begin(t)
	text := []byte("[" + strings.Repeat(`["",""],`, 1<<19) + `["",""]]`)
	stop := errors.New("stop")
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := EachPair(text, func(int, string, string) error { return stop })
	runtime.ReadMemStats(&after)
	if !errors.Is(err, stop) {
		t.Errorf("err = %v, want the callback's", err)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > 1<<20 {
		t.Errorf("allocated %d bytes for a text of %d", got, len(text))
	}
}
