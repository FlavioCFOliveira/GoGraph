package perf

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Engine control names. They are reserved: no TaskType may use them.
const (
	ctlNewRound    = "NewRound"
	ctlResetInputs = "ResetInputs"
	ctlResetSystem = "ResetSystem"
	ctlClearStats  = "ClearStats"
)

// Engine property names. They are reserved: RegisterProperty rejects them.
const (
	// PropRecordsMax bounds the records a run may emit between ClearStats
	// controls (default 1 000 000), so a sink that keeps records keeps bounded
	// memory.
	PropRecordsMax = "records.max"
	// PropLatencyEvery times one direct-child execution in N inside a ">"
	// sequence (default 1: every one), with a per-worker phase.
	PropLatencyEvery = "latency.every"
	// PropLatencyMax bounds the latency samples one '>' execution keeps
	// (default 10 000 000, 8 bytes each): every sample is kept exactly, so a
	// set that would exceed the bound aborts the run with ErrLatencyLimit
	// instead of being approximated. Raise it, or sample with latency.every.
	PropLatencyMax = "latency.max"
	// PropSpansMax bounds the measured intervals (16 bytes each) the run holds
	// at once while it merges the exact union of a parallel block or of a
	// sequence with background items (default 10 000 000). Intervals are
	// merged as they arrive and released once no member can still overlap
	// them, so only work that a slower member may yet cover is held; a run
	// that would exceed the bound aborts with ErrSpanLimit instead of
	// approximating the union.
	PropSpansMax = "spans.max"
	// PropAllocExact enables exact per-record allocation figures (default
	// false): with true, every record of the run's main worker whose window
	// no other benchmark goroutine overlaps carries AllocBytes, AllocObjects
	// and GCCycles read with runtime.ReadMemStats. The reads stop the world
	// and empty the allocation caches, so timings in this mode include the
	// cache refills they cause (Record.AllocMeasured).
	PropAllocExact = "alloc.exact"
	// PropParallelMax bounds the width of every parallel block at bind time
	// (default 4 096), so a script cannot start an unbounded number of
	// goroutines.
	PropParallelMax = "parallel.max"
	// PropWorkers is the conventional width of parallel blocks,
	// "[ … ] : ${workers}" (default 1); a sweep of it runs the published
	// concurrency levels, for example sweep(w: 1, 8, 64, 256, 1024).
	PropWorkers = "workers"
	// PropScale is the conventional workload size shared by task families:
	// tiny, small or large (default small). Each family maps it to its own
	// sizes.
	PropScale = "scale"
	// PropSeed is the run's seed, a uint64 in decimal; RunContext.Seed reads
	// it. It has no default value: a script that needs it must set it.
	PropSeed = "seed"
)

// Values of PropScale.
const (
	ScaleTiny  = "tiny"
	ScaleSmall = "small"
	ScaleLarge = "large"
)

