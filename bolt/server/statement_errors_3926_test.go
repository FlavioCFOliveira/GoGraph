package server_test

// statement_errors_3926_test.go: an error a statement raises reaches the client with
// a client-error code and its own message, and no error type of package cypher is
// without a decision (rmp #3926). The codes of the wire table are those Neo4j 5.26.35
// answers with, but where a comment says otherwise.

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/schema"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

const (
	typeErrorCode   = "Neo.ClientError.Statement.TypeError"
	argErrorCode    = "Neo.ClientError.Statement.ArgumentError"
	syntaxErrorCode = "Neo.ClientError.Statement.SyntaxError"
	paramErrorCode  = "Neo.ClientError.Statement.ParameterMissing"
	arithErrorCode  = "Neo.ClientError.Statement.ArithmeticError"
	entityCode      = "Neo.ClientError.Statement.EntityNotFound"
	txTooLargeCode  = "Neo.ClientError.General.TransactionOutOfMemoryError"
	limitCode       = "Neo.ClientError.General.LimitExceeded"
	constraintCode  = "Neo.ClientError.Schema.ConstraintValidationFailed"
	txTypeErrorCode = "Neo.ClientError.Transaction.ForbiddenDueToTransactionType"
	maskedCode      = "Neo.DatabaseError.General.UnknownError"
)

