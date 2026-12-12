package migrate

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/recovery"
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
func constraintRecords(specs []snapshot.ConstraintSpec) []recovery.ConstraintRecord {
	out := make([]recovery.ConstraintRecord, len(specs))
	for i, s := range specs {
		out[i] = recovery.ConstraintRecord{
			Label: s.Label, Property: s.Property, Name: s.Name,
			PropertyType: s.PropertyType, Kind: txn.ConstraintKind(s.Kind),
		}
	}
	return out
}

// indexRecords converts the snapshot's indexdefs.bin definitions.
func indexRecords(specs []snapshot.IndexDefSpec) []recovery.IndexRecord {
	out := make([]recovery.IndexRecord, len(specs))
	for i, s := range specs {
		out[i] = recovery.IndexRecord{Name: s.Name, Label: s.Label, Property: s.Property, Kind: txn.IndexKind(s.Kind)}
	}
	return out
}

// constraintSpecs converts recovered constraint records to snapshot specs
// (the normalisation's capture).
func constraintSpecs(rs []recovery.ConstraintRecord) []snapshot.ConstraintSpec {
	out := make([]snapshot.ConstraintSpec, len(rs))
	for i, r := range rs {
		out[i] = snapshot.ConstraintSpec{Label: r.Label, Property: r.Property, Name: r.Name, Kind: uint8(r.Kind), PropertyType: r.PropertyType}
	}
	return out
}

// indexSpecs converts recovered index records to snapshot specs.
func indexSpecs(rs []recovery.IndexRecord) []snapshot.IndexDefSpec {
	out := make([]snapshot.IndexDefSpec, len(rs))
	for i, r := range rs {
		out[i] = snapshot.IndexDefSpec{Name: r.Name, Label: r.Label, Property: r.Property, Kind: uint8(r.Kind)}
	}
	return out
}

// buildConstraints converts the final constraint set for the bulk build.
func buildConstraints(rs []recovery.ConstraintRecord) ([]bulk.ConstraintDef, error) {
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
func buildIndexes(rs []recovery.IndexRecord) ([]bulk.IndexDef, error) {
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
