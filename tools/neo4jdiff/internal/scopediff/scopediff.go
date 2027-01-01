// Package scopediff compares GoGraph, a Neo4j server and the reference evaluator of
// internal/testfw/cyphergen on the statements of its scope profile (rmp #3856).
//
// Each engine holds the same small graphs and is compared with the evaluator over
// its own identities. The three answers decide who is wrong:
//
//   - defect: GoGraph differs from the evaluator and Neo4j does not;
//   - dialect: Neo4j differs and GoGraph does not;
//   - evaluator: both differ, so the evaluator is suspect.
//
// The server may hold other data: every node pattern sent to it carries a label of
// this run, and only nodes with that label are created and deleted.
package scopediff

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
)

// Config is one run.
type Config struct {
	URI, User, Password string
	Seed                uint64
	Statements          int
	Budget              time.Duration
	// ShrinkLimit bounds the statements run to reduce one difference.
	ShrinkLimit int
}

// Report counts the differences by verdict.
type Report struct {
	Compared, Defects, Dialect, Evaluator int
	// Known counts the statements that Neo4j is known to answer otherwise than
	// openCypher 9, by reason.
	Known map[string]int
}

const (
	idNodes = "MATCH (n%s) RETURN n.i, id(n)"
	idRels  = "MATCH (%s)-[r]->() RETURN r.i, id(r)"
)

type runner func(text string) (cols []string, rows [][]any, err error)

// setIDs reads the identities the engine gave to g.
func setIDs(g *cyphergen.ScopeGraph, label string, run runner) error {
	for i, q := range []string{idNodes, idRels} {
		_, rows, err := run(fmt.Sprintf(q, label))
		if err != nil {
			return err
		}
		for _, r := range rows {
			at, ok := r[0].(int64)
			id, ok2 := r[1].(int64)
			if !ok || !ok2 {
				return fmt.Errorf("identity row %v", r)
			}
			if i == 0 {
				g.Nodes[at].ID = uint64(id) //nolint:gosec // G115: an identity is not negative
			} else {
				g.Rels[at].ID = uint64(id) //nolint:gosec // G115: an identity is not negative
			}
		}
	}
	return nil
}

func state(label string, run runner) (*cyphergen.ScopeGraph, error) {
	return cyphergen.ReadScopeState(label, func(text string) ([][]any, error) {
		_, rows, err := run(text)
		return rows, err
	})
}

// goGraph is an in-memory GoGraph engine over one graph.
type goGraph struct{ eng *cypher.Engine }

func drainGoGraph(res *cypher.Result, err error) ([]string, [][]any, error) {
	if err != nil {
		return nil, nil, err
	}
	var rows [][]any
	for res.Next() {
		r := make([]any, len(res.Columns()))
		for i := range r {
			r[i] = cyphergen.FromEngine(res.ValueAt(i))
		}
		rows = append(rows, r)
	}
	return res.Columns(), rows, errors.Join(res.Err(), res.Close())
}

// RunScope implements [cyphergen.ScopeRunner].
func (g goGraph) RunScope(q *cyphergen.ScopeQuery) (cols []string, rows [][]any, g2 *cyphergen.ScopeGraph, err error) {
	ctx := context.Background()
	if !q.Writes() {
		cols, rows, err = drainGoGraph(g.eng.RunAny(ctx, q.String(), nil))
		return cols, rows, nil, err
	}
	tx, err := g.eng.BeginTx(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	defer func() { err = errors.Join(err, tx.Rollback()) }()
	run := func(text string) ([]string, [][]any, error) { return drainGoGraph(tx.ExecAny(text, nil)) }
	if cols, rows, err = run(q.String()); err != nil {
		return nil, nil, nil, err
	}
	g2, err = state("", run)
	return cols, rows, g2, err
}

// neo is a Neo4j server; the graph it is asked about carries label.
type neo struct {
	driver neo4j.DriverWithContext
	label  string
}

func fromNeo(v any) any {
	switch x := v.(type) {
	case neo4j.Node:
		return cyphergen.NodeRef{ID: uint64(x.Id)} //nolint:gosec,staticcheck // the evaluator works on id()
	case neo4j.Relationship:
		return cyphergen.RelRef{ID: uint64(x.Id)} //nolint:gosec,staticcheck // the evaluator works on id()
	case neo4j.Path:
		// The driver lists each node once: the walk is rebuilt from the relationships.
		at := x.Nodes[0].Id                                 //nolint:staticcheck // the evaluator works on id()
		p := cyphergen.PathRef{Nodes: []uint64{uint64(at)}} //nolint:gosec // G115: an identity is not negative
		for _, r := range x.Relationships {
			if at == r.StartId { //nolint:staticcheck // the evaluator works on id()
				at = r.EndId //nolint:staticcheck // the evaluator works on id()
			} else {
				at = r.StartId //nolint:staticcheck // the evaluator works on id()
			}
			p.Rels = append(p.Rels, uint64(r.Id)) //nolint:gosec,staticcheck // the evaluator works on id()
			p.Nodes = append(p.Nodes, uint64(at)) //nolint:gosec // G115: an identity is not negative
		}
		return p
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = fromNeo(e)
		}
		return out
	case neo4j.Duration:
		if x.Months == 0 && x.Seconds == 0 && x.Nanos == 0 { // the scope profile has whole days
			return cyphergen.Other{Kind: "Duration", Text: fmt.Sprintf("P%dD", x.Days)}
		}
		return cyphergen.Other{Kind: "Duration", Text: x.String()}
	case neo4j.Date:
		return cyphergen.Other{Kind: "Date", Text: x.String()}
	case neo4j.LocalTime:
		return cyphergen.Other{Kind: "LocalTime", Text: clock(x.Time(), "")}
	case neo4j.OffsetTime:
		return cyphergen.Other{Kind: "Time", Text: clock(x.Time(), "Z07:00")}
	case neo4j.LocalDateTime:
		return cyphergen.Other{Kind: "LocalDateTime", Text: x.Time().Format("2006-01-02T") + clock(x.Time(), "")}
	case time.Time:
		return cyphergen.Other{Kind: "DateTime", Text: x.Format("2006-01-02T") + clock(x, "Z07:00")}
	}
	return v
}

