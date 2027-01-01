package portalbase

import (
	"context"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// discardSink receives a load and writes nothing: the parse task measures the
// source reading and the normalisation alone.
type discardSink struct{}

func (discardSink) node(string, string, []prop) error         { return nil }
func (discardSink) setProps(string, []prop) error             { return nil }
func (discardSink) edge(string, string, string, []prop) error { return nil }

// bulkSink collects a load as fixture records for the paged bulk builder
// (fixture.Publish, store/bulk.Build): the bulk path, whose store is created
// complete or not at all. A repeated node key merges into the first record
// (labels and properties), as the load's setProps calls require.
//
// Not safe for concurrent use.
type bulkSink struct {
	nodes []fixture.Node
	edges []fixture.Edge
	index map[string]int // node key -> position in nodes
}

func newBulkSink(expectNodes int) *bulkSink {
	return &bulkSink{nodes: make([]fixture.Node, 0, expectNodes), index: make(map[string]int, expectNodes)}
}

// props copies ps into a new property map (the records outlive the call).
func props(ps []prop) map[string]lpg.PropertyValue {
	m := make(map[string]lpg.PropertyValue, len(ps))
	for i := range ps {
		m[ps[i].key] = ps[i].v.lpg()
	}
	return m
}

// merge adds label (when not empty) and ps to node id, creating it when new.
func (s *bulkSink) merge(id, label string, ps []prop) {
	i, ok := s.index[id]
	if !ok {
		s.index[id] = len(s.nodes)
		n := fixture.Node{Key: id, Properties: props(ps)}
		if label != "" {
			n.Labels = []string{label}
		}
		s.nodes = append(s.nodes, n)
		return
	}
	n := &s.nodes[i]
	if label != "" && !slices.Contains(n.Labels, label) {
		n.Labels = append(n.Labels, label)
	}
	for j := range ps {
		n.Properties[ps[j].key] = ps[j].v.lpg()
	}
}

func (s *bulkSink) node(id, label string, ps []prop) error {
	s.merge(id, label, ps)
	return nil
}

func (s *bulkSink) setProps(id string, ps []prop) error {
	s.merge(id, "", ps)
	return nil
}

func (s *bulkSink) edge(src, dst, typ string, ps []prop) error {
	// Portal BASE relationships carry no weight (rmp #3308): weight 0.
	s.edges = append(s.edges, fixture.Edge{Src: src, Dst: dst, Type: typ, Properties: props(ps)})
	return nil
}

// txnSink writes a load through the transactional write path of an opened
// store: operations are buffered in a txn.Tx and committed durably every
// batch operations. Each relationship gets a handle minted from the graph, so
// parallel relationships between one pair stay distinct.
//
// Not safe for concurrent use.
type txnSink struct {
	ctx     context.Context //nolint:containedctx // the sink lives for one load call; ctx is that call's context
	st      *txn.Store[string, float64]
	tx      *txn.Tx[string, float64]
	handle  uint64 // last edge handle minted for an OpAddEdgeH
	ops     int
	batch   int
	commits int64
}

func newTxnSink(ctx context.Context, st *txn.Store[string, float64], batch int) (*txnSink, error) {
	tx, err := st.BeginCtx(ctx)
	if err != nil {
		return nil, err
	}
	return &txnSink{ctx: ctx, st: st, tx: tx, batch: batch}, nil
}

func (s *txnSink) maybeCommit() error {
	if s.ops < s.batch {
		return nil
	}
	return s.commit(true)
}

// commit commits the open transaction and, when again is set, opens the next.
func (s *txnSink) commit(again bool) error {
	if err := s.tx.CommitCtx(s.ctx); err != nil {
		return fmt.Errorf("portalbase: commit: %w", err)
	}
	s.commits++
	s.ops = 0
	s.tx = nil
	if !again {
		return nil
	}
	tx, err := s.st.BeginCtx(s.ctx)
	if err != nil {
		return err
	}
	s.tx = tx
	return nil
}

// rollback abandons the open transaction, if any.
func (s *txnSink) rollback() {
	if s.tx != nil {
		_ = s.tx.Rollback() // the load already failed; nothing of this transaction is visible
		s.tx = nil
	}
}

func (s *txnSink) node(id, label string, ps []prop) error {
	if err := s.tx.AddNode(id); err != nil {
		return err
	}
	if err := s.tx.SetNodeLabel(id, label); err != nil {
		return err
	}
	s.ops += 2
	return s.setProps(id, ps)
}

func (s *txnSink) setProps(id string, ps []prop) error {
	for i := range ps {
		if err := s.tx.SetNodeProperty(id, ps[i].key, ps[i].v.lpg()); err != nil {
			return err
		}
	}
	s.ops += len(ps)
	return s.maybeCommit()
}

func (s *txnSink) edge(src, dst, typ string, ps []prop) error {
	// A handle names the relationship within the transaction's op buffer
	// only (store/txn/pagedcommit): a sink-local counter keeps it unique.
	s.handle++
	h := s.handle
	if err := s.tx.AddEdgeWithHandle(src, dst, 0, h); err != nil {
		return err
	}
	if err := s.tx.SetEdgeLabelByHandle(src, dst, h, typ); err != nil {
		return err
	}
	for i := range ps {
		if err := s.tx.SetEdgePropertyByHandle(src, dst, h, ps[i].key, ps[i].v.lpg()); err != nil {
			return err
		}
	}
	s.ops += 2 + len(ps)
	return s.maybeCommit()
}
