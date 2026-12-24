package cyphertck_test

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// The values of the expected tables. A table writes a node, a relationship or a path
// by its content, so both sides become a canonical text: labels and keys in order, a
// float by its value, and a temporal value as the string the TCK writes for it.

// entity is a node or relationship of a table: its labels or type, and properties.
type entity struct {
	open   byte // '(' or '['
	labels []string
	props  map[string]any
}

// path is a path of a table: entities and the arrows between them.
type path []any

// canon returns the canonical text of v, a value of parseCell or fromEngine; bags
// makes the order of the elements of a list irrelevant.
func canon(v any, bags bool) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case float64:
		switch {
		case math.IsNaN(x):
			return "NaN"
		case x == 0:
			return "0.0" // the TCK writes the negative zero so (Literals5 [9])
		}
		return "f" + strconv.FormatFloat(x, 'g', -1, 64)
	case string:
		return strconv.Quote(x)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = canon(e, bags)
		}
		if bags {
			slices.Sort(parts)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		parts := make([]string, 0, len(x))
		for _, k := range slices.Sorted(maps.Keys(x)) {
			parts = append(parts, k+": "+canon(x[k], bags))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case entity:
		labels := slices.Sorted(slices.Values(x.labels))
		return string(x.open) + ":" + strings.Join(labels, ":") + canon(x.props, bags)
	case path:
		parts := make([]string, len(x))
		for i, e := range x {
			if s, ok := e.(string); ok {
				parts[i] = s
			} else {
				parts[i] = canon(e, bags)
			}
		}
		return "<" + strings.Join(parts, "") + ">"
	}
	return fmt.Sprint(v) // int64, bool
}

// fromEngine converts a value the engine returned.
func fromEngine(v expr.Value) any {
	if v == nil || expr.IsNull(v) {
		return nil
	}
	switch x := v.(type) {
	case expr.BoolValue:
		return bool(x)
	case expr.IntegerValue:
		return int64(x)
	case expr.FloatValue:
		return float64(x)
	case expr.StringValue:
		return string(x)
	case expr.ListValue:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = fromEngine(e)
		}
		return out
	case expr.MapValue:
		return fromMap(x)
	case expr.NodeValue:
		return entity{'(', x.Labels, fromMap(x.Properties)}
	case expr.RelationshipValue:
		return entity{'[', []string{x.Type}, fromMap(x.Properties)}
	case expr.PathValue:
		var p path
		for i := range x.Nodes {
			if i > 0 {
				arrows := [2]string{"<-", "-"}
				if x.Relationships[i-1].StartID == x.Nodes[i-1].ID {
					arrows = [2]string{"-", "->"}
				}
				p = append(p, arrows[0], fromEngine(x.Relationships[i-1]), arrows[1])
			}
			p = append(p, fromEngine(x.Nodes[i]))
		}
		return p
	}
	return v.String() // a temporal value
}

func fromMap(m expr.MapValue) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = fromEngine(v)
	}
	return out
}

// cellParser reads the notation of the tables.
type cellParser struct {
	s string
	i int
}

// parseCell returns the value a cell of a table writes.
func parseCell(s string) (v any, err error) {
	p := &cellParser{s: s}
	defer func() {
		if r := recover(); r != nil {
			v, err = nil, fmt.Errorf("cell %q: %v at %d", s, r, p.i)
		}
	}()
	v = p.value()
	p.space()
	if p.i != len(p.s) {
		panic("text after the value")
	}
	return v, nil
}

func (p *cellParser) space() {
	for p.i < len(p.s) && p.s[p.i] == ' ' {
		p.i++
	}
}

func (p *cellParser) peek() byte {
	p.space()
	if p.i == len(p.s) {
		return 0
	}
	return p.s[p.i]
}

func (p *cellParser) accept(tok string) bool {
	p.space()
	if strings.HasPrefix(p.s[p.i:], tok) {
		p.i += len(tok)
		return true
	}
	return false
}

func (p *cellParser) expect(tok string) {
	if !p.accept(tok) {
		panic("no " + tok)
	}
}

func (p *cellParser) word(stop string) string {
	p.space()
	n := strings.IndexAny(p.s[p.i:], stop)
	if n < 0 {
		n = len(p.s) - p.i
	}
	w := p.s[p.i : p.i+n]
	p.i += n
	return strings.TrimSpace(w)
}

func (p *cellParser) value() any {
	switch c := p.peek(); {
	case c == '\'':
		return p.str()
	case c == '(' || c == '[' && p.relationship():
		return p.entity()
	case c == '[':
		p.i++
		out := []any{}
		for !p.accept("]") {
			out = append(out, p.value())
			if !p.accept(",") && p.peek() != ']' {
				panic("no ]")
			}
		}
		return out
	case c == '{':
		return p.properties()
	case c == '<':
		return p.path()
	}
	switch w := p.word(",]})"); w {
	case "null":
		return nil
	case "true", "false":
		return w == "true"
	case "NaN":
		return math.NaN()
	default:
		if n, err := strconv.ParseInt(w, 10, 64); err == nil {
			return n
		}
		f, err := strconv.ParseFloat(w, 64)
		if err != nil {
			panic(err)
		}
		return f
	}
}

// relationship reports whether the bracket at p opens [:TYPE], not a list.
func (p *cellParser) relationship() bool {
	return strings.HasPrefix(strings.TrimLeft(p.s[p.i+1:], " "), ":")
}

func (p *cellParser) str() string {
	p.expect("'")
	var b strings.Builder
	for ; p.s[p.i] != '\''; p.i++ {
		if p.s[p.i] == '\\' {
			p.i++
			if e := strings.IndexByte("ntr", p.s[p.i]); e >= 0 {
				b.WriteByte("\n\t\r"[e])
				continue
			}
		}
		b.WriteByte(p.s[p.i])
	}
	p.i++
	return b.String()
}

func (p *cellParser) entity() entity {
	e := entity{open: p.s[p.i], props: map[string]any{}}
	end := map[byte]string{'(': ")", '[': "]"}[e.open]
	p.i++
	for p.accept(":") {
		e.labels = append(e.labels, p.word(" :{)]"))
	}
	if p.peek() == '{' {
		e.props = p.properties()
	}
	p.expect(end)
	return e
}

func (p *cellParser) properties() map[string]any {
	p.expect("{")
	out := map[string]any{}
	for !p.accept("}") {
		k := p.word(":")
		p.expect(":")
		out[strings.Trim(k, "`")] = p.value()
		if !p.accept(",") && p.peek() != '}' {
			panic("no }")
		}
	}
	return out
}

func (p *cellParser) path() path {
	p.expect("<")
	out := path{p.entity()}
	for !p.accept(">") {
		arrows := [2]string{"-", "->"}
		if p.accept("<-") {
			arrows = [2]string{"<-", "-"}
		} else {
			p.expect("-")
		}
		p.space()
		rel := p.entity()
		p.expect(arrows[1])
		p.space()
		out = append(out, arrows[0], rel, arrows[1], p.entity())
	}
	return out
}