// clock writes a time as GoGraph does: without seconds that are zero.
func clock(t time.Time, zone string) string {
	if t.Second() == 0 && t.Nanosecond() == 0 {
		return t.Format("15:04" + zone)
	}
	return t.Format("15:04:05.999999999" + zone)
}

// tx runs f in a transaction, which it commits or rolls back.
func (n neo) tx(commit bool, f func(runner) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	session := n.driver.NewSession(ctx, neo4j.SessionConfig{DatabaseName: "neo4j"})
	defer func() { _ = session.Close(ctx) }() // the transaction's own outcome is returned
	tx, err := session.BeginTransaction(ctx)
	if err != nil {
		return err
	}
	err = f(func(text string) ([]string, [][]any, error) {
		res, err := tx.Run(ctx, text, nil)
		if err != nil {
			return nil, nil, err
		}
		cols, err := res.Keys()
		if err != nil {
			return nil, nil, err
		}
		var rows [][]any
		for res.Next(ctx) {
			r := make([]any, len(cols))
			for i, v := range res.Record().Values {
				r[i] = fromNeo(v)
			}
			rows = append(rows, r)
		}
		return cols, rows, res.Err()
	})
	if err == nil && commit {
		return tx.Commit(ctx)
	}
	_ = tx.Rollback(ctx) // a failed statement has already ended the transaction
	return err
}

// RunScope implements [cyphergen.ScopeRunner].
func (n neo) RunScope(q *cyphergen.ScopeQuery) (cols []string, rows [][]any, g2 *cyphergen.ScopeGraph, err error) {
	err = n.tx(false, func(run runner) error {
		var err error
		if cols, rows, err = run(q.LabelledString(n.label)); err != nil || !q.Writes() {
			return err
		}
		g2, err = state(n.label, run)
		return err
	})
	return cols, rows, g2, err
}

func (n neo) remove() error {
	return n.tx(true, func(run runner) error {
		_, _, err := run("MATCH (n:" + n.label + ") DETACH DELETE n")
		return err
	})
}

type pair struct {
	gg       goGraph
	nj       neo
	ggG, njG *cyphergen.ScopeGraph
	graph    *lpg.Graph[string, float64]
}

// open creates the graph on both engines and reads its identities.
func (p *pair) open() error {
	err := p.nj.tx(true, func(run runner) error {
		if _, _, err := run(p.njG.LabelledCreateText(p.nj.label)); err != nil {
			return err
		}
		return setIDs(p.njG, ":"+p.nj.label, run)
	})
	if err != nil {
		return err
	}
	if p.graph, err = lpg.New[string, float64](lpg.Config{}, codec.String(), codec.Float64Weight()); err != nil {
		return err
	}
	p.gg.eng = cypher.NewEngine(p.graph)
	ctx := context.Background()
	if _, _, err := drainGoGraph(p.gg.eng.RunInTxAny(ctx, p.ggG.CreateText(), nil)); err != nil {
		return err
	}
	return setIDs(p.ggG, "", func(text string) ([]string, [][]any, error) {
		return drainGoGraph(p.gg.eng.RunAny(ctx, text, nil))
	})
}

