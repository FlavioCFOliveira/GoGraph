package graphml

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestElementBound_4062 reads documents through a reader with a small bound: an element
// over it is refused, a document of many elements under it is not.
func TestElementBound_4062(t *testing.T) {
	testfw.Begin(t)
	const bound = 64 << 10
	small := strings.Repeat("x", 1<<10)
	big := strings.Repeat("x", 2*bound)
	read := func(doc string) (data int, err error) {
		in := &elementReader{r: strings.NewReader(doc), max: bound}
		err = streamTokens(t.Context(), &tokenReader{Decoder: xml.NewDecoder(in), in: in}, &handler{
			onGraph: func([]keyDecl) error { return nil },
			onNode:  func(string) error { return nil },
			onData:  func(string, *dataElement) error { data++; return nil },
			onEdge:  func(string, string, string, int64) error { return nil },
		})
		return data, err
	}
	for _, c := range []struct {
		name, body string
		data       int
		refused    bool
	}{
		{"node of many values", `<node id="a">` + strings.Repeat(`<data key="k">`+small+`</data>`, 300) + `</node>`, 300, false},
		{"value", `<node id="a"><data key="k">` + big + `</data></node>`, 0, true},
		{"node key", `<node id="` + big + `"/>`, 0, true},
		{"edge key", `<edge source="a" target="` + big + `"/>`, 0, true},
		{"unknown element of many parts", `<desc>` + strings.Repeat(`<p>`+small+`</p>`, 300) + `</desc>`, 0, false},
		{"unknown element", `<desc><p>` + big + `</p></desc>`, 0, true},
	} {
		data, err := read(`<graphml><graph>` + c.body + `</graph></graphml>`)
		if errors.Is(err, ErrElementTooLarge) != c.refused || err != nil && !c.refused || data != c.data {
			t.Errorf("%s: %d values, %v; want %d, refused %t", c.name, data, err, c.data, c.refused)
		}
	}
}

// TestCheckText_4062: the size a writer checks is the one the encoder writes.
func TestCheckText_4062(t *testing.T) {
	testfw.Begin(t)
	s := "a\"'&<>\t\n\ré]]>"
	var b strings.Builder
	if err := xml.EscapeText(&b, []byte(s)); err != nil {
		t.Fatal(err)
	}
	if got := escapedBytes(s); got != b.Len() {
		t.Errorf("escapedBytes = %d, the encoder writes %d", got, b.Len())
	}
	fits := strings.Repeat("x", MaxElementBytes)
	if err := checkText("value", "n", fits); err != nil {
		t.Errorf("at the bound: %v", err)
	}
	if err := checkText("value", "n", fits, "y"); !errors.Is(err, ErrElementTooLarge) {
		t.Errorf("one byte over it: %v, want ErrElementTooLarge", err)
	}
}

// TestKeyBudget_4062: the bound on the declarations counts their memory.
func TestKeyBudget_4062(t *testing.T) {
	testfw.Begin(t)
	for _, name := range []string{"k", strings.Repeat("n", 1<<16)} {
		var b keyBudget
		n := 0
		for b.add(name, "node", name, "long") == nil {
			n++
		}
		if most := maxKeyBytes / (keyDeclBytes + 2*len(name)); n > most || n < most/2 {
			t.Errorf("%d declarations with names of %d bytes accepted, want about %d", n, len(name), most)
		}
	}
}

// keyFlood is a document of <key> declarations without end, with ids of 60 KB.
type keyFlood struct {
	n   int
	buf string
}

func (k *keyFlood) Read(p []byte) (int, error) {
	if k.buf == "" {
		k.n++
		if k.n == 1 {
			k.buf = "<graphml>"
		} else {
			k.buf = fmt.Sprintf(`<key id="k%d%s" for="node" attr.name="a" attr.type="string"/>`, k.n, strings.Repeat("k", 60_000))
		}
	}
	n := copy(p, k.buf)
	k.buf = k.buf[n:]
	return n, nil
}

// TestKeyFlood_4062: a schema without end stops at the bound, without a byte cap.
func TestKeyFlood_4062(t *testing.T) {
	testfw.Begin(t)
	if _, _, err := ReadIntoCappedCtx(t.Context(), &keyFlood{}, 0); !errors.Is(err, ErrTooManyKeys) {
		t.Errorf("err = %v, want ErrTooManyKeys", err)
	}
}

// TestDataBeyondDeclared_4062: a node may carry as many values as there are declared
// properties, above 65,536 too, and its labels.
func TestDataBeyondDeclared_4062(t *testing.T) {
	testfw.Begin(t)
	const keys = 1<<16 + 10
	doc := func(data int) io.Reader {
		var b strings.Builder
		b.WriteString("<graphml>")
		for i := range keys {
			fmt.Fprintf(&b, `<key id="k%d" for="node" attr.name="a%d" attr.type="long"/>`, i, i)
		}
		b.WriteString(`<graph><node id="n">`)
		for i := range data {
			fmt.Fprintf(&b, `<data key="k%d">1</data>`, i)
		}
		b.WriteString(`</node></graph></graphml>`)
		return strings.NewReader(b.String())
	}
	if _, _, err := ReadInto(doc(keys + 1)); err != nil {
		t.Errorf("one value for each key and the labels: %v", err)
	}
	if _, _, err := ReadInto(doc(keys + 2)); !errors.Is(err, ErrTooManyData) {
		t.Errorf("one more: %v, want ErrTooManyData", err)
	}
}
