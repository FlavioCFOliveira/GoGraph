package txn

// oplist.go — reuse of the operation buffers of transactions (rmp #4241).
//
// A transaction buffers its operations until Commit, because a rollback touches no page and a
// commit that another writer refused is applied again. Only the growth of the buffer is waste, so
// a [Store] keeps the buffers of transactions that have ended for the next ones.

// maxPooledOps bounds the buffers a store keeps, in operations: about 1.2 MiB for string keys.
const maxPooledOps = 8192

// takeOps gives t an empty buffer of an earlier transaction, or none.
func (t *Tx[N, W]) takeOps() {
	if l, ok := t.store.opLists.Get().(*[]Op[N, W]); ok {
		t.list, t.ops = l, (*l)[:0]
	}
}

// dropOps ends the use of the buffer: it is cleared, so that it holds no value of this
// transaction, and goes back to the store unless it is too large.
func (t *Tx[N, W]) dropOps() {
	clear(t.ops) // what lies behind is zero: a buffer only grows, and was clear when it was taken
	if c := cap(t.ops); c > 0 && c <= maxPooledOps {
		if t.list == nil {
			t.list = new([]Op[N, W])
		}
		*t.list = t.ops[:0]
		t.store.opLists.Put(t.list)
	}
	t.list, t.ops = nil, nil
}
