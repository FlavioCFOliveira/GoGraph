package cyphertck_test

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"testing"

	"github.com/cucumber/godog"

	"github.com/FlavioCFOliveira/GoGraph/cypher/tck"
)

// step is one statement of a scenario and, for the ones it checks, the rows it
// must return.
type step struct {
	query  string
	want   *table // nil: the rows are not checked
	params map[string]any
}

// table is an expected result.
type table struct {
	cols []string
	rows [][]string // canonical cells (value_test.go)
	// ordered: the rows are in order. bagLists: the elements of a list are not.
	ordered, bagLists bool
}

// scenario is one scenario of the TCK, an outline expanded to one for each row of its
// examples. Its last step is the statement the battery rewrites.
type scenario struct {
	id    string // feature file and name
	decl  string // the same for every row of one outline
	graph string // the statement that builds a named graph
	steps []step
	// excluded says why the scenario takes no part; empty when it does.
	excluded string
}

func (s *scenario) last() *step { return &s.steps[len(s.steps)-1] }

// The two graphs the TCK names, from tck/graphs of openCypher (Apache-2.0).
const (
	treeNodes = "CREATE (a:A {name: 'a'}), (b1:X {name: 'b1'}), (b2:X {name: 'b2'}), (b3:X {name: 'b3'}), (b4:X {name: 'b4'}), " +
		"(c11:X {name: 'c11'}), (c12:%[1]s {name: 'c12'}), (c21:X {name: 'c21'}), (c22:%[1]s {name: 'c22'}), " +
		"(c31:X {name: 'c31'}), (c32:%[1]s {name: 'c32'}), (c41:X {name: 'c41'}), (c42:%[1]s {name: 'c42'}), "
	treeRels = "(a)-[:KNOWS]->(b1), (a)-[:KNOWS]->(b2), (a)-[:FOLLOWS]->(b3), (a)-[:FOLLOWS]->(b4), " +
		"(b1)-[:FRIEND]->(c11), (b1)-[:FRIEND]->(c12), (b2)-[:FRIEND]->(c21), (b2)-[:FRIEND]->(c22), " +
		"(b3)-[:FRIEND]->(c31), (b3)-[:FRIEND]->(c32), (b4)-[:FRIEND]->(c41), (b4)-[:FRIEND]->(c42), " +
		"(b1)-[:FRIEND]->(b2), (b2)-[:FRIEND]->(b3), (b3)-[:FRIEND]->(b4), (b4)-[:FRIEND]->(b1)"
)

// loadScenarios reads every scenario of the TCK. godog parses the feature files and
// expands the outlines; its steps only record what they are given.
func loadScenarios(t *testing.T) []*scenario {
	t.Helper()
	var out []*scenario
	suite := godog.TestSuite{
		Name: "openCypher TCK, read",
		ScenarioInitializer: func(sc *godog.ScenarioContext) {
			s := &scenario{}
			sc.Before(func(ctx context.Context, g *godog.Scenario) (context.Context, error) {
				file := strings.TrimPrefix(g.Uri, "features/")
				s.id = file + " " + g.Name
				if len(g.AstNodeIds) > 0 {
					s.decl = file + "#" + g.AstNodeIds[0]
				}
				out = append(out, s)
				return ctx, nil
			})
			s.record(sc)
		},
		Options: &godog.Options{Format: "progress", Paths: []string{"features"}, FS: tck.FeatureFiles(), Output: io.Discard, NoColors: true, Strict: true},
	}
	if status := suite.Run(); status != 0 {
		t.Fatalf("reading the TCK: godog status %d: a step the battery does not know", status)
	}
	for _, s := range out {
		if s.excluded == "" && (len(s.steps) == 0 || s.last().want == nil) {
			s.excluded = "no expected rows"
		}
	}
	return out
}

func (s *scenario) exclude(why string) {
	if s.excluded == "" {
		s.excluded = why
	}
}

// record registers the steps of the TCK.
func (s *scenario) record(sc *godog.ScenarioContext) {
	var params map[string]any
	on := func(re string, f any) { sc.Step(regexp.MustCompile(re), f) }
	run := func(q *godog.DocString) { s.steps = append(s.steps, step{query: q.Content, params: params}) }
	on(`^(an empty|any) graph$`, func(string) {})
	on(`^the binary-tree-([12]) graph$`, func(n string) {
		s.graph = fmt.Sprintf(treeNodes, map[string]string{"1": "X", "2": "Y"}[n]) + treeRels
	})
	on(`^having executed:$`, func(q *godog.DocString) { run(q); s.last().params = nil })
	on(`^executing (?:control )?query:$`, run)
	on(`^parameters are:$`, func(tab *godog.Table) error {
		params = map[string]any{}
		for _, r := range tab.Rows {
			v, err := parseCell(r.Cells[1].Value)
			if err != nil {
				return err
			}
			params[r.Cells[0].Value] = v
		}
		return nil
	})
	on(`^there exists a procedure `, func(*godog.Table) { s.exclude("a procedure of the TCK") })
	on(`^the result should be empty$`, func() { s.last().want = &table{} })
	on(`^the result should be(, in any order|, in order)?( \(ignoring element order for lists\))?:$`, func(order, lists string, tab *godog.Table) error {
		w := &table{ordered: order == ", in order", bagLists: lists != ""}
		for i, r := range tab.Rows {
			cells := make([]string, len(r.Cells))
			for j, c := range r.Cells {
				if i == 0 {
					cells[j] = c.Value
					continue
				}
				v, err := parseCell(c.Value)
				if err != nil {
					return err
				}
				cells[j] = canon(v, w.bagLists)
			}
			if i == 0 {
				w.cols = cells
			} else {
				w.rows = append(w.rows, cells)
			}
		}
		s.last().want = w
		return nil
	})
	on(`^no side effects$`, func() {})
	on(`^the side effects should be:$`, func(*godog.Table) {})
	on(`^an? \w+ should be raised at `, func() { s.exclude("an expected error") })
}
