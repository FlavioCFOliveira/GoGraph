package cyphergen

import (
	"cmp"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
)

// Schema is the vocabulary queries are generated against. Every slice is in
// ascending order with no duplicates when built by SchemaOf; a hand-built
// Schema may hold any order. An empty vocabulary is replaced, while generating,
// by a fixed default (labels A and B, relationship type T, an integer property
// key k), so Gen never needs a populated graph.
//
// A Schema is a plain value; Gen and GenInvalid only read it.
type Schema struct {
	// Labels are the node labels.
	Labels []string
	// RelTypes are the relationship types.
	RelTypes []string
	// PropKeys are the property keys of nodes and relationships.
	PropKeys []PropKey
	// Indexes are the declared property indexes; Gen prefers equality
	// predicates on their label and key, so index seeks are planned.
	Indexes []paged.IndexSpec
}

// PropKey is one property key and the value kinds it holds.
type PropKey struct {
	// Name is the key.
	Name string
	// Kinds are the kinds of the values stored under Name, ascending.
	Kinds []value.PropertyKind
	// Samples are values stored under Name, at most [maxSamples]: a predicate over a
	// drawn literal is next to never at the boundary of a stored value, one over a
	// sample or its neighbour is.
	Samples []value.PropertyValue
}

// maxSamples bounds the samples of one key.
const maxSamples = 16

// SchemaOf returns the Schema of model version v: the labels, relationship
// types and property keys of its live nodes and relationships, the kinds of
// the values of each key, and its declared property indexes (a lookup index,
// which has no key, is left out).
func SchemaOf[N comparable, W any](v *model.View[N, W]) Schema {
	labels := map[string]struct{}{}
	types := map[string]struct{}{}
	keys := map[string]map[value.PropertyKind]struct{}{}
	samples := map[string][]value.PropertyValue{}
	addProps := func(props map[string]value.PropertyValue) {
		for k, pv := range props {
			if keys[k] == nil {
				keys[k] = map[value.PropertyKind]struct{}{}
			}
			keys[k][pv.Kind()] = struct{}{}
			if len(samples[k]) < maxSamples {
				samples[k] = append(samples[k], pv)
			}
		}
	}
	for _, id := range v.NodeIDs() {
		n, _ := v.Node(id)
		for _, l := range n.Labels {
			labels[l] = struct{}{}
		}
		addProps(n.Props)
	}
	for _, id := range v.RelIDs() {
		r, _ := v.Rel(id)
		types[r.Type] = struct{}{}
		addProps(r.Props)
	}
	var s Schema
	s.Labels = sortedKeys(labels)
	s.RelTypes = sortedKeys(types)
	for _, k := range sortedKeys(keys) {
		s.PropKeys = append(s.PropKeys, PropKey{Name: k, Kinds: sortedKeys(keys[k]), Samples: samples[k]})
	}
	for _, ix := range v.Indexes() {
		if ix.PropKey != "" {
			s.Indexes = append(s.Indexes, ix)
		}
	}
	slices.SortFunc(s.Indexes, func(a, b paged.IndexSpec) int {
		if c := cmp.Compare(a.Token, b.Token); c != 0 {
			return c
		}
		if c := cmp.Compare(a.PropKey, b.PropKey); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return s
}

// sortedKeys returns the keys of m in ascending order, nil when m is empty.
func sortedKeys[K interface{ ~string | ~uint8 }, V any](m map[K]V) []K {
	if len(m) == 0 {
		return nil
	}
	out := make([]K, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// applyDefaults replaces every empty vocabulary of s by its default.
func (s *Schema) applyDefaults() {
	if len(s.Labels) == 0 {
		s.Labels = []string{"A", "B"}
	}
	if len(s.RelTypes) == 0 {
		s.RelTypes = []string{"T"}
	}
	if len(s.PropKeys) == 0 {
		s.PropKeys = []PropKey{{Name: "k", Kinds: []value.PropertyKind{value.PropInt64}}}
	}
}
