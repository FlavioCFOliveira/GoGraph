package readseam

// MaxPropCells bounds the properties that one [PropCells] looks for.
const MaxPropCells = 16

// PropCells says where the entries of some properties begin in one property block. The block is
// passed over once, from its start, and only as far as the last property that was asked for
// ([PropWalk]). It holds offsets and no bytes, so it is right for each copy of the block, and for
// no other block.
//
// It is NOT safe for concurrent use.
type PropCells struct {
	// Keys are the tokens of the properties, ascending, at most [MaxPropCells]. Read-only.
	Keys []uint32
	// At holds, for each of the first Done keys, the offset of its entry plus one, 0 for a
	// property that the block does not hold.
	At [MaxPropCells]uint32
	// Off is where the pass goes on, and Prev the token of the entry before it.
	Off, Prev uint32
	Done      uint8
}

// Begin makes c look for keys in a block that nothing was read of.
func (c *PropCells) Begin(keys []uint32) {
	c.Keys, c.Off, c.Prev, c.Done = keys, 0, 0, 0
}

// Looks reports whether c looks for keys, by the identity of the list.
func (c *PropCells) Looks(keys []uint32) bool {
	return len(c.Keys) == len(keys) && (len(keys) == 0 || &c.Keys[0] == &keys[0])
}
