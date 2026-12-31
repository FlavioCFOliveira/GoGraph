package exec

// readAhead sizes the batches that a columnar operator pulls from its child. The first batch
// holds the rows that the consumer asked for, and each further one twice as many up to the
// capacity of the buffer. A consumer that takes a few rows at a time, as a streamed result
// does, then waits for little work before its first row and leaves little unused when it
// stops, and one that asks for full batches gets full batches from the start.
//
// The zero value is ready; it belongs to one operator and one goroutine.
type readAhead struct {
	want int // rows the consumer asked for last; 0: as many as fit
	last int // rows of the batch before
}

// scratchCapacity is the capacity of the buffer of an operator whose consumer asks for want
// rows: that of a full batch, or a small one, which grows with the batches, for a consumer that
// begins with a few.
func scratchCapacity(want int) int {
	const few = 32
	if want >= DefaultChunkCapacity/4 {
		return DefaultChunkCapacity
	}
	return max(want, few)
}

// next returns the rows of the next batch, at least one, for a buffer of capacity rows.
func (r *readAhead) next(capacity int) int {
	if r.want <= 0 {
		return capacity
	}
	r.last = max(1, min(max(2*r.last, r.want), capacity))
	return r.last
}
