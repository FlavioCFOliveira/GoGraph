package perf

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
)

type literal = script.Literal

type nodeKind uint8

const (
	nodeTask nodeKind = iota
	nodeControl
	nodeReport
	nodeSeq
)

// unitMixed is the unit of a sequence whose counted tasks declare different
// units, or none: a sum of different units is not a count, so its records
// carry no count (Record.Unit).
const unitMixed = ""

// node is one bound item of a Plan.
type node struct {
	id       int32 // index in Plan.nodes
	kind     nodeKind
	name     string // record Task: canonical invocation or sequence name
	path     string // record Path: ancestor names joined by "/"
	unit     string // record Unit
	disabled bool
	bg       bool // started in the background ("&")
	variable bool // its work legitimately varies per process (Record.Variable)

	// nodeTask, nodeReport
	tt     *TaskType
	params Params
	slot   int // index of the task instance in a worker's slots

	// nodeControl
	control string
	erase   bool

	// nodeSeq
	parallel bool
	noChild  bool
	hasBg    bool
	repeat   script.RepeatKind
	times    int64
	prop     string
	dur      time.Duration // RepeatFor
	stepNs   float64       // pacing: nanoseconds between operation starts; 0 = unpaced
	children []*node
}

// fixture reports whether n is a task whose type is marked Fixture.
func (n *node) fixture() bool { return n.tt != nil && n.tt.Fixture }

// counted reports whether n is a measured item: a task or a sequence.
func (n *node) counted() bool { return n.kind == nodeTask || n.kind == nodeSeq }

// boundProp is a property's per-round values: round r uses vals[r % len].
type boundProp struct {
	spec   ParamSpec
	column string
	texts  []string
	vals   []value
	set    bool // set by the script, not a default
}

// Property is a resolved property of a Plan: its per-round values as written
// (round r uses Values[r % len(Values)]), the report column of a sweep ("" for
// a plain value), and whether the script set it (false: the default).
//
// A Property is plain data, safe for concurrent reads.
type Property struct {
	Name   string   `json:"name"`
	Column string   `json:"column,omitempty"`
	Values []string `json:"values"`
	Set    bool     `json:"set"`
}

// Plan is a script bound to a registry: every task, parameter and property
// resolved and type-checked, ready to run any number of times.
//
// A Plan is immutable and safe for concurrent use: each Engine.Run creates its
// own task instances and RunContext.
type Plan struct {
	name   string
	props  map[string]boundProp
	order  []string // property names: script order, then the defaults sorted
	root   *node
	nslots int
	nodes  []*node // every node, indexed by node.id
}

// Name returns the script name the plan was bound from.
func (p *Plan) Name() string { return p.name }

// Properties returns every resolved property: those the script sets, in
// declaration order, then the defaults, sorted by name.
func (p *Plan) Properties() []Property {
	out := make([]Property, 0, len(p.order))
	for _, name := range p.order {
		bp := p.props[name]
		out = append(out, Property{Name: name, Column: bp.column, Values: slices.Clone(bp.texts), Set: bp.set})
	}
	return out
}

// Bind resolves s against r. It fails, naming the key and listing the known
// names, for an unknown task, parameter or property; for a value of the wrong
// type or out of range, or rejected by the property's Check; for a sweep of a
// NoSweep property; for a property set while the script runs no task of its
// RequiresTask type; for a missing required parameter; for a parallel block
// wider than parallel.max or repeated with ": *"; for a timed or paced
// repetition with a non-positive duration or rate; and for a control or report
// task inside a parallel block or a background item. Every error is a
// *script.Error at the offending position.
func Bind(s *script.Script, r *Registry) (*Plan, error) {
	b := &binder{name: s.Name, reg: r}
	plan := &Plan{name: s.Name, props: make(map[string]boundProp, len(r.props))}
	for _, p := range s.Props {
		spec, ok := r.props[p.Key]
		if !ok {
			return nil, b.errf(p.Pos, ErrUnknownProperty, "unknown property %q; known: %s", p.Key, knownList(r.PropertyNames()))
		}
		texts := []string{p.Value}
		bp := boundProp{spec: spec, set: true}
		if p.Sweep != nil {
			if spec.NoSweep {
				return nil, b.errf(p.Pos, ErrInvalidValue, "property %q holds one value for the whole run; it cannot be swept (run each value as its own process)", p.Key)
			}
			texts, bp.column = p.Sweep.Values, p.Sweep.Column
		}
		bp.texts = slices.Clone(texts)
		for _, t := range texts {
			v, err := parsePlain(spec.Kind, t)
			if err == nil {
				err = checkEngineProp(p.Key, v)
			}
			if err == nil && spec.Check != nil {
				err = spec.Check(t)
			}
			if err != nil {
				return nil, b.errf(p.Pos, ErrInvalidValue, "property %q: %v", p.Key, err)
			}
			bp.vals = append(bp.vals, v)
		}
		plan.props[p.Key] = bp
		plan.order = append(plan.order, p.Key)
	}
	for _, name := range r.PropertyNames() {
		if _, set := plan.props[name]; set {
			continue
		}
		spec := r.props[name]
		v, err := parsePlain(spec.Kind, spec.Default)
		if spec.Default == "" {
			v, err = value{kind: spec.Kind}, nil
		}
		if err != nil {
			return nil, fmt.Errorf("perf: bind %s: property %q default: %w", s.Name, name, err)
		}
		plan.props[name] = boundProp{spec: spec, texts: []string{spec.Default}, vals: []value{v}}
		plan.order = append(plan.order, name)
	}
	b.props = plan.props
	b.maxWidth = math.MaxInt64
	for _, v := range plan.props[PropParallelMax].vals {
		b.maxWidth = min(b.maxWidth, v.i)
	}

	root := &node{kind: nodeSeq, name: "(root)", path: "(root)", repeat: script.RepeatOnce}
	children, err := b.bindNodes(s.Body, "", "", false)
	if err != nil {
		return nil, err
	}
	for _, p := range s.Props {
		spec := r.props[p.Key]
		if spec.RequiresTask != "" && !b.used[spec.RequiresTask] {
			return nil, b.errf(p.Pos, ErrInvalidValue, "property %q is set but the script runs no %s task, which is what applies it", p.Key, spec.RequiresTask)
		}
	}
	root.children = children
	root.hasBg = slices.ContainsFunc(children, func(c *node) bool { return c.bg })
	root.unit = seqUnit(children)
	plan.root = root
	plan.nslots = b.slots
	var number func(n *node)
	number = func(n *node) {
		n.id = int32(len(plan.nodes)) //nolint:gosec // G115: a script has far fewer than 2^31 items
		plan.nodes = append(plan.nodes, n)
		for _, c := range n.children {
			number(c)
		}
	}
	number(root)
	return plan, nil
}

