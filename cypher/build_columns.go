package cypher

// build_columns.go — what keeps the physical build linear in the number of
// clauses (rmp #3828).
//
// The build threads ONE column map through the plan: a node adds its columns to
// the map its child left. Three questions used to be answered by reading or
// copying that whole map at every node, which is quadratic over a chain of
// clauses, and each has its answer here:
//
//   - the width of the row, by [buildOpts.columns], which remembers it from one
//     node to the next;
//   - the layout an operator evaluates its rows against, by [columnsRead] and
//     [columnsFor], which keep only the columns the expression can read;
//   - the relationship and path facts one arm of an Apply registers, by
//     [buildOpts.beginArm], which gives the arm maps of its own.
//
// # Sharing
//
// The one map the build writes never leaves the build: an operator receives a map
// made for it alone, and no operator writes the map it receives. Everything in this
// file is state of one build, owned by its goroutine: a plan executed concurrently
// is built once per execution, and the cached logical plan is only read.

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// knownWidth is the row width of the column map the build is at, as [schemaWidth]
// computes it. The zero value knows nothing.
//
// It does not say which map it describes: remembering the map would move the one of
// every Apply arm to the heap. The rules of [buildOpts.enterNode] make the map the
// one its reader holds.
type knownWidth struct {
	known bool
	// entries is len(schema) when the width was noted. It is a second line of
	// defence: a map that gained or lost a name since is measured again.
	entries, width int32
}

// fits reports whether k can describe schema as it is now.
func (k *knownWidth) fits(schema map[string]int) bool {
	return k.known && int(k.entries) == len(schema)
}

// enterNode and leaveNode bracket the build of plan. A width survives them only
// when a node says so: into the node when its parent called
// [buildOpts.handWidth], and out of it when the node itself called
// [buildOpts.noteWidth] or [buildOpts.keepWidth] last. A node that knows nothing
// of widths therefore forgets the width of a map it may have written, and a node
// that asks for one asks right after its child returned, with the map it gave the
// child, or first thing, with the map its parent handed in.
func (b *buildOpts) enterNode() {
	if b == nil {
		return
	}
	if !b.widthHanded {
		b.width = knownWidth{}
	}
	b.widthHanded, b.widthOf = false, nil
}

func (b *buildOpts) leaveNode(plan ir.LogicalPlan) {
	if b != nil && b.widthOf != plan {
		b.width = knownWidth{}
	}
}

// columns returns [schemaWidth] of schema, without reading the map when its width
// is known.
func (b *buildOpts) columns(schema map[string]int) int {
	if b == nil {
		return schemaWidth(schema)
	}
	if !b.width.fits(schema) {
		b.setWidth(schema, schemaWidth(schema))
	}
	return int(b.width.width)
}

func (b *buildOpts) setWidth(schema map[string]int, width int) {
	// A row has far fewer than 2^31 columns: each is a name of the statement.
	b.width = knownWidth{known: true, entries: int32(len(schema)), width: int32(width)}
}

// noteWidth records that plan leaves schema with the given width. It must follow
// the last write plan makes to schema.
func (b *buildOpts) noteWidth(plan ir.LogicalPlan, schema map[string]int, width int) {
	if b != nil {
		b.setWidth(schema, width)
		b.widthOf = plan
	}
}

// keepWidth records that plan has not written the column map since the build of its
// last child returned.
func (b *buildOpts) keepWidth(plan ir.LogicalPlan) {
	if b != nil {
		b.widthOf = plan
	}
}

// handWidth lets the next child built start from the width known now. The caller
// must not have written the column map since that width was known, and must build
// the child next.
func (b *buildOpts) handWidth() {
	if b != nil {
		b.widthHanded = true
	}
}

// pruneColumnsMin is the number of names up to which a layout is kept whole:
// finding the names an expression reads would cost more than it saves.
const pruneColumnsMin = 8

// columnsRead returns the part of schema e can read, or schema itself when schema
// is small or e can read a variable it does not name ([exprVarRefs]). The caller
// must copy the result before it keeps it.
func columnsRead(schema map[string]int, e ast.Expression) map[string]int {
	if len(schema) <= pruneColumnsMin {
		return schema
	}
	return writeEvalRowSchema(schema, e)
}

// columnsFor returns a map of its own with the columns of schema an operator reads:
// those named and those e can read. e may be nil. The map holds every column when
// schema is small or e can read a variable it does not name.
func columnsFor(schema map[string]int, e ast.Expression, names ...string) map[string]int {
	if len(schema) <= pruneColumnsMin {
		return copySchema(schema)
	}
	refs := make(map[string]struct{}, 4)
	if !exprVarRefs(e, refs) {
		return copySchema(schema)
	}
	out := make(map[string]int, len(refs)+len(names))
	for name := range refs {
		if col, ok := schema[name]; ok {
			out[name] = col
		}
	}
	for _, name := range names {
		if col, ok := schema[name]; ok {
			out[name] = col
		}
	}
	return out
}

// armFacts holds the relationship and path facts of the plan around an Apply while
// the Apply's inner arm is built.
type armFacts struct {
	edgeVarMeta  map[string]edgeVarInfo
	pathVarMeta  map[string]pathVarInfo
	pathVarChain map[string]pathChainInfo
	vleRelMeta   map[string]vleRelInfo
	tripletLen   int
}

// beginArm sets the facts registered so far aside and leaves the maps empty for the
// inner arm of a plain Apply. The arm runs on rows of its own and reads none of
// them. The bind plans made so far are resolved first, because they do read them:
// the subtree they belong to is complete.
func (b *buildOpts) beginArm() armFacts {
	if b == nil {
		return armFacts{}
	}
	b.flushBindPlans()
	outer := armFacts{b.edgeVarMeta, b.pathVarMeta, b.pathVarChain, b.vleRelMeta, len(b.expandTripletSeq)}
	b.edgeVarMeta, b.pathVarMeta, b.pathVarChain, b.vleRelMeta = nil, nil, nil, nil
	return outer
}

// endArm resolves the arm's bind plans, moves the columns of the facts the arm
// registered behind the outerWidth columns of the outer row, and adds the facts to
// those set aside by beginArm.
//
// A relationship variable both arms register keeps the rule that preceded this
// function: the direction of the two hops is demoted when they disagree, and the
// arm's columns are not moved.
func (b *buildOpts) endArm(outer armFacts, outerWidth int) {
	if b == nil {
		return
	}
	b.flushBindPlans()
	var both map[string]struct{}
	for name, info := range b.edgeVarMeta {
		prev, again := outer.edgeVarMeta[name]
		if !again {
			continue
		}
		b.edgeVarMeta[name] = demoteRelDirOnDisagreement(&info, &prev)
		if both == nil {
			both = make(map[string]struct{})
		}
		both[name] = struct{}{}
	}
	shiftApplyMetaColumns(b, outerWidth, both, nil, nil, nil, outer.tripletLen)
	b.edgeVarMeta = addFacts(outer.edgeVarMeta, b.edgeVarMeta)
	b.pathVarMeta = addFacts(outer.pathVarMeta, b.pathVarMeta)
	b.pathVarChain = addFacts(outer.pathVarChain, b.pathVarChain)
	b.vleRelMeta = addFacts(outer.vleRelMeta, b.vleRelMeta)
}

// addFacts adds the entries of arm to outer and returns the result; it takes
// ownership of both.
func addFacts[V any](outer, arm map[string]V) map[string]V {
	if len(outer) == 0 {
		return arm
	}
	for name, info := range arm {
		outer[name] = info
	}
	return outer
}