// close removes the graph from the server and closes the engine.
func (p *pair) close() error {
	err := p.nj.remove()
	if p.gg.eng != nil {
		err = errors.Join(err, p.gg.eng.Close(), p.graph.Close())
	}
	return err
}

func (p *pair) verdict(q *cyphergen.ScopeQuery) (name string, gg, nj *cyphergen.ScopeFailure, skipped bool) {
	gg, skipped = cyphergen.CompareScope(q, p.ggG, p.gg)
	if skipped {
		return "", nil, nil, true
	}
	nj, skipped = cyphergen.CompareScope(q, p.njG, p.nj)
	switch {
	case skipped:
		return "", nil, nil, true
	case gg != nil && nj != nil:
		return "evaluator", gg, nj, false
	case gg != nil:
		return "defect", gg, nil, false
	case nj != nil:
		return "dialect", nil, nj, false
	}
	return "", nil, nil, false
}

func kindOf(f *cyphergen.ScopeFailure) string {
	if f == nil {
		return "agrees"
	}
	return f.Kind
}

// Run compares cfg.Statements generated statements and writes each distinct
// difference, reduced, to w.
func Run(cfg *Config, w io.Writer) (rep Report, err error) {
	rep.Known = map[string]int{}
	driver, err := neo4j.NewDriverWithContext(cfg.URI, neo4j.BasicAuth(cfg.User, cfg.Password, ""))
	if err != nil {
		return rep, err
	}
	defer func() { err = errors.Join(err, driver.Close(context.Background())) }()
	graphs := func() []*cyphergen.ScopeGraph {
		return cyphergen.ScopeGraphs(rand.New(rand.NewPCG(cfg.Seed, 1))) //nolint:gosec // a reproducible workload
	}
	var pairs []*pair
	defer func() {
		for _, p := range pairs {
			err = errors.Join(err, p.close())
		}
	}()
	mine := graphs()
	for i, g := range graphs() {
		p := &pair{ggG: mine[i], njG: g, nj: neo{driver: driver, label: fmt.Sprintf("ScopeDiff%X_%d", cfg.Seed, i)}}
		pairs = append(pairs, p)
		if err := p.open(); err != nil {
			return rep, err
		}
	}
	r := rand.New(rand.NewPCG(cfg.Seed, 2)) //nolint:gosec // a reproducible workload
	seen := map[string]bool{}
	deadline := time.Now().Add(cfg.Budget)
	for i := 0; i < cfg.Statements && time.Now().Before(deadline); i++ {
		q := cyphergen.GenScope(r, 1+4*i/(cfg.Statements+1))
		for _, p := range pairs {
			name, gg, nj, skipped := p.verdict(q)
			if skipped {
				continue
			}
			rep.Compared++
			if name == "" {
				continue
			}
			small := q.Shrink(cfg.ShrinkLimit, func(c *cyphergen.ScopeQuery) bool {
				n, g, j, _ := p.verdict(c)
				return n == name && kindOf(g) == kindOf(gg) && kindOf(j) == kindOf(nj)
			})
			if reason := small.Neo4jDiffers(); reason != "" && nj != nil {
				rep.Known[reason]++
				break
			}
			key := name + "/" + small.Skeleton() + "/" + kindOf(gg) + "/" + kindOf(nj)
			if seen[key] {
				break
			}
			seen[key] = true
			_, gg, nj, _ = p.verdict(small)
			want := ""
			show := func(f *cyphergen.ScopeFailure) string {
				if f == nil {
					return "as the evaluator"
				}
				want = f.Want
				return f.Got
			}
			a, b := show(gg), show(nj)
			if _, err := fmt.Fprintf(w, "%s %s\n  graph     %s\n  REPRODUCE %s\n  gograph   %s\n  neo4j     %s\n  evaluator %s\n",
				strings.ToUpper(name), key, p.ggG.CreateText(), small, a, b, want); err != nil {
				return rep, err
			}
			switch name {
			case "defect":
				rep.Defects++
			case "dialect":
				rep.Dialect++
			default:
				rep.Evaluator++
			}
			break
		}
	}
	for _, reason := range slices.Sorted(maps.Keys(rep.Known)) {
		if _, err := fmt.Fprintf(w, "neo4j %s: %d statements\n", reason, rep.Known[reason]); err != nil {
			return rep, err
		}
	}
	_, err = fmt.Fprintf(w, "compared=%d defects=%d dialect=%d evaluator=%d\n", rep.Compared, rep.Defects, rep.Dialect, rep.Evaluator)
	return rep, err
}
