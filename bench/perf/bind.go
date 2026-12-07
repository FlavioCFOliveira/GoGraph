package perf

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
)

type literal = script.Literal

type nodeKind uint8

const (
	nodeTask nodeKind = iota
	nodeControl
	nodeSeq
)

// node is one bound item of a Plan.
type node struct {
	kind     nodeKind
	name     string // record Task: canonical invocation or sequence name
	path     string // record Path: ancestor names joined by "/"
	disabled bool

	// nodeTask
	tt     *TaskType
	params Params

	// nodeControl
	control string
	erase   bool

	// nodeSeq
	noChild  bool
	repeat   script.RepeatKind
	times    int64
	prop     string
	children []*node
}

// boundProp is a property's per-round values: round r uses vals[r % len].
type boundProp struct {
	spec   ParamSpec
	column string
	vals   []value
}

// Plan is a script bound to a registry: every task, parameter and property
// resolved and type-checked, ready to run any number of times.
//
// A Plan is immutable and safe for concurrent use: each Engine.Run creates its
// own task instances and RunContext.
type Plan struct {
	name  string
	props map[string]boundProp
	root  *node
}

// Name returns the script name the plan was bound from.
func (p *Plan) Name() string { return p.name }

// Bind resolves s against r. It fails, naming the key and listing the known
// names, for an unknown task, parameter or property; for a value of the wrong
// type or out of range; for a missing required parameter; and, with
// errors.ErrUnsupported, for constructs this engine does not run yet (parallel
// blocks, ": 5s", rates, "&"). Every error is a *script.Error at the offending
// position.
func Bind(s *script.Script, r *Registry) (*Plan, error) {
	b := &binder{name: s.Name, reg: r}
	plan := &Plan{name: s.Name, props: make(map[string]boundProp, len(r.props))}
	for _, p := range s.Props {
		spec, ok := r.props[p.Key]
		if !ok {
			return nil, b.errf(p.Pos, ErrUnknownProperty, "unknown property %q; known: %s", p.Key, knownList(r.PropertyNames()))
		}
		texts := []string{p.Value}
		bp := boundProp{spec: spec}
		if p.Sweep != nil {
			texts, bp.column = p.Sweep.Values, p.Sweep.Column
		}
		for _, t := range texts {
			v, err := parsePlain(spec.Kind, t)
			if err == nil {
				err = checkEngineProp(p.Key, v)
			}
			if err != nil {
				return nil, b.errf(p.Pos, ErrInvalidValue, "property %q: %v", p.Key, err)
			}
			bp.vals = append(bp.vals, v)
		}
		plan.props[p.Key] = bp
	}
	for name, spec := range r.props {
		if _, set := plan.props[name]; set {
			continue
		}
		v, err := parsePlain(spec.Kind, spec.Default)
		if spec.Default == "" {
			v, err = value{kind: spec.Kind}, nil
		}
		if err != nil {
			return nil, fmt.Errorf("perf: bind %s: property %q default: %w", s.Name, name, err)
		}
		plan.props[name] = boundProp{spec: spec, vals: []value{v}}
	}
	b.props = plan.props

	root := &node{kind: nodeSeq, name: "(root)", path: "(root)", repeat: script.RepeatOnce}
	children, err := b.bindNodes(s.Body, "")
	if err != nil {
		return nil, err
	}
	root.children = children
	plan.root = root
	return plan, nil
}

func checkEngineProp(key string, v value) error {
	switch key {
	case PropRecordsMax, PropLatencyEvery:
		if v.i < 1 {
			return fmt.Errorf("must be at least 1, got %d", v.i)
		}
	}
	return nil
}

type binder struct {
	name  string
	reg   *Registry
	props map[string]boundProp
}

func (b *binder) errf(pos script.Pos, sentinel error, format string, args ...any) error {
	return script.Errorf(b.name, pos, sentinel, format, args...)
}

func joinPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}