// TestStatementErrorsOnTheWire_3926 raises each error over a Bolt session.
func TestStatementErrorsOnTheWire_3926(t *testing.T) {
	testfw.Begin(t)
	type params = map[string]packstream.Value
	cases := []struct {
		stmt   string
		params params
		code   string
		text   string
	}{
		// funcs.TypeError.
		{"UNWIND [[1, 2]] AS t RETURN toString(t)", nil, typeErrorCode, "toString() argument 0: got List, want "},
		{"RETURN abs($p)", params{"p": "a"}, typeErrorCode, "abs() argument 0: got String, want Integer or Float"},
		{"UNWIND [1] AS x WITH x + 0 AS x RETURN labels(x)", nil, typeErrorCode, "labels() argument 0: got Integer, want Node"},
		{"UNWIND [1] AS x WITH x + 0 AS x RETURN startNode(x)", nil, typeErrorCode, "startNode() argument 0: got Integer, want Relationship"},
		{"UNWIND [1] AS x WITH x + 0 AS x RETURN endNode(x)", nil, typeErrorCode, "endNode() argument 0: got Integer, want Relationship"},
		{"UNWIND [1, 'a'] AS x WITH x WHERE toUpper(x) = 'A' RETURN x", nil, typeErrorCode, "toUpper() argument 0: got Integer, want String"},
		{"UNWIND [1, 'a'] AS x RETURN x ORDER BY toUpper(x)", nil, typeErrorCode, "toUpper() argument 0: got Integer, want String"},
		{"UNWIND [1] AS x CREATE (:N {k: toUpper(x)})", nil, typeErrorCode, "toUpper() argument 0: got Integer, want String"},
		// funcs.ArityError.
		{"RETURN toString()", nil, syntaxErrorCode, "toString() takes exactly 1 argument(s), got 0"},
		{"RETURN toString(1, 2)", nil, syntaxErrorCode, "toString() takes exactly 1 argument(s), got 2"},
		{"RETURN startNode()", nil, syntaxErrorCode, "startNode() takes exactly 1 argument(s), got 0"},
		// expr.EvalError, by its kind.
		{"UNWIND range(1, 3, 0) AS x RETURN x", nil, argErrorCode, "range() needs a step other than zero"},
		{"UNWIND [1, 'a'] AS x RETURN sum(x)", nil, typeErrorCode, "InvalidArgumentType: sum() accepts"},
		{"UNWIND [1, 'a'] AS x WITH x AS x RETURN [1, 2][x]", nil, typeErrorCode, "InvalidArgumentType: list index must be Integer"},
		{"RETURN 1 % 0", nil, arithErrorCode, "ArithmeticError: % by zero"},
		{"RETURN 9223372036854775807 + 1", nil, arithErrorCode, "ArithmeticOverflow: integer overflow"},
		// SET and CREATE from a value that is no map.
		{"UNWIND [1] AS x CREATE (n:N) SET n = x", nil, typeErrorCode, "SET n: expected a Map, Node or Relationship but was Integer"},
		{"UNWIND [1] AS x CREATE (n:N) SET n += x", nil, typeErrorCode, "SET n: expected a Map, Node or Relationship but was Integer"},
		{"UNWIND [1] AS x MERGE (n:N {k: 1}) ON CREATE SET n = x", nil, typeErrorCode, "SET n: expected a Map, Node or Relationship but was Integer"},
		{"UNWIND [1] AS x MERGE (n:N {k: 2}) ON CREATE SET n += x", nil, typeErrorCode, "SET n: expected a Map, Node or Relationship but was Integer"},
		{"CREATE (n:N) SET n = $p", params{"p": int64(1)}, typeErrorCode, "SET n with $p: expected a Map but was Integer"},
		{"CREATE (n:N) SET n += $p", params{"p": int64(1)}, typeErrorCode, "SET n with $p: expected a Map but was Integer"},
		{"CREATE (n:N $p)", params{"p": int64(1)}, typeErrorCode, "property map parameter $p: expected a Map but was Integer"},
		{"CREATE (:N)-[:R $p]->(:N)", params{"p": int64(1)}, typeErrorCode, "property map parameter $p: expected a Map but was Integer"},
		// A relationship at a node that is null (rmp #3928).
		{"OPTIONAL MATCH (n:Nope) CREATE (n)-[:R]->(:N)", nil, argErrorCode, `whose node "n" is null`},
		{"OPTIONAL MATCH (n:Nope) CREATE (b:N) MERGE (b)-[:R]->(n)", nil, argErrorCode, `whose node "n" is null`},
		{"OPTIONAL MATCH (n:Nope) MERGE (n)-[:R]->(:N)", nil, argErrorCode, `whose node "n" is null`},
		{"OPTIONAL MATCH (n:Nope) CREATE (b:N) MERGE (b)-[:R]->(c)-[:R]->(n)", nil, argErrorCode, `whose node "n" is null`},
		// Parameters.
		{"RETURN $p AS r", nil, paramErrorCode, "expected parameter $p"},
		{"MATCH (n:N {k: $p}) RETURN n", nil, paramErrorCode, "expected parameter $p"},
		// Graph state.
		{"CREATE (a:N)-[:R]->(b:N) WITH a DELETE a", nil, constraintCode, "cannot delete node with existing relationships"},
		{"CREATE (n:N) WITH n DELETE n CREATE (n)-[:R]->(:N)", nil, entityCode, "cannot create a relationship at a deleted node"},
		{"CREATE (n:N) WITH n DELETE n MERGE (n)-[:R]->(:N)", nil, entityCode, "cannot create a relationship at a deleted node"},
		{"CREATE (n:N) DELETE n RETURN n.k", nil, entityCode, "cannot read property"},
		// GoGraph's own cap; Neo4j has none.
		{"MATCH p = (:K)-[*]->() RETURN count(p)", nil, limitCode, "variable-length expand safety cap exceeded"},
		{"RETURN 'a' =~ '" + strings.Repeat("a{1000}", 21) + "'", nil, limitCode, "the regular expression is larger than the limit"},
		// Neo4j runs this one; GoGraph does not support it.
		{"EXPLAIN CALL { CREATE (:N) } IN TRANSACTIONS", nil, syntaxErrorCode, "EXPLAIN and PROFILE are not supported"},
	}
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	addr := startTestServerWithEngine(t, eng, server.Options{ConnTimeout: 2 * time.Minute}) // the expansion up to the cap takes seconds under -race on a loaded host
	c := newBoltTestClient(t, addr)
	defer c.close(t)
	c.negotiate(t)
	c.hello(t)
	for _, s := range []string{
		"UNWIND range(1, 14) AS i CREATE (:K {i: i})",
		"MATCH (a:K), (b:K) WHERE a.i <> b.i CREATE (a)-[:R]->(b)",
	} {
		c.run(t, s, nil)
		c.pullAll(t)
	}
	for _, tc := range cases {
		t.Run(tc.stmt, func(t *testing.T) {
			f := failureOf3926(t, c, tc.stmt, tc.params)
			checkFailure3926(t, tc.stmt, f, tc.code, tc.text)
		})
	}
	t.Run("DDL in an explicit transaction", func(t *testing.T) {
		c.begin(t)
		const stmt = "CREATE INDEX FOR (n:N) ON (n.k)"
		f := failureOf3926(t, c, stmt, nil)
		checkFailure3926(t, stmt, f, txTypeErrorCode, "is not allowed inside an explicit transaction")
	})
}

