package portalbase

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/bulkimport"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// discardSink receives a load and writes nothing: the parse task measures the
// source reading and the normalisation alone.
type discardSink struct{}

func (discardSink) node(string, string, []prop) error         { return nil }
func (discardSink) setProps(string, []prop) error             { return nil }
func (discardSink) edge(string, string, string, []prop) error { return nil }

// bulkSink writes a load into a bulkimport.Builder: the bulk path, whose
// graph is published as the store's snapshot in one atomic rename.
//
// Not safe for concurrent use.
type bulkSink struct {
	b      *bulkimport.Builder[float64]
	props  map[string]lpg.PropertyValue
	labels [1]string
}

func newBulkSink(expectNodes int) *bulkSink {
	return &bulkSink{
		// Portal BASE relationships carry no weight (rmp #3308).
		b:     bulkimport.New[float64](bulkimport.Options{ExpectNodes: expectNodes, Weightless: true}),
		props: make(map[string]lpg.PropertyValue, 48),
	}
}

func (s *bulkSink) fill(ps []prop) map[string]lpg.PropertyValue {
	clear(s.props)
	for i := range ps {
		s.props[ps[i].key] = ps[i].v.lpg()
	}
	return s.props
}

func (s *bulkSink) node(id, label string, ps []prop) error {
	s.labels[0] = label
	return s.b.AddNode(bulkimport.Node{Key: id, Labels: s.labels[:], Properties: s.fill(ps)})
}

func (s *bulkSink) setProps(id string, ps []prop) error {
	return s.b.AddNode(bulkimport.Node{Key: id, Properties: s.fill(ps)})
}

func (s *bulkSink) edge(src, dst, typ string, ps []prop) error {
	return s.b.AddEdge(bulkimport.Edge[float64]{Src: src, Dst: dst, Type: typ, Properties: s.fill(ps)})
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
	g       *lpg.Graph[string, float64]
	tx      *txn.Tx[string, float64]
	ops     int
	batch   int
	commits int64
}

func newTxnSink(ctx context.Context, st *txn.Store[string, float64], batch int) (*txnSink, error) {
	tx, err := st.BeginCtx(ctx)
	if err != nil {
		return nil, err
	}
	return &txnSink{ctx: ctx, st: st, g: st.Graph(), tx: tx, batch: batch}, nil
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
	h := s.g.NextEdgeHandle()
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
