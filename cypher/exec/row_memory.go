package exec

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// rowMemory charges to the memory of the statement the rows that an operator keeps for one
// input row: the matches of a MERGE, the answer of a procedure (rmp #4123). There is no
// other limit on their number. The first row is free: every operator holds the row it gives,
// and a statement of a thousand MERGE clauses would pay for each. The zero value charges
// nothing until begin.
//
// rowMemory is NOT safe for concurrent use.
type rowMemory struct {
	local memtrack.Local
	some  bool // a row was kept since begin or drop
}

// begin binds the account to the statement of ctx, which may have none.
func (m *rowMemory) begin(ctx context.Context) {
	m.some = false
	m.local.Bind(memtrack.FromContext(ctx))
}

// keep charges row, unless it is the first, and returns the error of a statement that may not have it.
func (m *rowMemory) keep(row Row) error {
	if !m.local.Active() {
		return nil
	}
	if !m.some {
		m.some = true
		return nil
	}
	n := memEagerEntry
	for _, v := range row {
		n += expr.HeapSize(v)
	}
	return m.local.Grow(n)
}

// keepBytes charges n bytes that hold no value.
func (m *rowMemory) keepBytes(n int64) error { return m.local.Grow(n) }

// dropBytes takes back n bytes that keepBytes charged.
func (m *rowMemory) dropBytes(n int64) { m.local.Shrink(n) }

// drop returns what is charged: the operator holds the rows no more.
func (m *rowMemory) drop() {
	m.some = false
	m.local.Shrink(m.local.Used())
}

// end returns the grant to the statement.
func (m *rowMemory) end() { m.local.Close() }
