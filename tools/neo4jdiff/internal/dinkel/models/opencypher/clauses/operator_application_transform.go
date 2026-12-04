package clauses

import (
	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/dinkel/models/opencypher/schema"
	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/dinkel/seed"
	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/dinkel/translator"
	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/dinkel/translator/helperclauses"
)

// Transform an OperatorApplicationExpression to an equivalent expression.
func (c OperatorApplicationExpression) Transform(seed *seed.Seed, s *schema.Schema, subclauses []translator.Clause) translator.Clause {
	switch c.templateString {
	// De morgan
	case "%s AND %s":
		return helperclauses.CreateAssembler("(NOT (NOT (%s) OR NOT (%s)))", subclauses...)
	case "%s OR %s":
		return helperclauses.CreateAssembler("(NOT (NOT (%s) AND NOT (%s)))", subclauses...)

	case "%s IS NULL":
		return helperclauses.CreateAssembler("(NOT (%s IS NOT NULL))", subclauses...)
	case "%s IS NOT NULL":
		return helperclauses.CreateAssembler("(NOT (%s IS NULL))", subclauses...)
	}
	return nil
}
