// Package canon renders query result values from GoGraph and from the Neo4j
// Go driver into one canonical text form, so two result sets can be compared
// as multisets of rows.
//
// # Responsibility
//
// canon owns value rendering only. It does not run queries and does not decide
// whether two results diverge; package diffrun does that.
//
// # The canonical form
//
// The form follows the TCK table rendering GoGraph's own TCK runner uses
// (cypher/tck/compare_test.go): strings single-quoted with `\` and `'`
// escaped, integers in decimal, floats always with a fractional part, nodes as
// `(:A:B {k: v})` with labels and keys sorted, relationships as `[:T {k: v}]`,
// paths as `<(a)-[:T]->(b)>`, lists in order and maps with sorted keys.
//
// Entity identity is deliberately absent: two engines number their entities
// independently, so a node renders by its labels and properties only, as in the
// TCK and in Dinkel's own Neo4j row comparison.
//
// Floats render with 15 significant digits. Two engines that sum the same
// floats in a different order may differ in the last bits; 15 digits absorbs
// that and nothing coarser.
//
// # Concurrency
//
// Every function is pure and safe for concurrent use.
package canon

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j/dbtype"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// Float renders f in the canonical float form.
func Float(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	s := strconv.FormatFloat(f, 'g', 15, 64)
	if !strings.ContainsAny(s, ".eEN") {
		s += ".0"
	}
	return s
}

// String renders a string value.
func String(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return "'" + s + "'"
}

// GoGraph renders a GoGraph result value.
func GoGraph(v expr.Value) string {
	if v == nil || expr.IsNull(v) {
		return "null"
	}
	switch val := v.(type) {
	case expr.BoolValue:
		return strconv.FormatBool(bool(val))
	case expr.IntegerValue:
		return strconv.FormatInt(int64(val), 10)
	case expr.FloatValue:
		return Float(float64(val))
	case expr.StringValue:
		return String(string(val))
	case expr.NodeValue:
		return node(val.Labels, goGraphProps(val.Properties))
	case expr.RelationshipValue:
		return rel(val.Type, goGraphProps(val.Properties))
	case expr.PathValue:
		return goGraphPath(val)
	case expr.ListValue:
		parts := make([]string, len(val))
		for i, e := range val {
			parts[i] = GoGraph(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case expr.MapValue:
		return mapString(goGraphProps(val))
	default:
		return "<" + fmt.Sprintf("%T", v) + " " + v.String() + ">"
	}
}

func goGraphProps(m expr.MapValue) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = GoGraph(v)
	}
	return out
}

func goGraphPath(p expr.PathValue) string {
	if len(p.Nodes) == 0 {
		return "<empty-path>"
	}
	var b strings.Builder
	b.WriteByte('<')
	b.WriteString(node(p.Nodes[0].Labels, goGraphProps(p.Nodes[0].Properties)))
	for i, r := range p.Relationships {
		if i+1 >= len(p.Nodes) {
			break
		}
		forward := r.StartID == p.Nodes[i].ID
		b.WriteString(arrow(forward, rel(r.Type, goGraphProps(r.Properties))))
		b.WriteString(node(p.Nodes[i+1].Labels, goGraphProps(p.Nodes[i+1].Properties)))
	}
	b.WriteByte('>')
	return b.String()
}

// Neo4j renders a value returned by the Neo4j Go driver.
func Neo4j(v any) string {
	switch val := v.(type) {
	case nil:
		return "null"
	case bool:
		return strconv.FormatBool(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case float64:
		return Float(val)
	case string:
		return String(val)
	case dbtype.Node:
		return node(val.Labels, neo4jProps(val.Props))
	case dbtype.Relationship:
		return rel(val.Type, neo4jProps(val.Props))
	case dbtype.Path:
		return neo4jPath(val)
	case []any:
		parts := make([]string, len(val))
		for i, e := range val {
			parts[i] = Neo4j(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		return mapString(neo4jProps(val))
	default:
		return fmt.Sprintf("<%T %v>", v, v)
	}
}

func neo4jProps(m map[string]any) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = Neo4j(v)
	}
	return out
}

func neo4jPath(p dbtype.Path) string {
	if len(p.Nodes) == 0 {
		return "<empty-path>"
	}
	var b strings.Builder
	b.WriteByte('<')
	b.WriteString(node(p.Nodes[0].Labels, neo4jProps(p.Nodes[0].Props)))
	for i, r := range p.Relationships {
		if i+1 >= len(p.Nodes) {
			break
		}
		forward := r.StartElementId == p.Nodes[i].ElementId
		b.WriteString(arrow(forward, rel(r.Type, neo4jProps(r.Props))))
		b.WriteString(node(p.Nodes[i+1].Labels, neo4jProps(p.Nodes[i+1].Props)))
	}
	b.WriteByte('>')
	return b.String()
}

func arrow(forward bool, r string) string {
	if forward {
		return "-" + r + "->"
	}
	return "<-" + r + "-"
}

func node(labels []string, props map[string]string) string {
	ls := append([]string(nil), labels...)
	sort.Strings(ls)
	var b strings.Builder
	b.WriteByte('(')
	for _, l := range ls {
		b.WriteByte(':')
		b.WriteString(l)
	}
	if len(props) > 0 {
		if len(ls) > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(mapString(props))
	}
	b.WriteByte(')')
	return b.String()
}

func rel(typ string, props map[string]string) string {
	var b strings.Builder
	b.WriteString("[:")
	b.WriteString(typ)
	if len(props) > 0 {
		b.WriteByte(' ')
		b.WriteString(mapString(props))
	}
	b.WriteByte(']')
	return b.String()
}

func mapString(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + ": " + m[k]
	}
	return "{" + strings.Join(parts, ", ") + "}"
}
