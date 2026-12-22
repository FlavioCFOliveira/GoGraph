package cypher

import "github.com/FlavioCFOliveira/GoGraph/cypher/expr"

// procedureOutputKind is the [sema.ProcedureOutputResolver] of the engine's
// procedure registry.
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
