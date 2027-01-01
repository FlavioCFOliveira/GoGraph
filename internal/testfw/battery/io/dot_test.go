package iobattery_test

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/dot"
	"github.com/FlavioCFOliveira/GoGraph/internal/goldens"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/ioconf"
)

// TestDOTGolden: the directed 4-cycle renders byte for byte as
// graph/io/dot/testdata/golden_cycle4.dot.
func TestDOTGolden(t *testing.T) {
	testfw.Begin(t)
	a := adjlist.New[string, int64](adjlist.Config{})
	for i, w := range []int64{10, 20, 30, 40} {
		if err := a.AddEdge(strconv.Itoa(i), strconv.Itoa((i+1)%4), w); err != nil {
			t.Fatal(err)
		}
	}
	var b bytes.Buffer
	if err := dot.Write(&b, a); err != nil {
		t.Fatalf("Write: %v", err)
	}
	goldens.Assert(t, "../../../../graph/io/dot/testdata/golden_cycle4.dot", b.Bytes())
}

// TestDOTGrammar: the DOT output of random graphs (valid UTF-8 keys:
// Graphviz reads UTF-8) parses under the grammar subset the writer emits —
// digraph ID { (ID [-> ID [label="N"]] ;)* } — back into the same nodes and
// weighted edges (an omitted label is weight 0).
func TestDOTGrammar(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	conf := &ioconf.Format{Name: "dot", StringOK: utf8.ValidString, Isolated: true}
	for i := range 4 {
		d := ioconf.NewData(r, conf, false)
		a := d.AdjList()
		var b bytes.Buffer
		if err := dot.WriteCtx(t.Context(), &b, a); err != nil {
			t.Fatalf("graph %d: WriteCtx: %v", i, err)
		}
		got, err := parseDOT(b.String())
		if err != nil {
			t.Fatalf("graph %d: output is not DOT: %v\n%s", i, err, b.String())
		}
		if want := ioconf.CanonAdjList(a); !slices.Equal(got, want) {
			t.Fatalf("graph %d: DOT describes %q, want %q\n%s", i, got, want, b.String())
		}
	}
}

// dotToken is one token of the DOT subset.
type dotToken struct {
	id   bool   // an identifier (bare or quoted)
	text string // its value, unescaped
}

// lexDOT splits s into tokens: identifiers (bare: letters, digits, '_', '.',
// '-' and non-ASCII; quoted: "…" with \" and \\ escapes, the writer's
// escaping), "->" and the punctuation { } [ ] = ;.
func lexDOT(s string) ([]dotToken, error) {
	var out []dotToken
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '-' && i+1 < len(s) && s[i+1] == '>':
			out = append(out, dotToken{text: "->"})
			i += 2
		case strings.IndexByte("{}[]=;", c) >= 0:
			out = append(out, dotToken{text: string(c)})
			i++
		case c == '"':
			var b strings.Builder
			j := i + 1
			for ; j < len(s) && s[j] != '"'; j++ {
				if s[j] == '\\' && j+1 < len(s) && (s[j+1] == '"' || s[j+1] == '\\') {
					j++
				}
				b.WriteByte(s[j])
			}
			if j >= len(s) {
				return nil, fmt.Errorf("unterminated quoted identifier at byte %d", i)
			}
			out = append(out, dotToken{id: true, text: b.String()})
			i = j + 1
		default:
			j := i
			for j < len(s) && bareIDByte(s, j) {
				j++
			}
			if j == i {
				return nil, fmt.Errorf("unexpected byte %q at %d", c, i)
			}
			out = append(out, dotToken{id: true, text: s[i:j]})
			i = j
		}
	}
	return out, nil
}

// parseDOT parses the writer's DOT subset and returns the canonical form of
// the graph it describes.
func parseDOT(s string) ([]string, error) {
	toks, err := lexDOT(s)
	if err != nil {
		return nil, err
	}
	p := 0
	next := func() (dotToken, bool) {
		if p >= len(toks) {
			return dotToken{}, false
		}
		p++
		return toks[p-1], true
	}
	expect := func(text string) error {
		tk, ok := next()
		if !ok || tk.id || tk.text != text {
			return fmt.Errorf("token %d: got %+v, want %q", p, tk, text)
		}
		return nil
	}
	if tk, ok := next(); !ok || !tk.id || tk.text != "digraph" {
		return nil, fmt.Errorf("does not start with digraph: %+v", tk)
	}
	if tk, ok := next(); !ok || !tk.id {
		return nil, fmt.Errorf("digraph has no name: %+v", tk)
	}
	if err := expect("{"); err != nil {
		return nil, err
	}
	a := adjlist.New[string, int64](adjlist.Config{})
	for {
		tk, ok := next()
		if !ok {
			return nil, fmt.Errorf("missing closing brace")
		}
		if !tk.id && tk.text == "}" {
			break
		}
		if !tk.id {
			return nil, fmt.Errorf("token %d: statement starts with %q", p, tk.text)
		}
		src := tk.text
		tk, ok = next()
		switch {
		case ok && !tk.id && tk.text == ";":
			if err := a.AddNode(src); err != nil {
				return nil, err
			}
			continue
		case ok && !tk.id && tk.text == "->":
		default:
			return nil, fmt.Errorf("token %d: after %q got %+v, want ; or ->", p, src, tk)
		}
		dst, ok := next()
		if !ok || !dst.id {
			return nil, fmt.Errorf("token %d: edge from %q has no target", p, src)
		}
		var w int64
		tk, ok = next()
		if ok && !tk.id && tk.text == "[" {
			key, _ := next()
			if !key.id || key.text != "label" {
				return nil, fmt.Errorf("token %d: attribute %+v, want label", p, key)
			}
			if err := expect("="); err != nil {
				return nil, err
			}
			val, _ := next()
			if w, err = strconv.ParseInt(val.text, 10, 64); err != nil || !val.id {
				return nil, fmt.Errorf("token %d: label %+v is not an integer weight", p, val)
			}
			if err := expect("]"); err != nil {
				return nil, err
			}
			tk, ok = next()
		}
		if !ok || tk.id || tk.text != ";" {
			return nil, fmt.Errorf("token %d: edge %q -> %q not ended by ;", p, src, dst.text)
		}
		if err := a.AddEdge(src, dst.text, w); err != nil {
			return nil, err
		}
	}
	if p != len(toks) {
		return nil, fmt.Errorf("%d tokens after the closing brace", len(toks)-p)
	}
	return ioconf.CanonAdjList(a), nil
}

// bareIDByte reports whether s[j] continues a bare identifier: a letter, a
// digit, '_', '.', a non-ASCII byte, or a '-' that does not start "->".
func bareIDByte(s string, j int) bool {
	c := s[j]
	switch {
	case c >= 0x80, c == '_', c == '.':
		return true
	case c == '-':
		return j+1 >= len(s) || s[j+1] != '>'
	}
	return ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}