func checkFailure3926(t *testing.T, stmt string, f *proto.Failure, code, text string) {
	t.Helper()
	if f == nil {
		t.Fatalf("%q was accepted, want %s", stmt, code)
	}
	if f.Code != code {
		t.Errorf("%q: code %s, want %s (message %q)", stmt, f.Code, code, f.Message)
	}
	if !strings.Contains(f.Message, text) {
		t.Errorf("%q: message %q, want one with %q", stmt, f.Message, text)
	}
	assertDisclosesNothingInternal(t, stmt, f.Message)
}

// failureOf3926 runs stmt and returns its FAILURE, or nil when it has none. It leaves
// the session READY.
func failureOf3926(t *testing.T, c *boltTestClient, stmt string, params map[string]packstream.Value) *proto.Failure {
	t.Helper()
	if params == nil {
		params = map[string]packstream.Value{}
	}
	c.sendRequest(t, &proto.Run{Query: stmt, Parameters: params, Extra: map[string]packstream.Value{}})
	f, failed := c.recvResponse(t).(*proto.Failure)
	for pulled := false; !failed; {
		if !pulled {
			c.sendRequest(t, &proto.Pull{N: -1, QID: -1})
			pulled = true
		}
		m := c.recvResponse(t)
		if _, done := m.(*proto.Success); done {
			break
		}
		f, failed = m.(*proto.Failure)
	}
	c.sendRequest(t, &proto.Reset{})
	c.recvSuccess(t)
	return f
}

// classified3926 holds one value of every exported error of cypher/funcs, cypher/exec
// and cypher/expr that a statement can end with, and the code it has.
var classified3926 = map[string]struct {
	err  error
	code string
}{
	"funcs.TypeError":                    {&funcs.TypeError{Function: "abs", Want: "Integer", Got: expr.KindString}, typeErrorCode},
	"funcs.ArityError":                   {&funcs.ArityError{Function: "abs", Want: "exactly 1"}, syntaxErrorCode},
	"funcs.ErrCollectItemsExceeded":      {funcs.ErrCollectItemsExceeded, limitCode},
	"expr.EvalError":                     {&expr.EvalError{Msg: "InvalidArgumentType: x"}, typeErrorCode}, // each kind: TestEvalErrorKinds_3926
	"exec.ConstraintViolationError":      {&exec.ConstraintViolationError{}, constraintCode},
	"exec.ErrConstraintViolation":        {exec.ErrConstraintViolation, constraintCode},
	"exec.ErrConstraintNotFound":         {exec.ErrConstraintNotFound, "Neo.ClientError.Schema.ConstraintDropFailed"},
	"exec.ErrConstraintAlreadyExists":    {exec.ErrConstraintAlreadyExists, "Neo.ClientError.Schema.ConstraintAlreadyExists"},
	"exec.ErrConstraintNameConflict":     {exec.ErrConstraintNameConflict, "Neo.ClientError.Schema.ConstraintWithNameAlreadyExists"},
	"exec.ErrNestedPropertyValue":        {exec.ErrNestedPropertyValue, typeErrorCode},
	"exec.ErrNullListElement":            {exec.ErrNullListElement, typeErrorCode},
	"exec.ErrEntityPropertyValue":        {exec.ErrEntityPropertyValue, typeErrorCode},
	"exec.ErrUnsupportedPropertyValue":   {exec.ErrUnsupportedPropertyValue, typeErrorCode},
	"exec.ErrDeleteNodeHasRelationships": {exec.ErrDeleteNodeHasRelationships, constraintCode},
	"exec.ErrProjectionRowTooLarge":      {exec.ErrProjectionRowTooLarge, limitCode},
	"exec.ErrHashJoinMemoryExceeded":     {exec.ErrHashJoinMemoryExceeded, limitCode},
	"exec.ErrSortMemoryExceeded":         {exec.ErrSortMemoryExceeded, limitCode},
	"exec.ErrAggMemoryExceeded":          {exec.ErrAggMemoryExceeded, limitCode},
	"exec.ErrEagerMemoryExceeded":        {exec.ErrEagerMemoryExceeded, limitCode},
	"exec.ErrDistinctMemoryExceeded":     {exec.ErrDistinctMemoryExceeded, limitCode},
	"exec.ErrVarLenCapExceeded":          {exec.ErrVarLenCapExceeded, limitCode},
	"expr.ErrRegexTooLarge":              {expr.ErrRegexTooLarge, limitCode},
}

