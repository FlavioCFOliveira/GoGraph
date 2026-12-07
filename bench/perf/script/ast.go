// Package script parses and prints the workload scripts (.bench files) of the
// benchmark framework.
//
// Responsibility: the text format only — its grammar, its abstract syntax
// tree, its canonical printed form, and positioned syntax errors. It does not
// know which task types or properties exist; resolving names, parameter types
// and property values against a registry is bench/perf's Bind.
//
// The format follows the Lucene benchmark module's .alg language (Lucene
// 10.6.0, lucene/benchmark/src/java/org/apache/lucene/benchmark/byTask/utils/
// Algorithm.java and Config.java) and fixes the parser defects recorded in
// study §3.2:
//
//   - A line holding only "---" ends the property header, so an "=" in the body
//     can never move the boundary. A file with no such line is all body.
//   - A per-round sweep is written sweep(column: v1, v2, v3); any other value,
//     including one containing ":", is a plain value.
//   - "-" disables counting of the next task or sequence; a dangling or doubled
//     "-" is an error, never a silent count of zero.
//   - Every error carries name:line:col.
//
// Script layout:
//
//	# comment
//	key = value
//	key = sweep(column: v1, v2, v3)
//	---
//	{ "Rounds"
//	  ResetSystem(erase: true)
//	  -Open
//	  { "Load" Add(size: 10, ratio: 0.5, wait: 2ms, mode: "x", sync: true) > : *
//	  [ Search ] : 4
//	  { Search } : 5s
//	  { Search } : 100 : 20/s
//	  { Search } : ${queries}
//	  Monitor &
//	  NewRound
//	} : 3
package script

import (
	"strconv"
	"time"
)

// Pos is a 1-based source position. Col counts runes, not bytes.
//
// Pos is a plain value, safe to copy and read concurrently.
type Pos struct {
	Line int
	Col  int
}

// Position returns p.
func (p Pos) Position() Pos { return p }

// Script is a parsed workload script: a property header and a body of tasks
// and sequences that the engine runs inside an implicit serial root.
//
// A Script is plain data: safe for concurrent reads, not for concurrent
// mutation.
type Script struct {
	// Name is the source name used in error positions; it is not printed.
	Name  string
	Props []Prop
	Body  []Node
}

// Prop is one header line: Key = Value, or Key = sweep(...) when Sweep is set.
//
// A Prop is plain data: safe for concurrent reads, not for concurrent mutation.
type Prop struct {
	Pos
	Key string
	// Value is the plain value, trimmed. Empty when Sweep is set.
	Value string
	// Sweep is the per-round value list, or nil for a plain value.
	Sweep *Sweep
}

// Sweep is a per-round property value: round r uses Values[r % len(Values)],
// and Column names the report column that shows it.
//
// A Sweep is plain data: safe for concurrent reads, not for concurrent
// mutation.
type Sweep struct {
	Column string
	Values []string
}

// Node is a body item: *Task or *Sequence.
//
// Implementations are plain data: safe for concurrent reads, not for
// concurrent mutation.
type Node interface {
	Position() Pos
	node()
}

// Task is a primitive task invocation: Name or Name(key: value, ...).
// It is plain data: safe for concurrent reads, not for concurrent mutation.
type Task struct {
	Pos
	Name   string
	Params []Param
	// Disabled is set by a leading "-": the task's work does not count.
	Disabled bool
	// Background is set by a trailing "&".
	Background bool
}

// Param is one named task parameter. It is plain data: safe for concurrent
// reads, not for concurrent mutation.
type Param struct {
	Pos
	Key   string
	Value Literal
}

// Sequence is a serial { ... } or parallel [ ... ] block. It is plain data:
// safe for concurrent reads, not for concurrent mutation.
type Sequence struct {
	Pos
	// Parallel is true for [ ... ].
	Parallel bool
	// Label is the quoted name after the opener, or "" when absent.
	Label string
	// NoChildRecords is set by the closer ">": children run without records
	// of their own and only the sequence is recorded.
	NoChildRecords bool
	Repeat         Repeat
	// Disabled is set by a leading "-": the sequence's work does not count.
	Disabled bool
	// Background is set by a trailing "&".
	Background bool
	Children   []Node
}

func (*Task) node()     {}
func (*Sequence) node() {}

// RepeatKind says how a sequence repeats its children. It is a plain value,
// safe for concurrent use.
type RepeatKind uint8

// Repetition kinds.
const (
	// RepeatOnce is the absence of a ": ..." suffix.
	RepeatOnce RepeatKind = iota
	// RepeatTimes is ": N".
	RepeatTimes
	// RepeatExhaust is ": *": repeat until an input is exhausted.
	RepeatExhaust
	// RepeatFor is ": 5s": repeat for a duration.
	RepeatFor
	// RepeatProp is ": ${name}": the count comes from an integer property.
	RepeatProp
)

// Repeat is a sequence's repetition suffix.
//
// A Repeat is plain data: safe for concurrent reads, not for concurrent
// mutation.
type Repeat struct {
	Kind RepeatKind
	// Times is the count of RepeatTimes.
	Times int64
	// For is the duration literal of RepeatFor.
	For Literal
	// Prop is the property name of RepeatProp.
	Prop string
	// Rate is the optional ": R/s" or ": R/min" pacing suffix.
	Rate *Rate
}

// Rate is a pacing suffix: Value starts per second, or per minute when
// PerMinute is set. Value is an int or float literal.
//
// A Rate is plain data: safe for concurrent reads, not for concurrent
// mutation.
type Rate struct {
	Value     Literal
	PerMinute bool
}

// LiteralKind is the type of a parameter literal. It is a plain value, safe
// for concurrent use.
type LiteralKind uint8

// Literal kinds.
const (
	// LitInt is a decimal integer, optionally negative: 42, -1.
	LitInt LiteralKind = iota + 1
	// LitFloat is a decimal float with a fraction or exponent: 0.5, 1e-3.
	LitFloat
	// LitDuration is a Go duration: 250ms, 1m30s.
	LitDuration
	// LitString is a double-quoted Go string literal.
	LitString
	// LitBool is true or false.
	LitBool
)

// String returns the kind's name.
func (k LiteralKind) String() string {
	switch k {
	case LitInt:
		return "int"
	case LitFloat:
		return "float"
	case LitDuration:
		return "duration"
	case LitString:
		return "string"
	case LitBool:
		return "bool"
	default:
		return "invalid"
	}
}

// Literal is a typed value kept exactly as written in the source, so a printed
// script shows what its author wrote.
//
// A Literal is a plain value, safe to copy and read concurrently.
type Literal struct {
	Kind LiteralKind
	Text string
}

// Int returns the value of a LitInt.
func (l Literal) Int() (int64, error) { return strconv.ParseInt(l.Text, 10, 64) }

// Float returns the value of a LitFloat or LitInt.
func (l Literal) Float() (float64, error) { return strconv.ParseFloat(l.Text, 64) }

// Duration returns the value of a LitDuration.
func (l Literal) Duration() (time.Duration, error) { return time.ParseDuration(l.Text) }

// Str returns the unquoted value of a LitString.
func (l Literal) Str() (string, error) { return strconv.Unquote(l.Text) }

// Bool returns the value of a LitBool.
func (l Literal) Bool() (bool, error) { return strconv.ParseBool(l.Text) }
