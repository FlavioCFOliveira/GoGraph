package cypherfront_test

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
	"github.com/FlavioCFOliveira/GoGraph/internal/fuzzconsume"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
)

// fuzzTokens are the tokens the structured mutation inserts.
var fuzzTokens = []string{
	"MATCH", "OPTIONAL MATCH", "WHERE", "RETURN", "WITH", "UNWIND", "AS", "UNION", "UNION ALL", "CREATE", "MERGE",
	"ON CREATE SET", "SET", "REMOVE", "DELETE", "DETACH DELETE", "CALL", "YIELD", "FOREACH", "ORDER BY", "SKIP", "LIMIT",
	"DISTINCT", "CASE", "WHEN", "THEN", "ELSE", "END", "AND", "OR", "XOR", "NOT", "IN", "IS NULL", "STARTS WITH",
	"EXISTS", "COUNT", "ALL", "ANY", "reduce", "shortestPath", "USING INDEX", "EXPLAIN", "PROFILE", "CREATE INDEX",
	"DROP INDEX", "CREATE CONSTRAINT", "SHOW INDEXES", "FOR", "REQUIRE", "OPTIONS",
	"(", ")", "[", "]", "{", "}", "|", "||", ":", "::", ",", ";", ".", "..", "*", "-", "->", "<-", "--", "+", "/", "%", "^",
	"=", "<>", "<", ">", "<=", "=~", "+=", "$", "$p", "$1", "n", "`a b`", "``", "`", "1", "-1", "0x1F", "0o7", "1e400",
	".5", "1.", "9223372036854775808", "'a'", "'", "\"b\"", "\"", "'\\u00e9'", "'\\u'", "null", "true", "//", "/*", "*/",
	"\x00", "\u00a0", "\ufeff", "é", "\xff",
}

// structured draws a valid statement from the input and damages it token by token.
func structured(data []byte) string {
	c := fuzzconsume.New(data)
	seed := c.Uint64()
	q, _ := cyphergen.Gen(rand.New(rand.NewPCG(seed, seed^0x9E3779B97F4A7C15)), schema, cyphergen.Full) //nolint:gosec // G404: a seeded, reproducible generator is the point
	tok := strings.Fields(q)
	for !c.Exhausted() && len(tok) > 0 {
		i := c.Intn(min(len(tok), 65536))
		switch c.Intn(4) {
		case 0:
			tok = append(tok[:i:i], tok[i+1:]...)
		case 1:
			tok[i] = fuzzTokens[c.Intn(len(fuzzTokens))]
		case 2:
			tok = append(tok[:i:i], append([]string{fuzzTokens[c.Intn(len(fuzzTokens))]}, tok[i:]...)...)
		default:
			tok[i] += c.String(4)
		}
	}
	return strings.Join(tok, " ")
}

// FuzzParse feeds the front end raw text and damaged statements. Nothing may
// panic; every rejection is a typed error; what the parser accepts goes through
// the printer, semantic analysis, the literal extractor and the plan translator.
func FuzzParse(f *testing.F) {
	env := testfw.Begin(f)
	r := env.Rand()
	for _, q := range []string{"", "RETURN 1", "MATCH (n RETURN n", "RETURN {a: 1,}", "\x00\x01", "CREATE INDEX x FOR (", "EXPLAIN", "RETURN '\\u12'"} {
		f.Add(false, []byte(q))
	}
	for _, q := range corpusStatements(f)[:10] {
		f.Add(false, []byte(q))
	}
	for range 40 {
		data := make([]byte, 8+r.IntN(40))
		for i := range data {
			data[i] = byte(r.UintN(256))
		}
		f.Add(true, data)
	}
	f.Fuzz(func(t *testing.T, mutated bool, data []byte) {
		q := string(data)
		if mutated {
			q = structured(data)
		}
		if msg := frontEnd(q); msg != "" {
			t.Fatalf("%s\n  query %q", msg, q)
		}
	})
}

// frontEnd runs q through the front end and returns what it does wrong, or "".
func frontEnd(q string) string {
	_, errs := parser.ParseStrict(q)
	if len(errs) > maxStrictErrors {
		return "ParseStrict reports more errors than its documented cap"
	}
	for _, e := range errs {
		if why := typedParseError(e); why != "" {
			return "ParseStrict: " + why
		}
	}
	if ir.IsShow(q) && !ir.IsDDL(q) {
		return "IsShow without IsDDL"
	}
	if ir.IsDDL(q) {
		if plan, err := ir.ParseDDL(q); noPlan(plan) == (err == nil) {
			return "ParseDDL returns neither or both of a plan and an error"
		}
	}
	tree, err := parser.Parse(q)
	if err != nil {
		if why := typedParseError(err); why != "" {
			return "Parse: " + why
		}
		return ""
	}
	_ = ast.Print(tree)
	_ = sema.CollectParamNames(tree)
	if stripped, _, ok := parser.StripLiterals(q); ok {
		if st, err := parser.Parse(stripped); err == nil {
			_ = parser.AutoParamsAdmitted(st, stripped)
		}
	}
	if len(sema.Analyse(tree)) > 0 {
		return ""
	}
	if plan, err := ir.FromAST(tree); err == nil {
		if !hasNilChild(plan) { // see explainKnown
			_ = ir.Explain(plan)
		}
		_ = sema.InferParamTypes(plan)
	}
	return ""
}
