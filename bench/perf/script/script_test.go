package script

import (
	"bytes"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"
	"pgregory.net/rapid"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// stripPos returns a deep copy of s with every position zeroed, so trees from
// different sources compare by structure alone.
func stripPos(s *Script) *Script {
	out := &Script{Name: s.Name}
	for _, p := range s.Props {
		p.Pos = Pos{}
		if p.Sweep != nil {
			sw := *p.Sweep
			sw.Values = append([]string(nil), sw.Values...)
			p.Sweep = &sw
		}
		out.Props = append(out.Props, p)
	}
	out.Body = stripNodes(s.Body)
	return out
}

func stripNodes(ns []Node) []Node {
	var out []Node
	for _, n := range ns {
		switch n := n.(type) {
		case *Task:
			c := *n
			c.Pos = Pos{}
			c.Params = nil
			for _, p := range n.Params {
				p.Pos = Pos{}
				c.Params = append(c.Params, p)
			}
			out = append(out, &c)
		case *Sequence:
			c := *n
			c.Pos = Pos{}
			if n.Repeat.Rate != nil {
				r := *n.Repeat.Rate
				c.Repeat.Rate = &r
			}
			c.Children = stripNodes(n.Children)
			out = append(out, &c)
		}
	}
	return out
}

func mustParse(t testing.TB, src string) *Script {
	t.Helper()
	s, err := Parse("t.bench", strings.NewReader(src))
	if err != nil {
		t.Fatalf("Parse(%q): %v", src, err)
	}
	return s
}

func task(name string, params ...Param) *Task { return &Task{Name: name, Params: params} }
func param(k string, kind LiteralKind, text string) Param {
	return Param{Key: k, Value: Literal{Kind: kind, Text: text}}
}
func seq(label string, children ...Node) *Sequence {
	return &Sequence{Label: label, Children: children}
}

func TestParseConstructs(t *testing.T) {
	t.Parallel()
	withRepeat := func(s *Sequence, r Repeat) *Sequence { s.Repeat = r; return s }
	cases := []struct {
		name  string
		src   string
		props []Prop
		body  []Node
	}{
		{name: "no header", src: "T", body: []Node{task("T")}},
		{
			name:  "plain properties, colon stays plain",
			src:   "a = 1\nb.c-d = x:y\nurl = http://h:1/p\n---\nT",
			props: []Prop{{Key: "a", Value: "1"}, {Key: "b.c-d", Value: "x:y"}, {Key: "url", Value: "http://h:1/p"}},
			body:  []Node{task("T")},
		},
		{
			name:  "sweep",
			src:   "m = sweep(mrg: 10, 100 ,1000)\n---\nT",
			props: []Prop{{Key: "m", Sweep: &Sweep{Column: "mrg", Values: []string{"10", "100", "1000"}}}},
			body:  []Node{task("T")},
		},
		{
			name:  "header comments and hash inside a value",
			src:   "# head\n\n  k = a#b  \r\n---\nT",
			props: []Prop{{Key: "k", Value: "a#b"}},
			body:  []Node{task("T")},
		},
		{
			name:  "equals in the body never moves the header",
			src:   "k = v\n---\nT(s: \"a=b\")\n",
			props: []Prop{{Key: "k", Value: "v"}},
			body:  []Node{task("T", param("s", LitString, `"a=b"`))},
		},
		{
			name: "typed parameters kept as written",
			src:  `T(i: 42, n: -3, f: 0.50, e: 1e-3, d: 250ms, s: "a b", b: true)`,
			body: []Node{task("T",
				param("i", LitInt, "42"), param("n", LitInt, "-3"), param("f", LitFloat, "0.50"),
				param("e", LitFloat, "1e-3"), param("d", LitDuration, "250ms"),
				param("s", LitString, `"a b"`), param("b", LitBool, "true"))},
		},
		{name: "empty parentheses", src: "T()", body: []Node{task("T")}},
		{name: "labelled serial", src: `{ "L" A B }`, body: []Node{seq("L", task("A"), task("B"))}},
		{name: "parallel", src: "[ A ]", body: []Node{&Sequence{Parallel: true, Children: []Node{task("A")}}}},
		{
			name: "no child records",
			src:  "{ A > : 3",
			body: []Node{&Sequence{NoChildRecords: true, Repeat: Repeat{Kind: RepeatTimes, Times: 3}, Children: []Node{task("A")}}},
		},
		{name: "times", src: "{ A } : 5", body: []Node{withRepeat(seq("", task("A")), Repeat{Kind: RepeatTimes, Times: 5})}},
		{name: "exhaust", src: "{ A } : *", body: []Node{withRepeat(seq("", task("A")), Repeat{Kind: RepeatExhaust})}},
		{
			name: "duration",
			src:  "{ A } : 5s",
			body: []Node{withRepeat(seq("", task("A")), Repeat{Kind: RepeatFor, For: Literal{Kind: LitDuration, Text: "5s"}})},
		},
		{name: "property count", src: "{ A } : ${n.q}", body: []Node{withRepeat(seq("", task("A")), Repeat{Kind: RepeatProp, Prop: "n.q"})}},
		{
			name: "rate per second",
			src:  "{ A } : 10 : 5/s",
			body: []Node{withRepeat(seq("", task("A")), Repeat{Kind: RepeatTimes, Times: 10, Rate: &Rate{Value: Literal{Kind: LitInt, Text: "5"}}})},
		},
		{
			name: "rate without unit is per second",
			src:  "{ A } : * : 5",
			body: []Node{withRepeat(seq("", task("A")), Repeat{Kind: RepeatExhaust, Rate: &Rate{Value: Literal{Kind: LitInt, Text: "5"}}})},
		},
		{
			name: "rate per minute",
			src:  "{ A } : 10 : 2.5/min",
			body: []Node{withRepeat(seq("", task("A")), Repeat{Kind: RepeatTimes, Times: 10, Rate: &Rate{Value: Literal{Kind: LitFloat, Text: "2.5"}, PerMinute: true}})},
		},
		{name: "disable task", src: "-A", body: []Node{&Task{Name: "A", Disabled: true}}},
		{name: "disable sequence", src: "-{ A }", body: []Node{&Sequence{Disabled: true, Children: []Node{task("A")}}}},
		{name: "background task", src: "A &", body: []Node{&Task{Name: "A", Background: true}}},
		{
			name: "background sequence after repetition",
			src:  "{ A } : 2 &",
			body: []Node{&Sequence{Background: true, Repeat: Repeat{Kind: RepeatTimes, Times: 2}, Children: []Node{task("A")}}},
		},
		{name: "body comments", src: "A # one\n# two\nB", body: []Node{task("A"), task("B")}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got := stripPos(mustParse(t, c.src))
			want := &Script{Name: "t.bench", Props: c.props, Body: c.body}
			if !reflect.DeepEqual(got, want) {
				var g, w bytes.Buffer
				_ = Print(&g, got)  // diagnostic output only
				_ = Print(&w, want) // diagnostic output only
				t.Fatalf("AST mismatch\n got:\n%s\nwant:\n%s\n got %#v", g.String(), w.String(), got)
			}
		})
	}
}

