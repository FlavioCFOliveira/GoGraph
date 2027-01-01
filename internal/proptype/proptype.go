// Package proptype parses, normalises and evaluates the type expressions of a
// property-type constraint (rmp #2202):
//
//	CREATE CONSTRAINT … FOR (n:L) REQUIRE n.p IS :: <TYPE>
//
// # What it owns
//
// It owns the type language only: the grammar of <TYPE>, its canonical text
// (the form persisted in the WAL and in constraints.bin and shown by SHOW
// CONSTRAINTS), and the question "does this stored property value conform?".
// It does not own the constraint registry, its enforcement point, or its
// persistence; those live in cypher/exec, cypher and store.
//
// # The language (Neo4j Cypher Manual 5, constraints/syntax and values-and-types)
//
// A type is one of the property types BOOLEAN, STRING, INTEGER, FLOAT, DATE,
// LOCAL TIME, ZONED TIME, LOCAL DATETIME, ZONED DATETIME, DURATION and POINT; a
// list LIST<T NOT NULL> of one of them; or a closed union T1 | T2 | … of those.
// The synonyms of the Neo4j type table are accepted (BOOL, INT, SIGNED INTEGER,
// VARCHAR, TIME/TIMESTAMP WITH[OUT] TIME ZONE or TIMEZONE, ARRAY<T>, T LIST,
// T ARRAY, ANY<T1 | T2>) and normalised to the default names. A union is
// normalised to its distinct members in [order]. ANY, NOTHING, NULL, MAP,
// NODE, RELATIONSHIP, PATH, a NOT NULL outer type, a list whose element type
// is not NOT NULL, and nested lists are rejected: a property type constraint
// cannot express them.
//
// openCypher defines the `term :: TYPE` annotation and the type names
// (CIP2015-09-16, opencypher/openCypher 677cbafa) but no constraint syntax.
//
// # Concurrency
//
// A [Type] is an immutable value once returned and is safe for concurrent use.
package proptype

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

// ErrInvalidType is wrapped by every [Parse] error.
var ErrInvalidType = errors.New("proptype: invalid property type")

// base enumerates the scalar property types in canonical order.
type base uint8

const (
	tBoolean base = iota
	tString
	tInteger
	tFloat
	tDate
	tLocalTime
	tZonedTime
	tLocalDateTime
	tZonedDateTime
	tDuration
	tPoint
	numBase
)

// order is the canonical name of each scalar, indexed by base.
var order = [numBase]string{
	"BOOLEAN", "STRING", "INTEGER", "FLOAT", "DATE", "LOCAL TIME", "ZONED TIME",
	"LOCAL DATETIME", "ZONED DATETIME", "DURATION", "POINT",
}

// member is one union member: a scalar or a list of a scalar.
type member struct {
	b    base
	list bool
}

// Type is a parsed, normalised property type: a non-empty set of members.
// scalars and lists are bit sets over base, so a Type is comparable and its
// canonical text is a pure function of the two words.
type Type struct {
	scalars uint16
	lists   uint16
}

// String returns the canonical text of t, e.g. "INTEGER | LIST<STRING NOT NULL>".
func (t Type) String() string {
	var parts []string
	for b := base(0); b < numBase; b++ {
		if t.scalars&(1<<b) != 0 {
			parts = append(parts, order[b])
		}
	}
	for b := base(0); b < numBase; b++ {
		if t.lists&(1<<b) != 0 {
			parts = append(parts, "LIST<"+order[b]+" NOT NULL>")
		}
	}
	return strings.Join(parts, " | ")
}

// IsZero reports whether t is the zero Type, which no successful [Parse]
// returns.
func (t Type) IsZero() bool { return t.scalars == 0 && t.lists == 0 }

// Accepts reports whether the stored value v conforms to t. The absent value
// (the zero value.PropertyValue) always conforms: a type constraint does not
// require existence. A list conforms to LIST<T NOT NULL> when every element
// is a T; the empty list conforms to every list type. value.PropTime and
// value.PropBytes, which have no Cypher type (Cypher reads them as null), never
// conform.
func (t Type) Accepts(v value.PropertyValue) bool {
	if v.Kind() == 0 {
		return true
	}
	if v.Kind() == value.PropList {
		elems, _ := v.List()
		if len(elems) == 0 {
			return t.lists != 0
		}
		var want uint16
		for i := range elems {
			b, ok := scalarOf(elems[i])
			if !ok {
				return false
			}
			want |= 1 << b
		}
		// Every element must share ONE element type that t accepts.
		return want&(want-1) == 0 && t.lists&want != 0
	}
	b, ok := scalarOf(v)
	return ok && t.scalars&(1<<b) != 0
}

