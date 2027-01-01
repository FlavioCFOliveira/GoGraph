package cypher

// node_keys.go — the tokens of the properties that a plan reads (rmp #4249,
// docs/design-property-cells.md).
//
// A property read of a kept node used to look for its name among the names of the build, which
// were empty at each execution. The names of a plan now have fixed positions, and their tokens
// stay with the cached plan: a token never changes.
//
// Where a property lies in the block of the node is the business of the cursor that holds it: its
// search goes on from where the last one stopped ([readseam.PropPlace]).

import (
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// The functions of the packages below that have no name in their API.
var (
	findProp  = readseam.Func[func([]byte, *readseam.PropPlace, uint32, *record.PropEntry) (bool, error)](readseam.PropFind)
	propFound = readseam.Func[func(*kernel.PropertyCursor, uint32) (*record.PropEntry, error)](readseam.PropFound)
)

// maxPropKeys is the largest number of names that have a position.
const maxPropKeys = 16

// keyTable gives the properties of a plan their positions. It is immutable: a name or a token
// more makes another table, in which the names before it keep their positions.
type keyTable struct {
	names []string // by position, at most maxPropKeys
	// toks are the tokens of the names, 0 for a name without one.
	toks [maxPropKeys]uint32
	// absent is that a name has no token. The names of a new plan have not been asked for yet.
	absent bool
}

// noKeys is the table without a name.
var noKeys = &keyTable{}

// newKeyTable returns the table of names, whose tokens are toks.
func newKeyTable(names []string, toks [maxPropKeys]uint32) *keyTable {
	return &keyTable{names: names, toks: toks, absent: slices.Contains(toks[:len(names)], 0)}
}

// position returns the position of name, or -1. bound is what [nodeReads.bindKey] returned for
// it: the position is then known, and only checked.
func (t *keyTable) position(name string, bound uint8) int {
	if i := int(bound) - 1; i >= 0 && i < len(t.names) && t.names[i] == name {
		return i
	}
	return slices.Index(t.names, name)
}

// bindKey returns the position, plus one, that the property name has in every table of the
// build, or 0 when the plan does not give it one. A reader that knows its property when it is
// built keeps it. A nil receiver knows none.
func (n *nodeReads) bindKey(name string) uint8 {
	if n == nil || n.uses == nil {
		return 0
	}
	return uint8(slices.Index(n.uses.keys, name) + 1)
}

// keyTable returns the table of the build for reads at s. The caller holds the kept nodes.
//
// A token stays that of its name for the life of the store. That a name has none counts for one
// snapshot: a key made later stands on no node that s sees, for a write of the statement itself
// moves its snapshot. So the names without a token are asked for once at each snapshot.
func (r pagedRead) keyTable(s mvcc.Snapshot) (*keyTable, error) {
	own := &r.reads.own
	if t := own.table; !t.absent || own.watch != nil && own.watch.absentAt == s {
		return t, nil
	}
	return r.resolveKeys(s)
}

// askedAt records that the names without a token were asked for at s.
func (ks *keptNodes) askedAt(s mvcc.Snapshot) {
	if ks.watch == nil {
		ks.watch = &sourceWatch{}
	}
	ks.watch.absentAt = s
}

// resolveKeys asks for the tokens that the table of the build does not have.
func (r pagedRead) resolveKeys(s mvcc.Snapshot) (*keyTable, error) {
	own := &r.reads.own
	t := own.table
	toks, found := t.toks, false
	for i, name := range t.names {
		if toks[i] != 0 {
			continue
		}
		tok, ok, err := r.propKey(name)
		if err != nil {
			return nil, err
		}
		if ok {
			toks[i], found = tok, true
		}
	}
	own.askedAt(s)
	if found {
		r.reads.setTable(newKeyTable(t.names, toks))
	}
	return own.table, nil
}

// setTable makes t the table of the build, and of the plan when the build began with the one
// that the plan still has.
func (n *nodeReads) setTable(t *keyTable) {
	if n.uses != nil {
		n.uses.table.CompareAndSwap(n.own.table, t)
	}
	n.own.table = t
}

// learn gives a position to the property name, which t, the table for reads at s, does not have:
// the plan did not tell of it, or the build knows no plan. It returns -1 when the table is full.
// The plan keeps a name with a token only, or one odd name after the other would be asked for by
// every execution.
func (r pagedRead) learn(t *keyTable, name string, s mvcc.Snapshot) (*keyTable, int, error) {
	at := len(t.names)
	if at == maxPropKeys {
		return t, -1, nil
	}
	tok, ok, err := r.propKey(name)
	if err != nil {
		return nil, -1, err
	}
	toks := t.toks
	toks[at] = tok // 0 when there is none
	more := newKeyTable(append(slices.Clip(t.names), name), toks)
	if ok {
		r.reads.setTable(more)
	} else {
		r.reads.own.table = more
		r.reads.own.askedAt(s)
	}
	return more, at, nil
}

// propKey returns the token of the property name key, or false when no property has had that
// name; the token is then 0.
func (r pagedRead) propKey(key string) (uint32, bool, error) {
	r.countRead(readKeyName)
	tok, ok, err := r.ps.PagedTokens().Lookup(r.ctx, record.TokenPropKey, key)
	if err != nil {
		return 0, false, fmt.Errorf("cypher: resolve property key %q: %w", key, err)
	}
	if !ok {
		tok = 0
	}
	return tok, ok, nil
}

// property returns the entry of property key of the node that pc, the cursor of k, is on, or nil
// when the node does not hold it. The entry lies in pc and is valid until the next call of pc.
// bound is as in [keyTable.position].
func (r pagedRead) property(pc *kernel.PropertyCursor, k *keptNode, key string, bound uint8) (*record.PropEntry, error) {
	var tok uint32
	known := false
	if k != nil && k.held {
		t, err := r.keyTable(k.snap)
		if err != nil {
			return nil, err
		}
		at := t.position(key, bound)
		if at < 0 {
			if t, at, err = r.learn(t, key, k.snap); err != nil {
				return nil, err
			}
		}
		if known = at >= 0; known {
			tok = t.toks[at]
		}
	}
	if !known {
		var err error
		if tok, _, err = r.propKey(key); err != nil {
			return nil, err
		}
	}
	if tok == 0 { // no key has the token 0 (record.FirstTokenID)
		return nil, nil
	}
	return propFound(pc, tok)
}