func TestParsePositions(t *testing.T) {
	t.Parallel()
	s := mustParse(t, "k = v\n---\n{ \"L\"\n  A(x: 1) B\n} : 2\n")
	if s.Props[0].Pos != (Pos{1, 1}) {
		t.Errorf("prop pos %v", s.Props[0].Pos)
	}
	sq, ok := s.Body[0].(*Sequence)
	if !ok || sq.Pos != (Pos{3, 1}) {
		t.Fatalf("sequence pos %v", s.Body[0].Position())
	}
	_, err := Parse("t.bench", strings.NewReader("k = v\n---\n{ \"L\"\n  é(x: 1) B\n} : 2\n"))
	if err == nil {
		t.Fatal("non-ASCII task name must be rejected")
	}
	if got := err.Error(); got != "t.bench:4:3: unexpected character 'é'" {
		t.Fatalf("error %q", got)
	}
	s = mustParse(t, "{ \"é\"\n  A(x: 1) B\n}")
	sq, _ = s.Body[0].(*Sequence)
	b, _ := sq.Children[1].(*Task)
	if b.Pos != (Pos{2, 11}) || sq.Children[0].(*Task).Params[0].Pos != (Pos{2, 5}) {
		t.Fatalf("child positions %v %v", b.Pos, sq.Children[0].(*Task).Params[0].Pos)
	}
}

func TestParseErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, src string
		line, col int
	}{
		{"header line without equals", "abc\n---\nT", 1, 1},
		{"invalid property name", "9a = 1\n---\n", 1, 1},
		{"duplicate property", "a = 1\na = 2\n---\n", 2, 1},
		{"empty value", "a =\n---\n", 1, 4},
		{"unterminated sweep", "a = sweep(x: 1\n---\n", 1, 5},
		{"empty sweep value", "a = sweep(x: 1,,2)\n---\n", 1, 5},
		{"sweep without column", "a = sweep(1, 2)\n---\n", 1, 5},
		{"equals in a body without header", "T\nk = v", 2, 3},
		{"unexpected character", "T @", 1, 3},
		{"doubled dash", "- -A", 1, 3},
		{"dangling dash", "A -", 1, 3},
		{"line of dashes before a task", "---\n- -\nA", 2, 3},
		{"repetition after a task", "A : 3", 1, 3},
		{"unclosed sequence", "{ A", 1, 1},
		{"mismatched closer", "{ A ]", 1, 5},
		{"stray closer", "A }", 1, 3},
		{"background inside parallel", "[ A & ]", 1, 5},
		{"empty label", `{ "" A }`, 1, 3},
		{"label out of place", `{ A "L" }`, 1, 5},
		{"unterminated string", `T(s: "ab`, 1, 6},
		{"parameter without colon", "T(s)", 1, 4},
		{"positional parameter", "T(1)", 1, 3},
		{"duplicate parameter", "T(a: 1, a: 2)", 1, 9},
		{"missing comma", "T(a: 1 b: 2)", 1, 8},
		{"unquoted value", "T(a: x)", 1, 6},
		{"malformed number", "T(a: 3x)", 1, 6},
		{"integer out of range", "T(a: 99999999999999999999)", 1, 6},
		{"negative duration", "T(a: -5s)", 1, 7},
		{"detached minus", "T(a: - 5)", 1, 6},
		{"float repetition", "{ A } : 1.5", 1, 9},
		{"missing repetition", "{ A } :", 1, 8},
		{"bad rate unit", "{ A } : 5 : 3/h", 1, 15},
		{"zero rate", "{ A } : 5 : 0", 1, 13},
		{"duration rate", "{ A } : 5 : 3s", 1, 13},
		{"empty property reference", "{ A } : ${}", 1, 9},
		{"dollar without brace", "{ A } : $n", 1, 9},
		{"nesting too deep", strings.Repeat("{", MaxDepth+1), 1, MaxDepth + 1},
		{"invalid UTF-8", "A\xff", 1, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse("e.bench", strings.NewReader(c.src))
			var se *Error
			if !errors.As(err, &se) || !errors.Is(err, ErrSyntax) {
				t.Fatalf("Parse(%q) = %v, want *Error wrapping ErrSyntax", c.src, err)
			}
			if se.Name != "e.bench" || se.Line != c.line || se.Col != c.col {
				t.Fatalf("Parse(%q) error at %s:%d:%d (%s), want e.bench:%d:%d", c.src, se.Name, se.Line, se.Col, se.Msg, c.line, c.col)
			}
			prefix := "e.bench:" + strconv.Itoa(c.line) + ":" + strconv.Itoa(c.col) + ": "
			if !strings.HasPrefix(err.Error(), prefix) {
				t.Fatalf("error text %q lacks prefix %q", err.Error(), prefix)
			}
		})
	}
}

func TestParseTooLarge(t *testing.T) {
	t.Parallel()
	_, err := Parse("big", strings.NewReader(strings.Repeat("A\n", MaxSize/2+1)))
	if !errors.Is(err, ErrSyntax) {
		t.Fatalf("oversized script: %v", err)
	}
}

func TestPrintCanonical(t *testing.T) {
	t.Parallel()
	src := "b=2\n a = sweep( c :1,2 )\n---\n{\"R\" -T(x:1,s:\"q\") [P]:3 {Q>:*:5 }:${n} &\n"
	want := "b = 2\na = sweep(c: 1, 2)\n---\n{ \"R\"\n  -T(x: 1, s: \"q\")\n  [\n    P\n  ] : 3\n  {\n    Q\n  > : * : 5/s\n} : ${n} &\n"
	var buf bytes.Buffer
	if err := Print(&buf, mustParse(t, src)); err != nil {
		t.Fatal(err)
	}
	if buf.String() != want {
		t.Fatalf("canonical form\n got:\n%s\nwant:\n%s", buf.String(), want)
	}
}