// ValueTypeName returns the canonical Cypher type name of a stored value, for
// a violation message. Lists report LIST<T NOT NULL> when homogeneous and
// "LIST<ANY>" otherwise.
func ValueTypeName(v value.PropertyValue) string {
	if v.Kind() == value.PropList {
		elems, _ := v.List()
		if len(elems) == 0 {
			return "LIST<NOTHING>"
		}
		first, ok := scalarOf(elems[0])
		for i := 1; ok && i < len(elems); i++ {
			if b, ok2 := scalarOf(elems[i]); !ok2 || b != first {
				ok = false
			}
		}
		if !ok {
			return "LIST<ANY>"
		}
		return "LIST<" + order[first] + " NOT NULL>"
	}
	if b, ok := scalarOf(v); ok {
		return order[b]
	}
	return "ANY"
}

// scalarOf maps a non-list stored value to its scalar Cypher type.
func scalarOf(v value.PropertyValue) (base, bool) {
	switch v.Kind() {
	case value.PropBool:
		return tBoolean, true
	case value.PropString:
		return tString, true
	case value.PropInt64:
		return tInteger, true
	case value.PropFloat64:
		return tFloat, true
	case value.PropPoint:
		return tPoint, true
	case value.PropTemporal:
		tv, _ := v.Temporal()
		switch tv.Kind {
		case value.TemporalDate:
			return tDate, true
		case value.TemporalLocalTime:
			return tLocalTime, true
		case value.TemporalTime:
			return tZonedTime, true
		case value.TemporalLocalDateTime:
			return tLocalDateTime, true
		case value.TemporalDateTime:
			return tZonedDateTime, true
		case value.TemporalDuration:
			return tDuration, true
		}
	}
	return 0, false
}

// Parse parses a type expression. The input is case-insensitive and
// whitespace-insensitive between words.
func Parse(s string) (Type, error) {
	toks, err := lex(s)
	if err != nil {
		return Type{}, err
	}
	p := &parser{toks: toks}
	t, err := p.union()
	if err != nil {
		return Type{}, err
	}
	if p.pos != len(p.toks) {
		return Type{}, fmt.Errorf("%w: unexpected %q", ErrInvalidType, p.toks[p.pos])
	}
	return t, nil
}

// MustParse is [Parse] that panics on error. It is for compile-time constants
// in tests.
func MustParse(s string) Type {
	t, err := Parse(s)
	if err != nil {
		panic(err)
	}
	return t
}

// lex splits s into upper-cased words and the punctuation '<', '>', '|'.
func lex(s string) ([]string, error) {
	var toks []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			toks = append(toks, strings.ToUpper(cur.String()))
			cur.Reset()
		}
	}
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
			flush()
		case r == '<' || r == '>' || r == '|':
			flush()
			toks = append(toks, string(r))
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_':
			cur.WriteRune(r)
		default:
			return nil, fmt.Errorf("%w: unexpected character %q", ErrInvalidType, r)
		}
	}
	flush()
	if len(toks) == 0 {
		return nil, fmt.Errorf("%w: empty type", ErrInvalidType)
	}
	return toks, nil
}

type parser struct {
	toks []string
	pos  int
}

func (p *parser) peek(i int) string {
	if p.pos+i < len(p.toks) {
		return p.toks[p.pos+i]
	}
	return ""
}

func (p *parser) eat(words ...string) bool {
	for i, w := range words {
		if p.peek(i) != w {
			return false
		}
	}
	p.pos += len(words)
	return true
}

// union := ANY '<' members '>' | members
func (p *parser) union() (Type, error) {
	if p.peek(0) == "ANY" && p.peek(1) == "<" {
		p.pos += 2
		t, err := p.members()
		if err != nil {
			return Type{}, err
		}
		if !p.eat(">") {
			return Type{}, fmt.Errorf("%w: expected '>' closing ANY<…>", ErrInvalidType)
		}
		return t, nil
	}
	return p.members()
}

