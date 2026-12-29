package ir

import (
	"hash/maphash"
	"math"
	"reflect"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// exprSeed is the seed of every [hasher]: a hash means nothing outside its process.
var exprSeed = maphash.MakeSeed()

// hasher puts a hash together from parts, whose order counts.
type hasher uint64

func (h *hasher) num(x uint64) { *h = hasher((uint64(*h) ^ x) * 0x9E3779B97F4A7C15); *h ^= *h >> 29 }

func (h *hasher) text(s string) { h.num(maphash.String(exprSeed, s)) }

func (h *hasher) texts(ss []string) {
	h.num(uint64(len(ss)))
	for _, s := range ss {
		h.text(s)
	}
}

func (h *hasher) name(s *string) {
	if s != nil {
		h.text(*s)
	}
}

// own adds the kind of n and the names and values it holds itself, not those of its parts.
func (h *hasher) own(n ast.Node) {
	h.text(reflect.TypeOf(n).String())
	switch v := n.(type) {
	case *ast.Variable:
		h.text(v.Name)
	case *ast.Parameter:
		h.text(v.Name)
	case *ast.IntLiteral:
		h.num(uint64(v.Value))
	case *ast.FloatLiteral:
		h.num(math.Float64bits(v.Value + 0)) // 0 and -0 are equal
	case *ast.StringLiteral:
		h.text(v.Value)
	case *ast.BoolLiteral:
		if v.Value {
			h.num(1)
		}
	case *ast.Property:
		h.text(v.Key)
	case *ast.FunctionInvocation:
		h.text(v.Name)
	case *ast.BinaryOp:
		h.text(v.Operator)
	case *ast.UnaryOp:
		h.text(v.Operator)
	case *ast.LabelPredicate:
		h.texts(v.Labels)
	case *ast.MapLiteral:
		h.texts(v.Keys)
	case *ast.ListComprehension:
		h.text(v.Variable)
	case *ast.ReduceExpr:
		h.text(v.AccVar)
		h.text(v.ElemVar)
	case *ast.NodePattern:
		h.name(v.Variable)
		h.texts(v.Labels)
	case *ast.MapProjection:
		for _, it := range v.Items {
			if it != nil {
				h.text(it.Key)
				if it.IsAll {
					h.num(1)
				}
			}
		}
	case *ast.RelationshipPattern:
		h.name(v.Variable)
		h.num(uint64(v.Direction))
		h.texts(v.Types)
	}
}

// hash returns a hash of e that two expressions share when [sameExpr] holds. It hashes each
// expression with parts once, so the parts of a deep one cost no more than the whole.
func (t *columnTable) hash(e ast.Expression) uint64 {
	if e == nil {
		return 0
	}
	if sum, ok := t.hashes[e]; ok {
		return sum
	}
	var h hasher
	parts := func(es ...ast.Expression) {
		h.num(uint64(len(es)))
		for _, x := range es {
			h.num(t.hash(x))
		}
	}
	switch n := e.(type) {
	case *ast.Variable, *ast.Parameter, *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral, *ast.BoolLiteral, *ast.NullLiteral:
		h.own(n)
		return uint64(h)
	case *ast.Property:
		h.own(n)
		parts(n.Receiver)
	case *ast.FunctionInvocation:
		h.own(n)
		parts(n.Args...)
	case *ast.BinaryOp:
		h.own(n)
		parts(n.Left, n.Right)
	case *ast.UnaryOp:
		h.own(n)
		parts(n.Operand)
	case *ast.LabelPredicate:
		h.own(n)
		parts(n.Receiver)
	case *ast.SubscriptExpr:
		h.own(n)
		parts(n.Expr, n.Index)
	case *ast.SliceExpr:
		h.own(n)
		parts(n.Expr, n.From, n.To)
	case *ast.ListLiteral:
		h.own(n)
		parts(n.Elements...)
	case *ast.MapLiteral:
		h.own(n)
		parts(n.Values...)
	case *ast.CaseExpression:
		h.own(n)
		parts(n.Subject, n.ElseExpr)
		for _, alt := range n.Alternatives {
			if alt != nil {
				parts(alt.Condition, alt.Consequent)
			}
		}
	case *ast.ListComprehension:
		h.own(n)
		parts(n.Source, n.Predicate, n.Projection)
	case *ast.ReduceExpr:
		h.own(n)
		parts(n.Init, n.Source, n.Projection)
	case *ast.MapProjection:
		h.own(n)
		parts(n.Subject)
		for _, it := range n.Items {
			if it != nil {
				parts(it.Value)
			}
		}
	default: // a pattern or a subquery
		for x := range ast.Walk(e) {
			h.own(x)
		}
	}
	t.hashes[e] = uint64(h)
	return uint64(h)
}