// internal3926 lists the exported errors of the same packages that no fault of a
// statement raises, with the reason. They stay masked.
var internal3926 = map[string]struct {
	err    error
	reason string
}{
	"exec.ErrIndexTypeMismatch":     {exec.ErrIndexTypeMismatch, "the planner seeks an index with a key of its type"},
	"exec.SeekSetKeyTypeError":      {&exec.SeekSetKeyTypeError{}, "as ErrIndexTypeMismatch, for a set of keys"},
	"exec.ErrSeekSetOverBudget":     {exec.ErrSeekSetOverBudget, "a wrong estimate of the planner"},
	"exec.ErrPagedIndexUnavailable": {exec.ErrPagedIndexUnavailable, "callers answer without the index"},
	"exec.ErrPropertyValueIsNull":   {exec.ErrPropertyValueIsNull, "a signal to skip the property"},
	"exec.ErrScanBudget":            {exec.ErrScanBudget, "the engine gives its scans no budget of rows"},
	"exec.ErrSchemaMismatch":        {exec.ErrSchemaMismatch, "the analysis compares the columns of UNION"},
	"exec.ErrUnwindNilChild":        {exec.ErrUnwindNilChild, "misuse of a constructor"},
	"exec.ErrUnwindNilListFn":       {exec.ErrUnwindNilListFn, "misuse of a constructor"},
}

// TestEveryErrorHasARule_3926 finds an exported error type or sentinel of cypher/funcs,
// cypher/exec or cypher/expr that is in neither list, and checks the code of the rest,
// bare and wrapped.
func TestEveryErrorHasARule_3926(t *testing.T) {
	testfw.Begin(t)
	found := map[string]bool{}
	for _, pkg := range []string{"funcs", "exec", "expr"} {
		for _, name := range exportedErrors(t, filepath.Join("..", "..", "cypher", pkg)) {
			name = pkg + "." + name
			found[name] = true
			_, rule := classified3926[name]
			_, internal := internal3926[name]
			if rule == internal {
				t.Errorf("%s: in classified3926 %v, in internal3926 %v; want one: give it a rule in "+
					"FailureCode, or list why no statement raises it", name, rule, internal)
			}
		}
	}
	check := func(name string, err error, code string) {
		if !found[name] {
			t.Errorf("%s is listed but does not exist", name)
		}
		for _, e := range []error{err, fmt.Errorf("exec: Project: %w", err)} {
			if got := server.FailureCode(e); got != code {
				t.Errorf("%s: code of %q = %s, want %s", name, e, got, code)
			}
		}
	}
	for name, c := range classified3926 {
		check(name, c.err, c.code)
	}
	for name, c := range internal3926 {
		check(name, c.err, maskedCode)
	}
	for err, code := range map[error]string{
		&sema.ErrParamMissing{Name: "p"}:   paramErrorCode,
		&sema.ParamTypeError{Name: "p"}:    typeErrorCode,
		lpg.ErrInvalidTemporal:             argErrorCode,
		paged.ErrTxTooLarge:                txTooLargeCode,
		schema.ErrTypeMismatch:             constraintCode,
		schema.ErrMissingRequired:          constraintCode,
		schema.ErrUnknownProperty:          constraintCode,
		errors.New("exec: internal fault"): maskedCode,
	} {
		if got := server.FailureCode(fmt.Errorf("commit: %w", err)); got != code {
			t.Errorf("code of %q = %s, want %s", err, got, code)
		}
	}
}

