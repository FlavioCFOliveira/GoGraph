package ir

import "slices"

// FirstVars gives the first variables of the operators of one plan. [LogicalPlan.Vars]
// walks the whole input of an operator, so a rendering that asks every operator for them
// takes time and memory with the square of the plan; FirstVars computes each operator
// once, from its children.
//
// It must not be copied after its first use, and is not safe for concurrent use.
type FirstVars struct {
	// Most is the most variables Of returns.
	Most int

	known map[LogicalPlan][]string
}

// Of returns the first Most variables of p, in the order of its Vars. The caller must not
// change them.
func (f *FirstVars) Of(p LogicalPlan) []string {
	var from, more LogicalPlan // the inputs whose variables p passes on
	var own []string
	switch n := p.(type) {
	case nil:
		return nil
	case *Apply:
		from, more = n.Outer, n.Inner
	case *CorrelatedApply:
		from, more = n.Outer, n.Inner
	case *OptionalApply:
		from, more = n.Outer, n.Inner
	case *RollUpApply:
		from, own = n.Outer, []string{n.CollectVar}
	case *SemiApply:
		from = n.Outer
	case *AntiSemiApply:
		from = n.Outer
	case *Selection:
		from = n.Child
	case *Eager:
		from = n.Child
	case *EntityCheck:
		from = n.Child
	case *Sort:
		from = n.Child
	case *Top:
		from = n.Child
	case *Limit:
		from = n.Child
	case *Skip:
		from = n.Child
	case *Distinct:
		from = n.Child
	default:
		vars := p.Vars()
		return vars[:min(len(vars), f.Most)]
	}
	if vars, ok := f.known[p]; ok {
		return vars
	}
	vars := f.join(f.join(f.Of(from), f.Of(more)), own)
	if f.known == nil {
		f.known = make(map[LogicalPlan][]string)
	}
	f.known[p] = vars
	return vars
}

// join returns the first Most distinct variables of a and then b. It returns a itself when
// b adds nothing, so that the operators of a chain share one list.
func (f *FirstVars) join(a, b []string) []string {
	joined := a
	for _, name := range b {
		if len(joined) >= f.Most {
			break
		}
		if !slices.Contains(joined, name) {
			joined = append(joined[:len(joined):len(joined)], name)
		}
	}
	return joined
}
