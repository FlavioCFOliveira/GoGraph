package execution

import (
	"cmp"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// TestIC5GoldenMatchesRecords checks the golden entries of LDBC ic5, at every scale,
// against the answer computed from the records the fixture is built from. No query
// runs: the golden file once held counts of 0 that the engine had returned, and a
// comparison with the engine confirmed them (rmp #3891).
func TestIC5GoldenMatchesRecords(t *testing.T) {
	gf, err := readGolden(DefaultReadGolden)
	if err != nil {
		t.Fatal(err)
	}
	qs, err := loadQueries(DefaultReadQueryDir, DefaultReadQueries)
	if err != nil {
		t.Fatal(err)
	}
	counted := int64(0)
	for _, scale := range []string{ScaleTiny, ScaleSmall, ScaleLarge} {
		nodes, degree, err := scaleSpec(scale)
		if err != nil {
			t.Fatal(err)
		}
		spec := fixture.Spec{Generator: fixture.GenLDBCSNB, Nodes: nodes, Degree: degree, Seed: scriptSeed, Target: fixture.Memory}
		groups := newGroups(t, spec)
		tuples, err := paramTuples(scriptSeed, int64(nodes), maxGoldenReps*len(qs))
		if err != nil {
			t.Fatal(err)
		}
		checked := 0
		for i, tup := range tuples {
			q := qs[i%len(qs)]
			if q.Name != "ic5" && q.Name != "ic5.cypher" {
				continue
			}
			checked++
			params := readParams(tup)
			rows := groups.ic5(int64(params["personId"].(expr.IntegerValue)), int64(params["minDate"].(expr.IntegerValue)))
			want := golden{Rows: int64(len(rows))}
			var r renderer
			for _, row := range rows {
				counted += row.posts
				vals := []expr.Value{expr.StringValue(row.title), expr.IntegerValue(row.posts)}
				want.Digest += mix(r.row(func(j int) expr.Value { return vals[j] }, len(vals)))
			}
			key := goldenKey(spec.Key(), goldenName(q.Name, tup))
			if got, ok := gf.entries[key]; !ok || got != want {
				t.Errorf("%s = %+v (present %v), the records give %+v", key, got, ok, want)
			}
		}
		if checked == 0 {
			t.Errorf("scale %s: no ic5 parameters", scale)
		}
	}
	if counted == 0 {
		t.Error("no post was counted: the check proves nothing")
	}
}

// groups holds the records ic5 reads, by node key.
type groups struct {
	person  map[int64]string    // the key of a Person by its id
	knows   map[string][]string // both directions
	forums  []forumRecord
	creator map[string]string // of a message
}

type forumRecord struct {
	id      int64
	title   string
	joined  map[string]int64 // by member; the last joinDate
	content []string
}

type ic5Row struct {
	id, posts int64
	title     string
}

func newGroups(t *testing.T, s fixture.Spec) *groups {
	t.Helper()
	nodes, edges, err := fixture.Records(s)
	if err != nil {
		t.Fatal(err)
	}
	g := &groups{person: map[int64]string{}, knows: map[string][]string{}, creator: map[string]string{}}
	at := map[string]int{}
	for _, n := range nodes {
		switch n.Labels[0] {
		case "Person":
			id, _ := n.Properties["id"].Int64()
			g.person[id] = n.Key
		case "Forum":
			id, _ := n.Properties["id"].Int64()
			title, _ := n.Properties["title"].String()
			at[n.Key] = len(g.forums)
			g.forums = append(g.forums, forumRecord{id: id, title: title, joined: map[string]int64{}})
		}
	}
	for _, e := range edges {
		switch e.Type {
		case "KNOWS":
			g.knows[e.Src] = append(g.knows[e.Src], e.Dst)
			g.knows[e.Dst] = append(g.knows[e.Dst], e.Src)
		case "HAS_MEMBER":
			date, _ := e.Properties["joinDate"].Int64()
			f := &g.forums[at[e.Src]]
			f.joined[e.Dst] = max(f.joined[e.Dst], date)
		case "CONTAINER_OF":
			f := &g.forums[at[e.Src]]
			f.content = append(f.content, e.Dst)
		case "HAS_CREATOR":
			g.creator[e.Src] = e.Dst
		}
	}
	return g
}

// ic5 returns the answer of LDBC ic5: the forums that a person at one or two KNOWS
// from the given one joined after minDate, with the number of posts those people have
// in each; the 20 with the most posts, then by id.
func (g *groups) ic5(person, minDate int64) []ic5Row {
	start := g.person[person]
	friends := map[string]bool{}
	for _, a := range g.knows[start] {
		friends[a] = true
		for _, b := range g.knows[a] {
			friends[b] = true
		}
	}
	delete(friends, start)
	var out []ic5Row
	for _, f := range g.forums {
		joined := map[string]bool{}
		for member, date := range f.joined {
			if friends[member] && date > minDate {
				joined[member] = true
			}
		}
		if len(joined) == 0 {
			continue
		}
		row := ic5Row{id: f.id, title: f.title}
		for _, post := range f.content {
			if joined[g.creator[post]] {
				row.posts++
			}
		}
		out = append(out, row)
	}
	slices.SortFunc(out, func(x, y ic5Row) int { return cmp.Or(cmp.Compare(y.posts, x.posts), cmp.Compare(x.id, y.id)) })
	return out[:min(len(out), 20)]
}
