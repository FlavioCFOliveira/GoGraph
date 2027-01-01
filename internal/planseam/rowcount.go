package planseam

// setRowCount is what package cypher/exec registers, nil before.
var setRowCount func(op any, n int64)

// RegisterRowCount registers how an operator of cypher/exec gets another row count. That package
// calls it once, when it is initialised, and nothing calls it later, so no lock is needed.
func RegisterRowCount(set func(op any, n int64)) {
	if setRowCount != nil {
		panic("planseam: the setter of a row count is registered twice")
	}
	setRowCount = set
}

// SetRowCount gives op, a Limit, a Skip or a Top of cypher/exec, the count n instead of the one
// that it was made with. A tree of operators that the planner keeps for a later execution of its
// statement gets the counts of that execution so (cypher/read_tree.go). Call it only between two
// uses of op. For any other operator it panics: its count would stay that of an earlier execution.
func SetRowCount(op any, n int64) { setRowCount(op, n) }