// members := member ('|' member)*
func (p *parser) members() (Type, error) {
	var t Type
	for {
		m, err := p.member()
		if err != nil {
			return Type{}, err
		}
		if m.list {
			t.lists |= 1 << m.b
		} else {
			t.scalars |= 1 << m.b
		}
		if !p.eat("|") {
			return t, nil
		}
	}
}

// member := (LIST|ARRAY) '<' scalar NOT NULL '>' | scalar [(LIST|ARRAY)]
func (p *parser) member() (member, error) {
	if (p.peek(0) == "LIST" || p.peek(0) == "ARRAY") && p.peek(1) == "<" {
		p.pos += 2
		b, err := p.scalar()
		if err != nil {
			return member{}, err
		}
		if !p.eat("NOT", "NULL") {
			return member{}, fmt.Errorf("%w: a list element type must be NOT NULL, e.g. LIST<%s NOT NULL>", ErrInvalidType, order[b])
		}
		if !p.eat(">") {
			return member{}, fmt.Errorf("%w: expected '>' closing LIST<…>", ErrInvalidType)
		}
		return member{b: b, list: true}, nil
	}
	b, err := p.scalar()
	if err != nil {
		return member{}, err
	}
	if p.eat("LIST") || p.eat("ARRAY") {
		// "T LIST" / "T ARRAY" postfix synonyms: the element type must still be
		// NOT NULL, which the postfix form cannot spell, so Neo4j's own rule
		// rejects it for a property type constraint unless written "T NOT NULL
		// LIST"; that form is handled below.
		return member{}, fmt.Errorf("%w: a list element type must be NOT NULL, e.g. LIST<%s NOT NULL>", ErrInvalidType, order[b])
	}
	if p.peek(0) == "NOT" && p.peek(1) == "NULL" && (p.peek(2) == "LIST" || p.peek(2) == "ARRAY") {
		p.pos += 3
		return member{b: b, list: true}, nil
	}
	if p.peek(0) == "NOT" && p.peek(1) == "NULL" {
		return member{}, fmt.Errorf("%w: a property type constraint cannot be NOT NULL; declare IS NOT NULL separately", ErrInvalidType)
	}
	return member{b: b}, nil
}

// scalar reads one scalar type name, synonyms included.
func (p *parser) scalar() (base, error) {
	switch {
	case p.eat("BOOLEAN"), p.eat("BOOL"):
		return tBoolean, nil
	case p.eat("STRING"), p.eat("VARCHAR"):
		return tString, nil
	case p.eat("SIGNED", "INTEGER"), p.eat("INTEGER"), p.eat("INT"):
		return tInteger, nil
	case p.eat("FLOAT"):
		return tFloat, nil
	case p.eat("DATE"):
		return tDate, nil
	case p.eat("DURATION"):
		return tDuration, nil
	case p.eat("POINT"):
		return tPoint, nil
	case p.eat("LOCAL", "TIME"):
		return tLocalTime, nil
	case p.eat("ZONED", "TIME"):
		return tZonedTime, nil
	case p.eat("LOCAL", "DATETIME"):
		return tLocalDateTime, nil
	case p.eat("ZONED", "DATETIME"):
		return tZonedDateTime, nil
	case p.peek(0) == "TIME" || p.peek(0) == "TIMESTAMP":
		ts := p.peek(0) == "TIMESTAMP"
		p.pos++
		zoned, err := p.zoneSuffix()
		if err != nil {
			return 0, err
		}
		switch {
		case ts && zoned:
			return tZonedDateTime, nil
		case ts:
			return tLocalDateTime, nil
		case zoned:
			return tZonedTime, nil
		default:
			return tLocalTime, nil
		}
	}
	got := p.peek(0)
	if got == "" {
		return 0, fmt.Errorf("%w: expected a type, got end of input", ErrInvalidType)
	}
	return 0, fmt.Errorf("%w: %s is not a property type a constraint can require", ErrInvalidType, got)
}

// zoneSuffix reads WITH|WITHOUT (TIME ZONE | TIMEZONE) and reports WITH.
func (p *parser) zoneSuffix() (bool, error) {
	var with bool
	switch {
	case p.eat("WITH"):
		with = true
	case p.eat("WITHOUT"):
	default:
		return false, fmt.Errorf("%w: expected WITH or WITHOUT TIME ZONE", ErrInvalidType)
	}
	if p.eat("TIME", "ZONE") || p.eat("TIMEZONE") {
		return with, nil
	}
	return false, fmt.Errorf("%w: expected TIME ZONE", ErrInvalidType)
}
