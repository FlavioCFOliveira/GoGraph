package storecheck

import (
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// The memory of out-of-line values (rmp #4064). A version that changes one property names
// the chains of all others again, so a check that reads the chains of every version reads a
// large value once for each. The versions of an entity follow each other in the walks, and
// it is enough to remember the values read last.

const (
	// valueMemoBytes bounds the memory. It is emptied when it is full.
	valueMemoBytes = 4 << 20
	// valueMemoEntry is the size of an entry without its key.
	valueMemoEntry = 128
)

// valueRef is all that the reading of an out-of-line value depends on. The files do not
// change during a check and [checker.readPage] always gives the same image of a page, so
// an equal valueRef is an equal value, also when the chain was freed and used again: a
// check reads what the pages hold now, whichever version names them. The other parts are
// there because a damaged reference can differ in them alone: with another length, owner
// or kind, or where a RETIRED page is an error, the same first page gives another result.
type valueRef struct {
	ref       record.ChainRef
	owner     uint64
	kind      record.Kind
	retiredOK bool
}

// valueKey is what the memory keeps of a value that was read and decoded without an error.
type valueKey struct {
	// part is the index key of the value without the entity id, when keyed.
	part string
	// keyed tells that part was computed, and indexable that the value has one.
	keyed, indexable bool
}

// valueMemo is the memory of one check. The zero value is ready to use.
type valueMemo struct {
	m     map[valueRef]valueKey
	bytes int
}

func (vm *valueMemo) put(r valueRef, k valueKey) {
	if vm.bytes+valueMemoEntry+len(k.part) > valueMemoBytes {
		clear(vm.m)
		vm.bytes = 0
	}
	if vm.m == nil {
		vm.m = map[valueRef]valueKey{}
	}
	if old, ok := vm.m[r]; ok {
		vm.bytes -= valueMemoEntry + len(old.part)
	}
	vm.m[r] = k
	vm.bytes += valueMemoEntry + len(k.part)
}

// propKeyPart decodes the property block of a version of entity owner, as
// [record.DecodeProps] does and with the same errors, and returns the index key of its
// property key without the entity id. ok is false when the version has no such property, or
// one that an index does not hold. cr must not claim: a value in the memory is not read
// again. What else a reading does, marking the pages as referenced, the first one did.
func (c *checker) propKeyPart(block []byte, owner uint64, cr chainReader, key uint32) (part string, ok bool, err error) {
	it := record.NewPropIter(block)
	for it.Next() {
		e := it.Entry()
		k, err := c.valueKey(e, owner, cr, e.Key == key)
		if err != nil {
			return "", false, err
		}
		if e.Key == key {
			part, ok = k.part, k.indexable
		}
	}
	if err := it.Err(); err != nil {
		return "", false, err
	}
	return part, ok, nil
}

// valueKey decodes the value of e and, when keyed is set, computes its key. An error is not
// remembered: it can be one of the disk that passes.
func (c *checker) valueKey(e record.PropEntry, owner uint64, cr chainReader, keyed bool) (valueKey, error) {
	r := valueRef{ref: e.Chain, owner: owner, kind: e.Kind, retiredOK: cr.retiredOK}
	if e.OutOfLine {
		if k, ok := c.s3.values.m[r]; ok && (k.keyed || !keyed) {
			return k, nil
		}
	}
	v, err := e.Value(c.ctx, owner, cr)
	if err != nil {
		return valueKey{}, err
	}
	k := valueKey{keyed: keyed}
	if keyed {
		if b, _, err := index.AppendEntryKey(nil, v, 0); err == nil {
			k.part, k.indexable = string(b[:len(b)-entryIDBytes]), true
		}
	}
	if e.OutOfLine {
		c.s3.values.put(r, k)
	}
	return k, nil
}
