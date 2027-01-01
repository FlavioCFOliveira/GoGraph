// Package target runs one Cypher statement against one database and returns
// its outcome in canonical form.
//
// # Responsibility
//
// target owns the two database adapters — GoGraph in process and Neo4j over
// Bolt — and their reset between statement sequences. It does not generate
// statements and does not compare outcomes.
//
// # Concurrency
//
// A [GoGraph] or [Neo4j] value is NOT safe for concurrent use: the harness
// drives each from one goroutine.
package target

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/canon"
)

// Outcome is one statement's result on one database. Rows are canonical row
// strings ([canon]), sorted, so two Outcomes compare as multisets.
type Outcome struct {
	Err      error
	Columns  []string
	Rows     []string
	TimedOut bool
	// Panicked reports a GoGraph statement that ended in cypher.ErrInternalPanic.
	Panicked bool
}

// ErrorText returns the error message, or "" when the statement succeeded.
func (o Outcome) ErrorText() string {
	if o.Err == nil {
		return ""
	}
	return o.Err.Error()
}

func joinRow(vals []string) string { return strings.Join(vals, " | ") }

// GoGraph is the in-process GoGraph adapter.
type GoGraph struct {
	eng  *cypher.Engine
	sess *cypher.Session
}

// NewGoGraph returns a GoGraph adapter over an empty in-memory graph.
func NewGoGraph() (*GoGraph, error) {
	g := &GoGraph{}
	if err := g.reset(); err != nil {
		return nil, err
	}
	return g, nil
}

// reset replaces the engine with one over an empty graph. On error the
// previous engine is left in place.
func (g *GoGraph) reset() error {
	gr, err := lpg.New[string, float64](lpg.Config{}, codec.String(), codec.Float64Weight())
	if err != nil {
		return fmt.Errorf("create graph: %w", err)
	}
	if g.eng != nil {
		_ = g.eng.Close() // a closed in-memory engine holds nothing worth an error path
	}
	g.eng = cypher.NewEngine(gr)
	g.sess = g.eng.NewSession()
	return nil
}

// Reset replaces the graph with an empty one.
func (g *GoGraph) Reset(context.Context) error { return g.reset() }

// Close releases the engine.
func (g *GoGraph) Close() error { return g.eng.Close() }

// Run executes stmt through Session.RunAny, the autocommit path the Bolt
// server uses, bounded by timeout.
func (g *GoGraph) Run(ctx context.Context, stmt string, timeout time.Duration) Outcome {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := g.sess.RunAny(ctx, stmt, nil)
	if err != nil {
		return goGraphFailure(ctx, err)
	}
	cols := res.Columns()
	var rows []string
	for res.Next() {
		vals := make([]string, len(cols))
		for i := range cols {
			vals[i] = canon.GoGraph(res.ValueAt(i))
		}
		rows = append(rows, joinRow(vals))
	}
	// Close always runs: it commits or rolls back the write and releases the
	// operator tree. An iteration error outranks a Close error.
	nextErr, closeErr := res.Err(), res.Close()
	if err := errors.Join(nextErr, closeErr); err != nil {
		return goGraphFailure(ctx, err)
	}
	sort.Strings(rows)
	return Outcome{Columns: cols, Rows: rows}
}

func goGraphFailure(ctx context.Context, err error) Outcome {
	return Outcome{
		Err:      err,
		TimedOut: errors.Is(ctx.Err(), context.DeadlineExceeded),
		Panicked: errors.Is(err, cypher.ErrInternalPanic),
	}
}

// Neo4j is the Bolt adapter for a reference Neo4j server.
type Neo4j struct {
	driver neo4j.DriverWithContext
}

// NewNeo4j connects to uri with basic auth and verifies connectivity.
func NewNeo4j(ctx context.Context, uri, user, password string) (*Neo4j, error) {
	d, err := neo4j.NewDriverWithContext(uri, neo4j.BasicAuth(user, password, ""))
	if err != nil {
		return nil, fmt.Errorf("neo4j driver: %w", err)
	}
	if err := d.VerifyConnectivity(ctx); err != nil {
		_ = d.Close(ctx) // the connectivity error is the one worth reporting
		return nil, fmt.Errorf("neo4j connectivity: %w", err)
	}
	return &Neo4j{driver: d}, nil
}

