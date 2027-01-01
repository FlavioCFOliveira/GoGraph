package gen

import "github.com/antlr4-go/antlr/v4"

// MaxKeptContexts is the number of contexts a [Contexts] keeps at most, some 128 KiB. A
// parse that needs more makes the others anew.
const MaxKeptContexts = 1024

// Contexts holds the rule contexts of a parse, so that a later one can use them again
// instead of making its own. A parser takes its contexts from the one in its field of
// that name.
//
// The tree of a parse is made of these contexts. [Contexts.Reset] ends the use of the
// tree, and only then may another parser use the same Contexts. After a parse that did
// not end as it should, by an error or a panic, the Contexts is dropped, not reset.
//
// The zero value is empty and ready. A Contexts is not safe for concurrent use: one
// parse has it at a time.
type Contexts struct {
	lists []contextList // by index of the rule; nil for a rule not met yet
	kept  int           // contexts in all lists
}

type contextList interface{ reset() }

// contextsOf holds the contexts of one rule. Those from used on are zero.
type contextsOf[T any] struct {
	kept []*T
	used int
}

func (l *contextsOf[T]) reset() {
	var zero T
	for _, c := range l.kept[:l.used] {
		*c = zero
	}
	l.used = 0
}

// Reset clears the contexts of the last parse. They refer to nothing then: no token, no
// text of the statement, no other context.
func (c *Contexts) Reset() {
	for _, l := range c.lists {
		if l != nil {
			l.reset()
		}
	}
}

// newContext returns a zero context of type T for the rule. The constructors of the
// generated contexts call it: scripts/fix-antlr-gen.py puts it there in place of new.
func newContext[T any](parser antlr.Parser, rule int) *T {
	p, ok := parser.(*CypherParser)
	if !ok || p.Contexts == nil {
		return new(T)
	}
	c := p.Contexts
	for len(c.lists) <= rule {
		c.lists = append(c.lists, nil)
	}
	l, ok := c.lists[rule].(*contextsOf[T])
	if !ok {
		l = new(contextsOf[T])
		c.lists[rule] = l
	}
	if l.used < len(l.kept) {
		l.used++
		return l.kept[l.used-1]
	}
	made := new(T)
	if c.kept < MaxKeptContexts {
		c.kept++
		l.kept = append(l.kept, made)
		l.used++
	}
	return made
}