func (b *binder) bindNodes(items []script.Node, parent string) ([]*node, error) {
	out := make([]*node, 0, len(items))
	for _, it := range items {
		var (
			n   *node
			err error
		)
		switch it := it.(type) {
		case *script.Task:
			n, err = b.bindTask(it, parent)
		case *script.Sequence:
			n, err = b.bindSeq(it, parent)
		default:
			err = fmt.Errorf("perf: bind %s: unknown node type %T", b.name, it)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

func (b *binder) bindTask(t *script.Task, parent string) (*node, error) {
	if t.Background {
		return nil, b.errf(t.Pos, errors.ErrUnsupported, "background task %q ('&') is not supported by the serial engine", t.Name)
	}
	name := script.FormatTask(t)
	n := &node{name: name, path: joinPath(parent, name), disabled: t.Disabled}
	if isControl(t.Name) {
		n.kind, n.control = nodeControl, t.Name
		for _, p := range t.Params {
			if t.Name != ctlResetSystem || p.Key != "erase" {
				return nil, b.errf(p.Pos, ErrUnknownParam, "unknown parameter %q of %s", p.Key, t.Name)
			}
			v, err := parseLiteral(KindBool, p.Value)
			if err != nil {
				return nil, b.errf(p.Pos, ErrInvalidValue, "parameter %q of %s: %v", p.Key, t.Name, err)
			}
			n.erase = v.b
		}
		return n, nil
	}
	tt, ok := b.reg.Lookup(t.Name)
	if !ok {
		return nil, b.errf(t.Pos, ErrUnknownTask, "unknown task %q; known: %s", t.Name, knownList(b.reg.TaskNames()))
	}
	specs := make(map[string]ParamSpec, len(tt.Params))
	for _, s := range tt.Params {
		specs[s.Name] = s
	}
	vals := make(map[string]value, len(tt.Params))
	for _, p := range t.Params {
		spec, ok := specs[p.Key]
		if !ok {
			return nil, b.errf(p.Pos, ErrUnknownParam, "unknown parameter %q of task %q; known: %s",
				p.Key, t.Name, knownList(slices.Sorted(maps.Keys(specs))))
		}
		v, err := parseLiteral(spec.Kind, p.Value)
		if err != nil {
			return nil, b.errf(p.Pos, ErrInvalidValue, "parameter %q of task %q: %v", p.Key, t.Name, err)
		}
		vals[p.Key] = v
	}
	for _, s := range tt.Params {
		if _, set := vals[s.Name]; set {
			continue
		}
		if s.Required {
			return nil, b.errf(t.Pos, ErrInvalidValue, "task %q requires parameter %q", t.Name, s.Name)
		}
		v := value{kind: s.Kind}
		if s.Default != "" {
			v, _ = parsePlain(s.Kind, s.Default) // Register validated the default
		}
		vals[s.Name] = v
	}
	n.kind, n.tt, n.params = nodeTask, &tt, Params{vals: vals}
	return n, nil
}

func seqName(s *script.Sequence) string {
	if s.Label != "" {
		return s.Label
	}
	name := "Seq"
	if s.Parallel {
		name = "Par"
	}
	switch s.Repeat.Kind {
	case script.RepeatTimes:
		name += "_" + strconv.FormatInt(s.Repeat.Times, 10)
	case script.RepeatExhaust:
		name += "_Exhaust"
	case script.RepeatFor:
		name += "_" + s.Repeat.For.Text
	case script.RepeatProp:
		name += "_" + s.Repeat.Prop
	}
	return name
}

func (b *binder) bindSeq(s *script.Sequence, parent string) (*node, error) {
	switch {
	case s.Parallel:
		return nil, b.errf(s.Pos, errors.ErrUnsupported, "parallel sequence '[ ]' is not supported by the serial engine")
	case s.Background:
		return nil, b.errf(s.Pos, errors.ErrUnsupported, "background sequence ('&') is not supported by the serial engine")
	case s.Repeat.Kind == script.RepeatFor:
		return nil, b.errf(s.Pos, errors.ErrUnsupported, "timed repetition ': %s' is not supported by the serial engine", s.Repeat.For.Text)
	case s.Repeat.Rate != nil:
		return nil, b.errf(s.Pos, errors.ErrUnsupported, "rate-paced repetition is not supported by the serial engine")
	}
	name := seqName(s)
	n := &node{
		kind:     nodeSeq,
		name:     name,
		path:     joinPath(parent, name),
		disabled: s.Disabled,
		noChild:  s.NoChildRecords,
		repeat:   s.Repeat.Kind,
		times:    s.Repeat.Times,
		prop:     s.Repeat.Prop,
	}
	if s.Repeat.Kind == script.RepeatProp {
		bp, ok := b.props[s.Repeat.Prop]
		if !ok {
			return nil, b.errf(s.Pos, ErrUnknownProperty, "unknown property %q in repetition; known: %s",
				s.Repeat.Prop, knownList(b.reg.PropertyNames()))
		}
		if bp.spec.Kind != KindInt {
			return nil, b.errf(s.Pos, ErrInvalidValue, "repetition property %q is %s, not int", s.Repeat.Prop, bp.spec.Kind)
		}
		for _, v := range bp.vals {
			if v.i < 0 {
				return nil, b.errf(s.Pos, ErrInvalidValue, "repetition property %q is negative (%d)", s.Repeat.Prop, v.i)
			}
		}
	}
	children, err := b.bindNodes(s.Children, n.path)
	if err != nil {
		return nil, err
	}
	n.children = children
	return n, nil
}
