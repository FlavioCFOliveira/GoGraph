package readseam

// PropPlace is where a search of a property block stopped ([PropFind]): the entry of the token Key
// begins at the offset Off. The next search of the same block goes on from there when it looks for
// that token or a later one. The zero value is the start of any block. It holds no bytes, and is
// wrong for every other block.
//
// It is NOT safe for concurrent use.
type PropPlace struct{ Off, Key uint32 }
