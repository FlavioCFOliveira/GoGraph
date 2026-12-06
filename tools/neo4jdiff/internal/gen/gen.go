// Package gen drives the copied Dinkel generator (internal/dinkel) to produce
// one Cypher statement from a seed and the current database state.
//
// # Responsibility
//
// gen owns the generator's configuration for this harness and the translation
// of a database [target.Snapshot] into Dinkel's schema. It does not run
// statements.
//
// # Configuration
//
// The generator runs Dinkel's plain openCypher model — not its Neo4j model —
// so it emits no Neo4j-only function. Two restrictions narrow it further:
//
//   - temporal and spatial property types are never generated, so value
//     rendering stays within the types [canon] renders identically for both
//     engines;
//   - label expressions are restricted to the openCypher 9 forms
//     (config.Config.OpenCypher9LabelsOnly).
//
// # Concurrency
//
// Dinkel keeps its configuration in a package variable, so [Generator] is NOT
// safe for concurrent use, and two Generators must not run at once.
package gen

import (
	"errors"
	"fmt"
	"math"
	"math/rand"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/dinkel/models/opencypher"
	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/dinkel/models/opencypher/config"
	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/dinkel/models/opencypher/schema"
	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/dinkel/seed"
	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/dinkel/translator"
	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/target"
)

// ErrASTLimit reports a statement abandoned at the AST node limit.
var ErrASTLimit = errors.New("gen: AST node limit reached")

// implementation is the harness's Dinkel implementation: the openCypher model
// with no drop-ins.
type implementation struct{}

func (implementation) GetDropIns() translator.DropIns { return nil }

func (implementation) GetOpenCypherConfig() config.Config {
	return config.Config{
		DisallowedPropertyTypes: []schema.PropertyType{
			schema.Date, schema.Datetime, schema.Duration, schema.LocalDateTime,
			schema.LocalTime, schema.Point, schema.Time,
		},
		OpenCypher9LabelsOnly: true,
	}
}

// Generator produces statements for one sequence from one seed.
type Generator struct {
	seed        *seed.Seed
	maxASTNodes int64
}

// New returns a Generator whose draw stream is a pure function of seq.
func New(seq, maxASTNodes int64) *Generator {
	return &Generator{
		seed:        seed.GetRandomByteStringWithSource(*rand.New(rand.NewSource(seq))), //nolint:gosec // generation needs reproducibility, not unpredictability
		maxASTNodes: maxASTNodes,
	}
}

// Next generates one statement against the state in snap.
func (g *Generator) Next(snap target.Snapshot) (string, error) {
	s := Schema(snap)
	stmt, err := translator.GenerateStatement(g.seed, s, &opencypher.RootClause{}, implementation{}, g.maxASTNodes)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrASTLimit, err)
	}
	return stmt, nil
}

// Schema translates a database snapshot into Dinkel's schema, as Dinkel's own
// Neo4j driver does (models/neo4j/driver.go GetSchema), but inferring property
// types from the Go value rather than from APOC.
func Schema(snap target.Snapshot) *schema.Schema {
	s := &schema.Schema{}
	s.Reset()
	s.Labels[schema.NODE] = append([]string(nil), snap.NodeLabels...)
	s.Labels[schema.RELATIONSHIP] = append([]string(nil), snap.RelTypes...)
	s.Labels[schema.ANY] = append(append([]string(nil), snap.RelTypes...), snap.NodeLabels...)
	for _, p := range snap.Properties {
		typ, lit, ok := literal(p.Value)
		if !ok {
			continue
		}
		s.AddProperty(schema.Property{Name: p.Key, Type: typ, Value: lit})
	}
	return s
}

// literal returns the Dinkel property type and a Cypher literal for v, or
// ok=false for a value the harness does not generate (temporal, spatial, an
// empty or mixed list).
func literal(v any) (schema.PropertyType, string, bool) {
	switch val := v.(type) {
	case bool:
		return schema.Boolean, strconv.FormatBool(val), true
	case int64:
		return schema.Integer, strconv.FormatInt(val, 10), true
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return 0, "", false // no Cypher literal spells a non-finite float
		}
		return schema.Float, floatLiteral(val), true
	case string:
		return schema.String, `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(val) + `"`, true
	case []any:
		if len(val) == 0 {
			return 0, "", false
		}
		elemType, _, ok := literal(val[0])
		if !ok {
			return 0, "", false
		}
		parts := make([]string, len(val))
		for i, e := range val {
			t, l, ok := literal(e)
			if !ok || t != elemType {
				return 0, "", false
			}
			parts[i] = l
		}
		return elemType | schema.PropertyType(schema.ListMask), "[" + strings.Join(parts, ", ") + "]", true
	default:
		return 0, "", false
	}
}

// floatLiteral spells a finite float as an openCypher float literal, with the
// exponent's sign written only when it is negative.
func floatLiteral(f float64) string {
	s := strings.Replace(strconv.FormatFloat(f, 'g', -1, 64), "e+", "e", 1)
	if !strings.ContainsAny(s, ".e") {
		s += ".0"
	}
	return s
}
