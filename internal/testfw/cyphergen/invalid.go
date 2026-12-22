package cyphergen

import (
	"math/rand/v2"
	"strconv"
)

// Defect labels the one deliberate defect of a statement GenInvalid returns.
type Defect uint8

// The defects.
const (
	// DefectSyntax is a statement the parser rejects: a valid Fragment read
	// query followed by a dangling clause keyword or an unclosed pattern.
	DefectSyntax Defect = iota + 1
	// DefectUndefinedVariable is a statement that parses and that semantic
	// analysis rejects with the openCypher error SyntaxError
	// UndefinedVariable: a valid Fragment MATCH whose RETURN projects a
	// variable no clause binds.
	DefectUndefinedVariable
)

// UndefinedVariable is the variable a DefectUndefinedVariable statement
// projects. No generated name equals it.
const UndefinedVariable = "undefined_var"

// String returns the defect's name.
func (d Defect) String() string {
	switch d {
	case DefectSyntax:
		return "DefectSyntax"
	case DefectUndefinedVariable:
		return "DefectUndefinedVariable"
	}
	return "Defect(" + strconv.Itoa(int(d)) + ")"
}

// danglingSuffixes each leave a statement without the operand its last
// keyword requires, or with an unclosed node pattern.
var danglingSuffixes = []string{" RETURN", " WHERE", " ORDER BY", " SKIP", " LIMIT", " UNWIND", " MATCH ("}

// GenInvalid returns a random statement over schema s with one deliberate
// defect, the parameters it references and the defect's label. Every defect
// kind is drawn with equal probability.
//
//nolint:gocritic // hugeParam: s is taken by value on purpose, as by Gen.
func GenInvalid(r *rand.Rand, s Schema) (query string, params map[string]any, d Defect) {
	g := newGen(r, &s, Fragment)
	base := g.match(false) + g.where()
	if g.r.IntN(2) == 0 {
		q := base + " " + g.ret(projOpts{order: true}) + danglingSuffixes[g.r.IntN(len(danglingSuffixes))]
		return q, g.params, DefectSyntax
	}
	return base + " RETURN " + UndefinedVariable + " AS " + g.name("c"), g.params, DefectUndefinedVariable
}
