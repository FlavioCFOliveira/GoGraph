package planseam

// changesInStatement is what package cypher/ir registers, and bindClock what cypher/funcs does, each
// behind any: this package names no type of the planner. Each is registered once, when its package
// is initialised, so no lock is needed.
var changesInStatement, bindClock any

// RegisterChangesInStatement registers how to ask whether a call can give another value in the
// next row of a statement.
func RegisterChangesInStatement[F any](f F) { registerOnce(&changesInStatement, f) }

// ChangesInStatement returns the registered function. It panics when F is not its type.
func ChangesInStatement[F any]() F { return registeredAs[F](changesInStatement) }

// RegisterBindClock registers how to get the function of a name with the instants of a statement
// and of its transaction.
func RegisterBindClock[F any](f F) { registerOnce(&bindClock, f) }

// BindClock returns the registered function. It panics when F is not its type.
func BindClock[F any]() F { return registeredAs[F](bindClock) }

func registerOnce(slot *any, f any) {
	if *slot != nil {
		panic("planseam: a function is registered twice")
	}
	*slot = f
}

func registeredAs[F any](slot any) F {
	f, ok := slot.(F)
	if !ok {
		panic("planseam: no function is registered with this type")
	}
	return f
}
