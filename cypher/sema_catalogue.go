package cypher

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
)

// semaCatalogue gives the analysis the engine's procedures and functions.
func (e *Engine) semaCatalogue() sema.Catalogue {
	return sema.Catalogue{ProcedureOutput: e.procedureOutputKind, Functions: e.hasFunction}
}

// hasFunction reports whether the engine's registry resolves name. A built-in the
// registry lacks passes the analysis: some are answered per statement, outside the
// registry ([graphAwareRegistry]), and a call to any other fails when it runs.
func (e *Engine) hasFunction(name string) bool {
	if _, ok := e.reg.Resolve(name); ok {
		return true
	}
	_, ok := funcs.DefaultRegistry.Resolve(name)
	return ok
}

// procedureOutputKind returns the declared kind of a column of a procedure of the
// engine's registry.
func (e *Engine) procedureOutputKind(namespace []string, name, column string) (expr.Kind, bool) {
	entry, err := e.procReg.Lookup(namespace, name)
	if err != nil {
		return expr.KindNull, false
	}
	for _, out := range entry.Sig.Outputs {
		if out.Name == column {
			return out.Kind, true
		}
	}
	return expr.KindNull, false
}