// Close closes the driver.
func (n *Neo4j) Close(ctx context.Context) error { return n.driver.Close(ctx) }

// ServerVersion returns the server agent string, e.g. "Neo4j/5.26.34".
func (n *Neo4j) ServerVersion(ctx context.Context) (string, error) {
	info, err := n.driver.GetServerInfo(ctx)
	if err != nil {
		return "", err
	}
	return info.Agent(), nil
}

// Reset deletes every node and relationship.
func (n *Neo4j) Reset(ctx context.Context) error {
	_, err := neo4j.ExecuteQuery(ctx, n.driver, "MATCH (n) DETACH DELETE n", nil, neo4j.EagerResultTransformer)
	return err
}

// Run executes stmt in one managed write transaction bounded by timeout.
func (n *Neo4j) Run(ctx context.Context, stmt string, timeout time.Duration) Outcome {
	sess := n.driver.NewSession(ctx, neo4j.SessionConfig{AccessMode: neo4j.AccessModeWrite})
	defer func() { _ = sess.Close(ctx) }() // session close carries no result
	var out Outcome
	_, err := sess.ExecuteWrite(ctx, func(tx neo4j.ManagedTransaction) (any, error) {
		out = Outcome{}
		res, err := tx.Run(ctx, stmt, nil)
		if err != nil {
			return nil, err
		}
		keys, err := res.Keys()
		if err != nil {
			return nil, err
		}
		out.Columns = keys
		for res.Next(ctx) {
			rec := res.Record()
			vals := make([]string, len(rec.Values))
			for i, v := range rec.Values {
				vals[i] = canon.Neo4j(v)
			}
			out.Rows = append(out.Rows, joinRow(vals))
		}
		return nil, res.Err()
	}, neo4j.WithTxTimeout(timeout))
	if err != nil {
		var ne *neo4j.Neo4jError
		timedOut := errors.As(err, &ne) && strings.Contains(ne.Code, "TransactionTimedOut")
		return Outcome{Err: err, TimedOut: timedOut}
	}
	sort.Strings(out.Rows)
	return out
}

// SchemaRow is one (key, value) property observation used to rebuild the
// generator's schema.
type SchemaRow struct {
	Value any
	Key   string
}

// Snapshot is the database state the generator needs: labels, relationship
// types and observed property values.
type Snapshot struct {
	NodeLabels []string
	RelTypes   []string
	Properties []SchemaRow
}

// Snapshot reads the current labels, relationship types and a bounded sample
// of property values. It uses no APOC procedure, so it runs on a plain
// Community image.
func (n *Neo4j) Snapshot(ctx context.Context) (Snapshot, error) {
	var s Snapshot
	q := func(stmt string) (*neo4j.EagerResult, error) {
		return neo4j.ExecuteQuery(ctx, n.driver, stmt, nil, neo4j.EagerResultTransformer)
	}
	r, err := q("MATCH (n) UNWIND labels(n) AS l RETURN DISTINCT l ORDER BY l")
	if err != nil {
		return s, err
	}
	for _, rec := range r.Records {
		s.NodeLabels = append(s.NodeLabels, rec.Values[0].(string)) //nolint:forcetypeassert // labels(n) yields strings by definition
	}
	r, err = q("MATCH ()-[m]->() RETURN DISTINCT type(m) AS t ORDER BY t")
	if err != nil {
		return s, err
	}
	for _, rec := range r.Records {
		s.RelTypes = append(s.RelTypes, rec.Values[0].(string)) //nolint:forcetypeassert // type(m) yields a string by definition
	}
	r, err = q(`MATCH (n) UNWIND keys(n) AS k WITH DISTINCT k, n[k] AS v RETURN k, v ORDER BY k LIMIT 200
UNION
MATCH ()-[m]->() UNWIND keys(m) AS k WITH DISTINCT k, m[k] AS v RETURN k, v ORDER BY k LIMIT 200`)
	if err != nil {
		return s, err
	}
	for _, rec := range r.Records {
		s.Properties = append(s.Properties, SchemaRow{Key: rec.Values[0].(string), Value: rec.Values[1]}) //nolint:forcetypeassert // keys() yields strings by definition
	}
	return s, nil
}