func TestPrintRejectsInvalidTrees(t *testing.T) {
	t.Parallel()
	bad := []*Script{
		nil,
		{Body: []Node{task("1x")}},
		{Body: []Node{&Sequence{Label: "", Parallel: true, Children: []Node{&Task{Name: "A", Background: true}}}}},
		{Body: []Node{task("T", param("a", LitInt, "1.5"))}},
		{Body: []Node{task("T", param("a", LitString, "unquoted"))}},
		{Props: []Prop{{Key: "a", Value: " padded"}}},
		{Props: []Prop{{Key: "a", Sweep: &Sweep{Column: "c", Values: []string{"x,y"}}}}},
		{Body: []Node{&Sequence{Repeat: Repeat{Kind: RepeatTimes, Times: 1, Rate: &Rate{Value: Literal{Kind: LitInt, Text: "0"}}}}}},
	}
	for i, s := range bad {
		var buf bytes.Buffer
		if err := Print(&buf, s); err == nil {
			t.Errorf("case %d: Print accepted an unprintable tree:\n%s", i, buf.String())
		} else if buf.Len() != 0 {
			t.Errorf("case %d: Print wrote output before failing", i)
		}
	}
}

// ---- generators for the round-trip property ----

func genLiteral(t *rapid.T) Literal {
	switch rapid.IntRange(0, 4).Draw(t, "kind") {
	case 0:
		return Literal{Kind: LitInt, Text: strconv.FormatInt(rapid.Int64().Draw(t, "i"), 10)}
	case 1:
		text := rapid.StringMatching(`-?[0-9]{1,4}(\.[0-9]{1,4}([eE][+-]?[0-9]{1,2})?|[eE][+-]?[0-9]{1,2})`).Draw(t, "f")
		return Literal{Kind: LitFloat, Text: text}
	case 2:
		d := time.Duration(rapid.Int64Range(0, int64(100*time.Hour)).Draw(t, "d"))
		return Literal{Kind: LitDuration, Text: d.String()}
	case 3:
		return Literal{Kind: LitString, Text: strconv.Quote(rapid.String().Draw(t, "s"))}
	default:
		return Literal{Kind: LitBool, Text: strconv.FormatBool(rapid.Bool().Draw(t, "b"))}
	}
}

var (
	genIdent = rapid.StringMatching(`[A-Za-z_][A-Za-z0-9_]{0,6}`)
	genKey   = rapid.StringMatching(`[a-z_][a-z0-9_.\-]{0,6}`)
	genValue = rapid.StringMatching(`[a-zA-Z0-9:/._#=]([a-zA-Z0-9:/._#= ]{0,6}[a-zA-Z0-9:/._#=])?`)
	genSweep = rapid.StringMatching(`[a-z0-9:.]{1,5}`)
)

func genRepeat(t *rapid.T) Repeat {
	var r Repeat
	switch rapid.IntRange(0, 4).Draw(t, "rep") {
	case 0:
		return r
	case 1:
		r.Kind, r.Times = RepeatTimes, rapid.Int64Range(0, 1<<40).Draw(t, "times")
	case 2:
		r.Kind = RepeatExhaust
	case 3:
		r.Kind = RepeatFor
		r.For = Literal{Kind: LitDuration, Text: time.Duration(rapid.Int64Range(1, int64(time.Hour)).Draw(t, "for")).String()}
	default:
		r.Kind, r.Prop = RepeatProp, genKey.Draw(t, "prop")
	}
	if rapid.Bool().Draw(t, "rated") {
		v := Literal{Kind: LitInt, Text: strconv.Itoa(rapid.IntRange(1, 10000).Draw(t, "rate"))}
		if rapid.Bool().Draw(t, "frate") {
			v = Literal{Kind: LitFloat, Text: rapid.StringMatching(`[1-9][0-9]{0,2}\.[0-9]{1,3}`).Draw(t, "rf")}
		}
		r.Rate = &Rate{Value: v, PerMinute: rapid.Bool().Draw(t, "min")}
	}
	return r
}