func checkEngineProp(key string, v value) error {
	switch key {
	case PropRecordsMax, PropLatencyEvery, PropLatencyMax, PropSpansMax, PropParallelMax, PropWorkers:
		if v.i < 1 {
			return fmt.Errorf("must be at least 1, got %d", v.i)
		}
	case PropScale:
		if v.s != ScaleTiny && v.s != ScaleSmall && v.s != ScaleLarge {
			return fmt.Errorf("scale %q is not %s, %s or %s", v.s, ScaleTiny, ScaleSmall, ScaleLarge)
		}
	case PropSeed:
		if _, err := strconv.ParseUint(v.s, 10, 64); err != nil {
			return fmt.Errorf("seed %q is not a decimal uint64", v.s)
		}
	}
	return nil
}

type binder struct {
	name     string
	reg      *Registry
	props    map[string]boundProp
	maxWidth int64
	slots    int
	used     map[string]bool // task type names the script binds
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

// bindNodes binds items; block is the path of the innermost enclosing
// parallel block or background item ("" outside any), where run-wide controls,
// report tasks and Serial tasks are forbidden; inVar says whether the items
// lie inside a variable-work item (a background item or a timed sequence).
func (b *binder) bindNodes(items []script.Node, parent, block string, inVar bool) ([]*node, error) {
	out := make([]*node, 0, len(items))
	names := siblingNames(items)
	for _, it := range items {
		var (
			n   *node
			err error
		)
		switch it := it.(type) {
		case *script.Task:
			n, err = b.bindTask(it, parent, block, inVar)
		case *script.Sequence:
			n, err = b.bindSeq(it, names[it], parent, block, inVar)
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

// siblingNames returns the record name of every sequence among items: its
// label, or an automatic name made unique among the siblings' names (labels
// and task invocations included) with a "#k" suffix, k = 2, 3, …, so two
// unlabelled sequences of the same shape never share a record path (audit D4
// of rmp #3284). A disabled item's name keeps its leading "-".
func siblingNames(items []script.Node) map[*script.Sequence]string {
	taken := make(map[string]bool, len(items))
	for _, it := range items {
		switch it := it.(type) {
		case *script.Task:
			taken[taskName(it)] = true
		case *script.Sequence:
			if it.Label != "" {
				taken[disabledPrefix(it.Disabled)+it.Label] = true
			}
		}
	}
	names := make(map[*script.Sequence]string)
	for _, it := range items {
		s, ok := it.(*script.Sequence)
		if !ok {
			continue
		}
		base := disabledPrefix(s.Disabled) + seqName(s)
		if s.Label != "" {
			names[s] = base
			continue
		}
		name := base
		for k := 2; taken[name]; k++ {
			name = base + "#" + strconv.Itoa(k)
		}
		taken[name] = true
		names[s] = name
	}
	return names
}

func disabledPrefix(disabled bool) string {
	if disabled {
		return "-"
	}
	return ""
}

// taskName is the record name of a task: its canonical invocation, with a
// leading "-" when disabled.
func taskName(t *script.Task) string { return disabledPrefix(t.Disabled) + script.FormatTask(t) }

func (b *binder) bindTask(t *script.Task, parent, block string, inVar bool) (*node, error) {
	name := taskName(t)
	n := &node{name: name, path: joinPath(parent, name), disabled: t.Disabled, bg: t.Background, variable: inVar || t.Background}
	if t.Background && block == "" {
		block = n.path
	}
	concurrent := block != ""
	if isControl(t.Name) {
		if concurrent {
			return nil, b.errf(t.Pos, ErrInvalidValue, "control %s cannot run inside a parallel block or a background item: it changes run-wide state", t.Name)
		}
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
	if b.used == nil {
		b.used = make(map[string]bool)
	}
	b.used[t.Name] = true
	if tt.Report && concurrent {
		return nil, b.errf(t.Pos, ErrInvalidValue, "report task %s cannot run inside a parallel block or a background item", t.Name)
	}
	if tt.Serial && concurrent {
		return nil, b.errf(t.Pos, ErrInvalidValue, "task %s is serial: it cannot run inside the parallel block or background item %q", t.Name, block)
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
	n.kind, n.tt, n.params, n.unit = nodeTask, &tt, Params{vals: vals}, tt.Unit
	if tt.Check != nil {
		if err := tt.Check(n.params); err != nil {
			return nil, b.errf(t.Pos, ErrInvalidValue, "task %s: %v", name, err)
		}
	}
	if tt.Report {
		n.kind = nodeReport
	}
	n.slot = b.slots
	b.slots++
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

// seqUnit is the unit shared by every counted task under children, or
// unitMixed.
func seqUnit(children []*node) string {
	unit := ""
	var walk func(ns []*node) bool
	walk = func(ns []*node) bool {
		for _, c := range ns {
			switch c.kind {
			case nodeTask:
				if unit != "" && unit != c.unit {
					return false
				}
				unit = c.unit
			case nodeSeq:
				if !walk(c.children) {
					return false
				}
			}
		}
		return true
	}
	if !walk(children) || unit == "" {
		return unitMixed
	}
	return unit
}

func (b *binder) bindSeq(s *script.Sequence, name, parent, block string, inVar bool) (*node, error) {
	n := &node{
		kind:     nodeSeq,
		name:     name,
		path:     joinPath(parent, name),
		disabled: s.Disabled,
		bg:       s.Background,
		parallel: s.Parallel,
		noChild:  s.NoChildRecords,
		repeat:   s.Repeat.Kind,
		times:    s.Repeat.Times,
		prop:     s.Repeat.Prop,
	}
	switch s.Repeat.Kind {
	case script.RepeatProp:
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
	case script.RepeatFor:
		d, err := s.Repeat.For.Duration()
		if err != nil || d <= 0 {
			return nil, b.errf(s.Pos, ErrInvalidValue, "timed repetition ': %s' must be a positive duration", s.Repeat.For.Text)
		}
		n.dur = d
	case script.RepeatExhaust:
		if s.Parallel {
			return nil, b.errf(s.Pos, ErrInvalidValue, "a parallel block cannot repeat with ': *' (its width would be unbounded); nest '{ … } : *' inside it")
		}
	}
	if r := s.Repeat.Rate; r != nil {
		perSec, err := r.Value.Float()
		if r.PerMinute {
			perSec /= 60
		}
		if err != nil || perSec <= 0 || math.IsInf(perSec, 0) || math.IsNaN(perSec) {
			return nil, b.errf(s.Pos, ErrInvalidValue, "rate %s must be a positive number", r.Value.Text)
		}
		n.stepNs = float64(time.Second) / perSec
	}
	if block == "" && (s.Parallel || s.Background) {
		block = n.path
	}
	// A background item or a timed sequence does work that depends on
	// scheduling and the clock: it, everything beneath it, and every
	// sequence whose outcome sums it are variable.
	inVar = inVar || s.Background || s.Repeat.Kind == script.RepeatFor
	children, err := b.bindNodes(s.Children, n.path, block, inVar)
	if err != nil {
		return nil, err
	}
	n.children = children
	n.variable = inVar || slices.ContainsFunc(children, func(c *node) bool { return c.variable })
	n.hasBg = slices.ContainsFunc(children, func(c *node) bool { return c.bg })
	n.unit = seqUnit(children)
	if s.Repeat.Kind == script.RepeatExhaust && !slices.ContainsFunc(children, func(c *node) bool { return c.counted() && !c.bg }) {
		return nil, b.errf(s.Pos, ErrInvalidValue, "': *' needs a foreground task or sequence to exhaust")
	}
	if s.Parallel {
		if err := b.checkWidth(s, n); err != nil {
			return nil, err
		}
	}
	return n, nil
}

// checkWidth bounds every width a parallel block can take by parallel.max.
func (b *binder) checkWidth(s *script.Sequence, n *node) error {
	k := int64(len(n.children))
	if k == 0 {
		return nil
	}
	var reps []int64
	switch n.repeat {
	case script.RepeatTimes:
		reps = []int64{n.times}
	case script.RepeatProp:
		for _, v := range b.props[n.prop].vals {
			reps = append(reps, v.i)
		}
	default:
		reps = []int64{1}
	}
	for _, r := range reps {
		if r > b.maxWidth/k || r*k > b.maxWidth {
			return b.errf(s.Pos, ErrInvalidValue, "parallel block width %d×%d exceeds %s = %d", r, k, PropParallelMax, b.maxWidth)
		}
	}
	return nil
}