var (
	taskNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	propNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.\-]*$`)
)

// Registry is the explicit set of task types and properties a script may use.
// There is no package-level registry and no init-time registration: whoever
// runs a script builds the registry it binds against.
//
// Register and RegisterProperty must complete before the registry is shared;
// afterwards Lookup, TaskNames, PropertyNames and Bind are safe for concurrent
// use.
type Registry struct {
	types map[string]TaskType
	props map[string]ParamSpec
}

// NewRegistry returns a registry holding the engine properties.
func NewRegistry() *Registry {
	return &Registry{
		types: make(map[string]TaskType),
		props: map[string]ParamSpec{
			PropRecordsMax:   {Name: PropRecordsMax, Kind: KindInt, Default: "1000000", Doc: "maximum records between ClearStats controls"},
			PropLatencyEvery: {Name: PropLatencyEvery, Kind: KindInt, Default: "1", Doc: "time one direct-child execution in N inside a '>' sequence"},
			PropLatencyMax:   {Name: PropLatencyMax, Kind: KindInt, Default: "10000000", Doc: "maximum latency samples one '>' execution keeps; more aborts the run"},
			PropSpansMax:     {Name: PropSpansMax, Kind: KindInt, Default: "10000000", Doc: "maximum measured intervals held for exact union merging; more aborts the run"},
			PropAllocExact:   {Name: PropAllocExact, Kind: KindBool, Default: "false", Doc: "exact per-record allocation figures; perturbs timings"},
			PropParallelMax:  {Name: PropParallelMax, Kind: KindInt, Default: "4096", Doc: "maximum width of a parallel block"},
			PropWorkers:      {Name: PropWorkers, Kind: KindInt, Default: "1", Doc: "width of parallel blocks written '[ … ] : ${workers}'"},
			PropSeed:         {Name: PropSeed, Kind: KindString, Doc: "run seed, a decimal uint64"},
			PropScale:        {Name: PropScale, Kind: KindString, Default: ScaleSmall, Doc: "workload size: tiny, small or large"},
		},
	}
}

func isControl(name string) bool {
	switch name {
	case ctlNewRound, ctlResetInputs, ctlResetSystem, ctlClearStats:
		return true
	}
	return false
}

// Register adds a copy of *tt. It fails for an invalid or reserved name, a
// duplicate, a missing unit or constructor, or a parameter spec whose default
// does not parse.
func (r *Registry) Register(tt *TaskType) error {
	switch {
	case !taskNameRe.MatchString(tt.Name):
		return fmt.Errorf("perf: register: invalid task name %q", tt.Name)
	case isControl(tt.Name):
		return fmt.Errorf("perf: register: %q is an engine control", tt.Name)
	case tt.Unit == "":
		return fmt.Errorf("perf: register: task %q declares no work unit", tt.Name)
	case tt.New == nil:
		return fmt.Errorf("perf: register: task %q has no constructor", tt.Name)
	}
	if _, dup := r.types[tt.Name]; dup {
		return fmt.Errorf("perf: register: task %q registered twice", tt.Name)
	}
	seen := make(map[string]bool, len(tt.Params))
	for _, p := range tt.Params {
		if !taskNameRe.MatchString(p.Name) || seen[p.Name] {
			return fmt.Errorf("perf: register: task %q: invalid or duplicate parameter %q", tt.Name, p.Name)
		}
		seen[p.Name] = true
		if p.Check != nil || p.NoSweep || p.RequiresTask != "" {
			return fmt.Errorf("perf: register: task %q: parameter %q sets a property-only option (Check, NoSweep or RequiresTask)", tt.Name, p.Name)
		}
		if err := checkSpec(&p); err != nil {
			return fmt.Errorf("perf: register: task %q: %w", tt.Name, err)
		}
	}
	c := *tt
	c.Params = slices.Clone(tt.Params)
	c.Expected = slices.Clone(tt.Expected)
	c.Packages = slices.Clone(tt.Packages)
	r.types[tt.Name] = c
	return nil
}

// RegisterProperty declares a property that scripts may set and tasks read
// through the RunContext.
func (r *Registry) RegisterProperty(spec ParamSpec) error { //nolint:gocritic // hugeParam: a by-value spec is the registration API every task family calls; registration runs once per registry
	if !propNameRe.MatchString(spec.Name) {
		return fmt.Errorf("perf: register property: invalid name %q", spec.Name)
	}
	if _, dup := r.props[spec.Name]; dup {
		return fmt.Errorf("perf: register property: %q already declared", spec.Name)
	}
	if err := checkSpec(&spec); err != nil {
		return fmt.Errorf("perf: register property: %w", err)
	}
	if spec.Check != nil && spec.Default != "" {
		if err := spec.Check(spec.Default); err != nil {
			return fmt.Errorf("perf: register property: %q has an invalid default: %w", spec.Name, err)
		}
	}
	if spec.RequiresTask != "" && !taskNameRe.MatchString(spec.RequiresTask) {
		return fmt.Errorf("perf: register property: %q requires an invalid task name %q", spec.Name, spec.RequiresTask)
	}
	r.props[spec.Name] = spec
	return nil
}

func checkSpec(p *ParamSpec) error {
	if p.Kind < KindInt || p.Kind > KindBool {
		return fmt.Errorf("%q has an invalid kind %d", p.Name, p.Kind)
	}
	if p.Default != "" {
		if _, err := parsePlain(p.Kind, p.Default); err != nil {
			return fmt.Errorf("%q has an invalid default: %w", p.Name, err)
		}
	}
	return nil
}

// Lookup returns the task type registered under name.
func (r *Registry) Lookup(name string) (TaskType, bool) {
	tt, ok := r.types[name]
	return tt, ok
}

// Types returns copies of the registered task types, sorted by name.
func (r *Registry) Types() []TaskType {
	out := make([]TaskType, 0, len(r.types))
	for _, n := range slices.Sorted(maps.Keys(r.types)) {
		out = append(out, r.types[n])
	}
	return out
}

// Properties returns the declared property specifications, sorted by name.
func (r *Registry) Properties() []ParamSpec {
	out := make([]ParamSpec, 0, len(r.props))
	for _, n := range r.PropertyNames() {
		out = append(out, r.props[n])
	}
	return out
}

// TaskNames returns the registered task names and the engine controls, sorted.
func (r *Registry) TaskNames() []string {
	names := make([]string, 0, len(r.types)+4)
	for n := range r.types {
		names = append(names, n)
	}
	names = append(names, ctlNewRound, ctlResetInputs, ctlResetSystem, ctlClearStats)
	slices.Sort(names)
	return names
}

// PropertyNames returns the declared property names, sorted.
func (r *Registry) PropertyNames() []string {
	names := make([]string, 0, len(r.props))
	for n := range r.props {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// parsePlain parses a value in plain (header) form.
func parsePlain(kind Kind, text string) (value, error) {
	v := value{kind: kind}
	var err error
	switch kind {
	case KindInt:
		v.i, err = strconv.ParseInt(text, 10, 64)
	case KindFloat:
		v.f, err = strconv.ParseFloat(text, 64)
	case KindDuration:
		v.d, err = time.ParseDuration(text)
	case KindString:
		v.s = text
	case KindBool:
		switch text {
		case "true":
			v.b = true
		case "false":
		default:
			err = fmt.Errorf("%q is not true or false", text)
		}
	default:
		err = fmt.Errorf("invalid kind %d", kind)
	}
	return v, err
}

// parseLiteral converts a script literal to a value of kind, widening an int
// literal to a float.
func parseLiteral(kind Kind, lit literal) (value, error) {
	v := value{kind: kind}
	var err error
	switch {
	case kind == KindFloat && (lit.Kind == KindFloat || lit.Kind == KindInt):
		v.f, err = lit.Float()
	case lit.Kind != kind:
		return v, fmt.Errorf("want %s, got %s %s", kind, lit.Kind, lit.Text)
	case kind == KindInt:
		v.i, err = lit.Int()
	case kind == KindDuration:
		v.d, err = lit.Duration()
	case kind == KindString:
		v.s, err = lit.Str()
	case kind == KindBool:
		v.b, err = lit.Bool()
	}
	return v, err
}

func knownList(names []string) string { return strings.Join(names, ", ") }