func genNodes(t *rapid.T, depth int, parallel bool) []Node {
	n := rapid.IntRange(0, 3).Draw(t, "n")
	var out []Node
	for range n {
		bg := !parallel && rapid.Bool().Draw(t, "bg")
		dis := rapid.Bool().Draw(t, "dis")
		if depth < 4 && rapid.IntRange(0, 2).Draw(t, "isSeq") == 0 {
			s := &Sequence{
				Parallel:       rapid.Bool().Draw(t, "par"),
				NoChildRecords: rapid.Bool().Draw(t, "nochild"),
				Repeat:         genRepeat(t),
				Disabled:       dis,
				Background:     bg,
			}
			if rapid.Bool().Draw(t, "labelled") {
				s.Label = rapid.StringN(1, 8, -1).Draw(t, "label")
			}
			s.Children = genNodes(t, depth+1, s.Parallel)
			out = append(out, s)
			continue
		}
		tk := &Task{Name: genIdent.Draw(t, "task"), Disabled: dis, Background: bg}
		seen := map[string]bool{}
		for range rapid.IntRange(0, 3).Draw(t, "np") {
			k := genIdent.Draw(t, "pk")
			if seen[k] {
				continue
			}
			seen[k] = true
			tk.Params = append(tk.Params, Param{Key: k, Value: genLiteral(t)})
		}
		out = append(out, tk)
	}
	return out
}

func genScript(t *rapid.T) *Script {
	s := &Script{Name: "gen.bench"}
	seen := map[string]bool{}
	for range rapid.IntRange(0, 4).Draw(t, "nprops") {
		k := genKey.Draw(t, "key")
		if seen[k] {
			continue
		}
		seen[k] = true
		p := Prop{Key: k}
		if rapid.Bool().Draw(t, "sweep") {
			p.Sweep = &Sweep{Column: genKey.Draw(t, "col"), Values: rapid.SliceOfN(genSweep, 1, 4).Draw(t, "vals")}
		} else {
			p.Value = genValue.Draw(t, "value")
		}
		s.Props = append(s.Props, p)
	}
	s.Body = genNodes(t, 0, false)
	return s
}

func TestRoundTrip(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		s := genScript(t)
		var buf bytes.Buffer
		if err := Print(&buf, s); err != nil {
			t.Fatalf("Print: %v", err)
		}
		got, err := Parse(s.Name, bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatalf("Parse(Print(s)): %v\n%s", err, buf.String())
		}
		if !reflect.DeepEqual(stripPos(got), stripPos(s)) {
			t.Fatalf("Parse(Print(s)) != s\n%s", buf.String())
		}
	})
}

func FuzzParse(f *testing.F) {
	for _, seed := range []string{
		"", "T", "a = 1\n---\nT", "m = sweep(c: 1, 2)\n---\n{ \"R\" -A(x: 1, d: 5ms) [ B ] : 4 { C > : * : 3/min D & } : ${n}",
		"{ A } : 5s", "T(s: \"\\u00e9\", f: -1.5e3, b: false)", "---\n- -\nA", "{ A ]", strings.Repeat("{", 70),
		"k = sweep(x: 1\n---\n", "A\xff",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, src string) {
		s, err := Parse("fuzz", strings.NewReader(src))
		if err != nil {
			var se *Error
			if !errors.As(err, &se) {
				t.Fatalf("error is not an *Error: %v", err)
			}
			return
		}
		var first bytes.Buffer
		if err := Print(&first, s); err != nil {
			t.Fatalf("Print rejected a parsed script: %v", err)
		}
		again, err := Parse("fuzz", bytes.NewReader(first.Bytes()))
		if err != nil {
			t.Fatalf("canonical form does not parse: %v\n%s", err, first.String())
		}
		if !reflect.DeepEqual(stripPos(again), stripPos(s)) {
			t.Fatalf("canonical form parses to a different tree\n%s", first.String())
		}
		var second bytes.Buffer
		if err := Print(&second, again); err != nil || !bytes.Equal(first.Bytes(), second.Bytes()) {
			t.Fatalf("canonical form is not a fixed point (%v)", err)
		}
	})
}
