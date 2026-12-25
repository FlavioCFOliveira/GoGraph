package cypher

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
)

// parse parses query under the limits of the engine and for its registry: exists() is a
// function of the host when the registry replaces it. The caller releases the memory it
// returns when it no longer uses the tree; with an error there is none to release.
func (e *Engine) parse(ctx context.Context, query string) (ast.Query, parser.PlanMode, *parseMemory, error) {
	mem := e.parseMemoryOf(query)
	q, mode, err := parser.ParseStatementOptions(ctx, query, parser.Options{
		Limits:     e.limits,
		HostExists: !resolvesBuiltins(e.reg) && e.isHostFunction("exists"),
		Reserve:    mem.hook(),
	})
	if err != nil {
		mem.release()
		return nil, mode, nil, err
	}
	return q, mode, mem, nil
}

// analyse marks the calls of the host's functions in q and returns the semantic errors
// of q. q is private to the compilation.
func (e *Engine) analyse(q ast.Query) []sema.ScopeError {
	e.markHostCalls(q)
	return append(sema.AnalyseWith(q, e.semaCatalogue()), e.unknownYields(q)...)
}

// unknownYields refuses every YIELD column that its procedure does not declare,
// read or not (rmp #4099). An unknown procedure is left to the refusal that names it.
func (e *Engine) unknownYields(q ast.Query) []sema.ScopeError {
	var errs []sema.ScopeError
	for n := range ast.Walk(q) {
		call, ok := n.(*ast.Call)
		if !ok {
			continue
		}
		if _, err := e.procReg.Lookup(call.Namespace, call.Procedure); err != nil {
			continue
		}
		for _, item := range call.Yield {
			if _, ok := e.procedureOutputKind(call.Namespace, call.Procedure, item.Name); !ok {
				name := strings.Join(append(call.Namespace[:len(call.Namespace):len(call.Namespace)], call.Procedure), ".")
				errs = append(errs, sema.ScopeError{
					Kind:    sema.KindUndefinedVar,
					Pos:     item.Pos,
					Message: fmt.Sprintf("unknown output '%s' of procedure '%s'", item.Name, name),
				})
			}
		}
	}
	return errs
}

// markHostCalls sets [ast.FunctionInvocation.Host] on every call of a function of the
// host (rmp #3883), and [ast.FunctionInvocation.Volatile] when the registry does not
// declare it pure (rmp #3864).
func (e *Engine) markHostCalls(q ast.Query) {
	if resolvesBuiltins(e.reg) {
		return
	}
	pure, declares := e.reg.(expr.PureFunctionRegistry)
	for n := range ast.Walk(q) {
		fn, ok := n.(*ast.FunctionInvocation)
		if !ok || fn.CountStar || isQuantifier(fn) {
			continue
		}
		name := strings.ToLower(strings.Join(append(fn.Namespace[:len(fn.Namespace):len(fn.Namespace)], fn.Name), "."))
		fn.Host = e.isHostFunction(name)
		fn.Volatile = fn.Host && (!declares || !pure.IsPure(name))
	}
}

// isQuantifier reports whether fn is `all(x IN list WHERE …)`, or the same with any,
// none or single: a form of the language, not a call.
func isQuantifier(fn *ast.FunctionInvocation) bool {
	switch fn.Builtin() {
	case "all", "any", "none", "single":
		if len(fn.Args) == 1 {
			lc, ok := fn.Args[0].(*ast.ListComprehension)
			return ok && lc.Projection == nil
		}
	}
	return false
}

// isHostFunction reports whether the engine's registry resolves name to a function that
// is not the built-in one.
func (e *Engine) isHostFunction(name string) bool {
	fn, ok := e.reg.Resolve(name)
	return ok && replacesBuiltin(name, fn)
}

// replacesBuiltin reports whether fn, which a registry gives for name, is not the
// built-in function. A registry that passes the built-ins on returns the same ones.
func replacesBuiltin(name string, fn expr.BuiltinFn) bool {
	builtin, ok := funcs.DefaultRegistry.Resolve(name)
	return !ok || reflect.ValueOf(fn).Pointer() != reflect.ValueOf(builtin).Pointer()
}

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