// exportedErrors returns the exported types of the package in dir that have an Error
// method and its exported variables named Err…
func exportedErrors(t *testing.T, dir string) (names []string) {
	t.Helper()
	for _, f := range parseTree(t, dir, false) {
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil || d.Name.Name != "Error" {
					continue
				}
				typ := d.Recv.List[0].Type
				if p, ok := typ.(*ast.StarExpr); ok {
					typ = p.X
				}
				if id, ok := typ.(*ast.Ident); ok && id.IsExported() {
					names = append(names, id.Name)
				}
			case *ast.GenDecl:
				for _, s := range d.Specs {
					v, ok := s.(*ast.ValueSpec)
					if !ok || d.Tok != token.VAR {
						continue
					}
					for _, id := range v.Names {
						if strings.HasPrefix(id.Name, "Err") {
							names = append(names, id.Name)
						}
					}
				}
			}
		}
	}
	if len(names) == 0 {
		t.Fatalf("no exported error found in %s", dir)
	}
	return names
}

// internalEvalErrors are the starts of the messages of an [expr.EvalError] that no
// fault of a statement raises.
var internalEvalErrors = []string{
	"internal error: ",
	"no function registry; ",
	"unknown function ", // the analysis refuses it first, as UnknownFunction
	"unsupported binary operator ",
	"unsupported unary operator ",
	"unsupported expression type ",
	"list comparison contained null", // the comparison turns it into null
	"EXISTS { … } subquery is not supported in this evaluation context",
	"COUNT { … } subquery is not supported in this evaluation context",
	"COLLECT { … } subquery is not supported in this evaluation context",
	"pattern comprehension is not supported in this evaluation context",
	"pattern predicate is not supported in this evaluation context",
	"randomUUID: entropy source unavailable: ",
}

// TestEvalErrorKinds_3926 reads the message of every EvalError that package cypher
// and those below it build. Its start decides the code, so a kind that has no rule in
// evalErrorCode and is not in internalEvalErrors fails here.
func TestEvalErrorKinds_3926(t *testing.T) {
	testfw.Begin(t)
	kinds := 0
	for path, f := range parseTree(t, filepath.Join("..", "..", "cypher"), true) {
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok || typeName(lit.Type) != "EvalError" {
				return true
			}
			msg, ok := "", false
			for _, e := range lit.Elts {
				if kv, isKV := e.(*ast.KeyValueExpr); isKV {
					if key, isIdent := kv.Key.(*ast.Ident); isIdent && key.Name == "Msg" {
						msg, ok = firstText(kv.Value)
					}
				}
			}
			if !ok {
				t.Errorf("%s: the message of an EvalError does not start with a text; its kind is unknown", path)
				return true
			}
			kinds++
			internal := false
			for _, p := range internalEvalErrors {
				internal = internal || strings.HasPrefix(msg, p)
			}
			masked := server.FailureCode(&expr.EvalError{Msg: msg}) == maskedCode
			if masked != internal {
				t.Errorf("%s: EvalError %q: masked %v, listed as internal %v", path, msg, masked, internal)
			}
			return true
		})
	}
	if kinds < 20 {
		t.Errorf("%d EvalErrors found; the search is broken", kinds)
	}
}

// typeName returns the name of the type expression e, without its package.
func typeName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}

// firstText returns the string literal that e starts with: e itself, the left end of
// a concatenation, or the format of a call.
func firstText(e ast.Expr) (string, bool) {
	switch e := e.(type) {
	case *ast.BasicLit:
		s, err := strconv.Unquote(e.Value)
		return s, err == nil && e.Kind == token.STRING
	case *ast.BinaryExpr:
		return firstText(e.X)
	case *ast.CallExpr:
		if len(e.Args) > 0 {
			return firstText(e.Args[0])
		}
	}
	return "", false
}

// parseTree returns the Go files in dir by path, without the test files; with sub,
// those of its subdirectories too.
func parseTree(t *testing.T, dir string, sub bool) map[string]*ast.File {
	t.Helper()
	files := map[string]*ast.File{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && path != dir && (!sub || d.Name() == "gen" || d.Name() == "testdata"):
			return filepath.SkipDir
		case d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go"):
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		files[path] = f
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}
