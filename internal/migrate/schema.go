package migrate

import (
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate/legacylog"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// schema.go — the old store's schema definitions, converted.
//
// The old kinds are the wire tags of store/txn (ConstraintKind 0–2, IndexKind
// 0–5); the paged kinds are numbered as cypher's (index.ConstraintKind 1–3,
// bulk.IndexKind 1–6). Every old constraint is a node constraint (its Label
// names a node label); the relationship index kinds carry the relationship
// type in Label.

// constraintRecords converts the snapshot's constraints.bin definitions.
func constraintRecords(specs []snapshot.ConstraintSpec) []legacylog.ConstraintRecord {
	out := make([]legacylog.ConstraintRecord, len(specs))
	for i, s := range specs {
		out[i] = legacylog.ConstraintRecord{
			Label: s.Label, Property: s.Property, Name: s.Name,
			PropertyType: s.PropertyType, Kind: txn.ConstraintKind(s.Kind),
		}
	}
	return out
}

// indexRecords converts the snapshot's indexdefs.bin definitions.
func indexRecords(specs []snapshot.IndexDefSpec) []legacylog.IndexRecord {
	out := make([]legacylog.IndexRecord, len(specs))
	for i, s := range specs {
		out[i] = legacylog.IndexRecord{Name: s.Name, Label: s.Label, Property: s.Property, Kind: txn.IndexKind(s.Kind)}
	}
	return out
}

// buildConstraints converts the final constraint set for the bulk build.
func buildConstraints(rs []legacylog.ConstraintRecord) ([]bulk.ConstraintDef, error) {
	out := make([]bulk.ConstraintDef, 0, len(rs))
	for _, r := range rs {
		d := bulk.ConstraintDef{Name: r.Name, Token: r.Label, PropKey: r.Property, Entity: index.EntityNode}
		switch r.Kind {
		case txn.ConstraintUnique:
			d.Kind = index.ConstraintUnique
		case txn.ConstraintNotNull:
			d.Kind = index.ConstraintNotNull
		case txn.ConstraintPropertyType:
			d.Kind, d.TypeText = index.ConstraintPropertyType, r.PropertyType
		default:
			return nil, fmt.Errorf("%w: constraint %q of kind %d", ErrSourceInvalid, r.Name, r.Kind)
		}
		out = append(out, d)
	}
	return out, nil
}

// buildIndexes converts the final index set for the bulk build.
func buildIndexes(rs []legacylog.IndexRecord) ([]bulk.IndexDef, error) {
	out := make([]bulk.IndexDef, 0, len(rs))
	for _, r := range rs {
		d := bulk.IndexDef{Name: r.Name, Token: r.Label, PropKey: r.Property}
		switch r.Kind {
		case txn.IndexKindHash:
			d.Kind = bulk.IndexHash
		case txn.IndexKindBTree:
			d.Kind = bulk.IndexRange
		case txn.IndexKindRelHash:
			d.Kind = bulk.IndexRelHash
		case txn.IndexKindRelBTree:
			d.Kind = bulk.IndexRelRange
		case txn.IndexKindRelLookup:
			d.Kind, d.Token, d.PropKey = bulk.IndexRelLookup, "", ""
		case txn.IndexKindBSI:
			d.Kind = bulk.IndexBSI
		default:
			return nil, fmt.Errorf("%w: index %q of kind %d", ErrSourceInvalid, r.Name, r.Kind)
		}
		out = append(out, d)
	}
	return out, nil
}

// maxTrees is the number of indexes and UNIQUE constraints that a paged store holds: each
// has a B+tree of its own. The lookup index of relationship types has none.
const maxTrees = int(btree.MaxTrees) - int(btree.FirstUserTree)

// checkIndexCount refuses a store with more indexes than the new one can hold. The previous
// engine had no limit.
func checkIndexCount(t *TailReport) error {
	n := 0
	for _, r := range t.Indexes {
		if r.Kind != txn.IndexKindRelLookup {
			n++
		}
	}
	for _, r := range t.Constraints {
		if r.Kind == txn.ConstraintUnique {
			n++
		}
	}
	if n <= maxTrees {
		return nil
	}
	return fmt.Errorf("%w: %d indexes and UNIQUE constraints, and the new store holds %d; nothing was converted. "+
		"Open the store with GoGraph v0.19.0, drop at least %d of them, take one checkpoint, then migrate; see docs/migration-v1.md",
		ErrTooManyIndexes, n, maxTrees, n-maxTrees)
}

// violation returns err, of the bulk build or of a commit of the replay, wrapped in
// [ErrConstraintViolated] when it is a violation of one of cons, with what a user needs to
// find it: the names of the constraint, and the key of the node where it is known. c decodes
// the keys of the bulk build.
func violation[N comparable](cons []legacylog.ConstraintRecord, c codec.Codec[N], err error) error {
	var (
		inBuild  *bulk.ConstraintViolationError
		inCommit *index.ConstraintError
		name     string
		who      = "a node"
	)
	switch {
	case errors.As(err, &inBuild):
		name = inBuild.Constraint
		if c != nil && inBuild.Key != nil {
			if key, _, derr := c.Decode(inBuild.Key); derr == nil {
				who = "node " + brief(key)
			}
		}
	case errors.As(err, &inCommit) && inCommit.Constraint != nil:
		name = inCommit.Constraint.Name
		if inCommit.EntityKey != "" {
			who = "node " + inCommit.EntityKey
		}
	default:
		return err
	}
	what := ""
	for _, r := range cons {
		if r.Name != name {
			continue
		}
		on := fmt.Sprintf("(:%s).%s", r.Label, r.Property)
		switch r.Kind {
		case txn.ConstraintNotNull:
			what = fmt.Sprintf("%s has no %s, which it requires", who, on)
		case txn.ConstraintPropertyType:
			what = fmt.Sprintf("%s holds a value in %s that is not of type %s", who, on, r.PropertyType)
		default:
			what = fmt.Sprintf("%s holds a value in %s that another node holds too", who, on)
		}
		break
	}
	return fmt.Errorf("%w: constraint %q: %s; nothing was converted. With GoGraph v0.19.0, correct every such node, or drop the constraint, "+
		"then take one checkpoint, and migrate again; when a later write corrected it already, the checkpoint is enough "+
		"(see docs/migration-v1.md): %w", ErrConstraintViolated, name, what, err)
}

// brief prints a key for an error, cut when it is long.
func brief[N comparable](key N) string {
	const most = 64
	s := fmt.Sprint(key)
	if len(s) > most {
		return fmt.Sprintf("%q... (%d bytes)", s[:most], len(s))
	}
	return fmt.Sprintf("%q", s)
}
