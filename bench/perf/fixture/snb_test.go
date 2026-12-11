package fixture

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestSNBRecordsHoldTheSchema (rmp #3278 F6): the ldbc-snb records keep every
// ldbc node and edge, give each Person the SNB attributes, and hold every
// entity and relationship type the Interactive complex reads traverse, with
// the invariants the queries rely on.
func TestSNBRecordsHoldTheSchema(t *testing.T) {
	t.Parallel()
	s := Spec{Generator: GenLDBCSNB, Nodes: 300, Degree: 4, Seed: 7, Target: Memory}
	nodes, edges := snbRecords(s)
	base := s
	base.Generator = GenLDBC
	bn, be := ldbcRecords(base)

	// The ldbc part is unchanged, apart from the added Person attributes.
	if len(nodes) <= len(bn) || len(edges) <= len(be) {
		t.Fatalf("snb %d nodes, %d edges; ldbc %d, %d", len(nodes), len(edges), len(bn), len(be))
	}
	for i := range bn {
		if nodes[i].Key != bn[i].Key || !slices.Equal(nodes[i].Labels, bn[i].Labels) {
			t.Fatalf("node %d: %s%v, ldbc %s%v", i, nodes[i].Key, nodes[i].Labels, bn[i].Key, bn[i].Labels)
		}
		for k, v := range bn[i].Properties {
			if nodes[i].Properties[k] != v {
				t.Fatalf("node %s property %s changed", bn[i].Key, k)
			}
		}
	}
	for i := range be {
		if edges[i].Src != be[i].Src || edges[i].Dst != be[i].Dst || edges[i].Type != be[i].Type || !maps.Equal(edges[i].Properties, be[i].Properties) {
			t.Fatalf("edge %d differs from the ldbc edge", i)
		}
	}

	labels := map[string]int{}
	byKey := map[string]map[string]lpg.PropertyValue{}
	for _, n := range nodes {
		for _, l := range n.Labels {
			labels[l]++
		}
		byKey[n.Key] = n.Properties
		if slices.Contains(n.Labels, "Person") {
			for _, k := range []string{"id", "firstName", "lastName", "gender", "birthday", "name", "age"} {
				if _, ok := n.Properties[k]; !ok {
					t.Fatalf("Person %s has no %s", n.Key, k)
				}
			}
		}
		if slices.Contains(n.Labels, "Post") {
			_, c := n.Properties["content"]
			_, f := n.Properties["imageFile"]
			if c == f {
				t.Fatalf("Post %s: content %v, imageFile %v; want exactly one", n.Key, c, f)
			}
		}
		if slices.Contains(n.Labels, "Post") != slices.Contains(n.Labels, "Comment") && !slices.Contains(n.Labels, "Message") {
			t.Fatalf("%s is a Post or Comment without the Message label", n.Key)
		}
	}
	sh := SNBShapeOf(s.Nodes)
	for l, want := range map[string]int{"Person": 300, "Country": sh.Countries, "University": sh.Universities, "TagClass": sh.TagClasses, "Tag": sh.Tags, "Forum": sh.Forums} {
		if labels[l] != want {
			t.Errorf("%d %s nodes, want %d", labels[l], l, want)
		}
	}
	if labels["Post"] == 0 || labels["Comment"] == 0 || labels["Message"] != labels["Post"]+labels["Comment"] {
		t.Errorf("Post %d, Comment %d, Message %d", labels["Post"], labels["Comment"], labels["Message"])
	}

	types := map[string]int{}
	creators := map[string]int{}
	date := func(key, prop string) int64 {
		v, _ := byKey[key][prop].Int64()
		return v
	}
	for _, e := range edges {
		types[e.Type]++
		switch e.Type {
		case "HAS_CREATOR":
			creators[e.Src]++
		case "REPLY_OF":
			if !strings.HasPrefix(e.Src, "comment:") || date(e.Src, "creationDate") <= date(e.Dst, "creationDate") {
				t.Fatalf("REPLY_OF %s -> %s: a reply must be a Comment created after its parent", e.Src, e.Dst)
			}
		case "LIKES":
			lc, _ := e.Properties["creationDate"].Int64()
			if lc <= date(e.Dst, "creationDate") {
				t.Fatalf("LIKES %s -> %s precedes the message", e.Src, e.Dst)
			}
		}
	}
	for _, typ := range []string{"KNOWS", "IS_LOCATED_IN", "WORK_AT", "IS_PART_OF", "STUDY_AT", "HAS_INTEREST", "HAS_TYPE", "IS_SUBCLASS_OF",
		"HAS_MEMBER", "CONTAINER_OF", "HAS_CREATOR", "HAS_TAG", "REPLY_OF", "LIKES"} {
		if types[typ] == 0 {
			t.Errorf("no %s relationship", typ)
		}
	}
	if len(creators) != labels["Message"] {
		t.Errorf("%d messages have a creator, %d messages", len(creators), labels["Message"])
	}
	for m, n := range creators {
		if n != 1 {
			t.Fatalf("message %s has %d creators", m, n)
		}
	}
}
