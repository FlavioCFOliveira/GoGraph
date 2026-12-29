package exec

// constraint_choke_point_test.go — the structural gate on UNIQUE enforcement
// (rmp #2358).
//
// The motivating property of #2358 is not tidiness: it is that a NEW write site
// cannot silently skip or duplicate constraint enforcement. Semantics alone cannot
// give that property, because nothing in the type system forces a new operator to
// call anything. A source-level assertion can, and this is it.
//
// It is deliberately a test over the package's own source rather than a lint rule,
// so it travels with the code, fails in the same run as everything else, and needs
// no external configuration to stay true.

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestUniqueEnforcement_RecordPropertySetHasNoCaller fails if a write path calls
// RecordPropertySet.
//
// WHY A GATE AND NOT A COMMENT. The eleven calls this replaces were each individually
// harmless-looking — "record what was just written" reads like bookkeeping, not like a
// second acquisition of a mutex that measured 57 % of all lock delay at sixteen
// writers. A reviewer will not catch the twelfth. The gate will.
//
// rmp #2357 verified, site by site, that all eleven former write-path callers had
// already reserved the identical (labels, prop, value).
func TestUniqueEnforcement_RecordPropertySetHasNoCaller(t *testing.T) {
	offenders := map[string]int{}
	for _, path := range packageGoFiles(t) {
		base := filepath.Base(path)
		if strings.HasSuffix(base, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path) //nolint:gosec // a fixed set of files in this package
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		body := string(src)
		// The declaration itself lives in constraints.go and is not a call.
		body = strings.ReplaceAll(body, "func (r *ConstraintRegistry) RecordPropertySet(", "")
		if n := strings.Count(body, "RecordPropertySet("); n > 0 {
			offenders[base] = n
		}
	}
	// Comments naming the function are fine and are expected — the doc comment on
	// RecordPropertySet explains the rule — so only files with a CALL count.
	delete(offenders, "constraints.go")
	if len(offenders) != 0 {
		t.Errorf("RecordPropertySet is called: %v\n"+
			"A write path must reserve through ReserveSetProperty and nothing else: the "+
			"reserve already inserts the value, so a following RecordPropertySet is an "+
			"idempotent no-op that takes the registry's write lock a second time. See rmp "+
			"#2357.", offenders)
	}
}

// labelEnforcementAllowedFile is the ONE file permitted to call
// [reserveLabelUnique] / [releaseLabelUnique].
//
// It holds them and the two exported entry points the mutator adapters call
// ([EnforceUniqueOnLabelSet], [EnforceUniqueOnLabelRemove]). Everywhere else, a
// call means an operator is enforcing on its own behalf — which is the design
// rmp #2358 replaced, and the one that let rmp #2352 happen twice.
const labelEnforcementAllowedFile = "label_constraints.go"

// TestUniqueEnforcement_LabelPathGoesThroughTheChokePoint fails if an operator
// enforces UNIQUE on a label write itself instead of letting the mutator do it.
//
// THIS IS THE GATE THAT CARRIES THE TASK'S MOTIVATING PROPERTY, and it is worth
// being precise about what it does and does not give.
//
// What it gives: an operator CANNOT reach the graph except through
// [GraphMutator], and the adapters that implement it enforce inside their own
// SetNodeLabel / RemoveNodeLabel. So a new label-write site gets enforcement
// whether or not its author knew the constraint machinery exists. This gate keeps
// the other half true — that no site ALSO enforces on its own, which would reserve
// twice for a value only one release will give back.
//
// Note which direction is dangerous, because rmp #2358's own description had it
// only half right. [ConstraintRegistry.ReleasePropertyValue] is a `delete` from a
// set, so a duplicate RELEASE is idempotent and harmless. A duplicate RESERVE is
// not: two reserves put ONE entry in the set, and the first release frees it while
// a second node still holds the value. So this gate is about the reserve side.
//
// What it does not give: it cannot see a site that writes a label through some
// future API that bypasses [GraphMutator]. There is no such API today, and adding
// one is the change that would have to defeat this deliberately.
func TestUniqueEnforcement_LabelPathGoesThroughTheChokePoint(t *testing.T) {
	offenders := map[string][]string{}
	for _, path := range packageGoFiles(t) {
		base := filepath.Base(path)
		if base == labelEnforcementAllowedFile || strings.HasSuffix(base, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path) //nolint:gosec // a fixed set of files in this package
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		body := string(src)
		for _, fn := range []string{"reserveLabelUnique(", "releaseLabelUnique("} {
			if strings.Contains(body, fn) {
				offenders[base] = append(offenders[base], strings.TrimSuffix(fn, "("))
			}
		}
	}
	if len(offenders) != 0 {
		t.Errorf("label UNIQUE enforcement is called outside %s: %v\n"+
			"A label write enforces inside the mutator adapter's SetNodeLabel / "+
			"RemoveNodeLabel, through EnforceUniqueOnLabelSet / EnforceUniqueOnLabelRemove. "+
			"An operator that also enforces reserves the value TWICE, and one release then "+
			"frees it while a second node still holds it. See rmp #2358.",
			labelEnforcementAllowedFile, offenders)
	}
}

// TestUniqueEnforcement_PropertyPathGoesThroughTheChokePoint is the property half
// of the gate above, and it is the one that covers the twenty-six sites rmp #2358
// moved.
//
// ReserveSetProperty / ReleasePropertyValue are the registry's primitives. The two
// files below are their declaration site and the enforcement entry points the
// mutator adapters call; anywhere else, a call means an operator is enforcing on its
// own behalf again — which is exactly the arrangement that let a value be reserved
// TWICE, once by the operator and once by the adapter, leaving one release to free
// it while a second node still held it.
func TestUniqueEnforcement_PropertyPathGoesThroughTheChokePoint(t *testing.T) {
	allowed := map[string]bool{
		"constraints.go":       true, // declares ReserveSetProperty and ReleasePropertyValue
		"label_constraints.go": true, // the four Enforce* entry points
	}
	offenders := map[string][]string{}
	for _, path := range packageGoFiles(t) {
		base := filepath.Base(path)
		if allowed[base] || strings.HasSuffix(base, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path) //nolint:gosec // a fixed set of files in this package
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		body := string(src)
		for _, fn := range []string{".ReserveSetProperty(", ".ReleasePropertyValue("} {
			if strings.Contains(body, fn) {
				offenders[base] = append(offenders[base], strings.Trim(fn, ".("))
			}
		}
	}
	if len(offenders) != 0 {
		t.Errorf("property UNIQUE enforcement is called outside %v: %v\n"+
			"A property write enforces inside the mutator adapter's SetNodeProperty / "+
			"DelNodeProperty, through EnforceUniqueOnPropertySet / "+
			"EnforceUniqueOnPropertyDelete. An operator that also enforces reserves the "+
			"value TWICE, and one release then frees it while a second node still holds "+
			"it. See rmp #2358.", keysOf(allowed), offenders)
	}
}

// keysOf returns the allowlist's file names, for the failure message.
func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// packageGoFiles lists this package's non-generated .go files.
func packageGoFiles(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		out = append(out, e.Name())
	}
	if len(out) < 10 {
		t.Fatalf("only %d .go files found in this package; the gate is reading the wrong "+
			"directory and would pass vacuously", len(out))
	}
	return out
}
