package portalbase

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
)

// Pipeline bounds. A decode unit holds at most decodeDepth chunks of
// decodeBatch records in flight; the writer at most writeDepth batches of
// writeBatch operations (rmp #3301 measured 4 decoders and these depths).
const (
	// DefaultDecoders is PropDecoders' default.
	DefaultDecoders = 4
	// MaxDecoders is the largest PropDecoders value.
	MaxDecoders = 64
	decodeBatch = 256
	decodeDepth = 16
	writeBatch  = 1024
	writeDepth  = 16
)

// checkDecoders validates a PropDecoders value in plain form.
func checkDecoders(s string) error {
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > MaxDecoders {
		return fmt.Errorf("portalbase: %s: %q is not an integer 0–%d", PropDecoders, s, MaxDecoders)
	}
	return nil
}

// recSource yields one source unit: its xlsx side first (head), then the
// records of its JSON array (next, io.EOF after the last one).
type recSource[H, R any] interface {
	head() (H, error)
	next() (*R, error)
	close()
}

// unitDecoder reads one source unit. readHead reads the xlsx side; the JSON
// array is opened after it, as the sequential reading order requires. It uses
// only immutable inputs, so it may run on any goroutine.
type unitDecoder[H, R any] struct {
	readHead func() (H, error)
	path     string
	name     string
	zipped   bool
}

// inlineSource decodes a unit on the calling goroutine (decoders = 0).
//
// Not safe for concurrent use.
type inlineSource[H, R any] struct {
	d unitDecoder[H, R]
	a *jsonArray
}

func (s *inlineSource[H, R]) head() (H, error) {
	h, err := s.d.readHead()
	if err != nil {
		return h, err
	}
	a, err := openJSONArray(s.d.path, s.d.name, s.d.zipped)
	if err != nil {
		return h, err
	}
	s.a = a
	return h, nil
}

func (s *inlineSource[H, R]) next() (*R, error) {
	r := new(R)
	if err := s.a.next(r); err != nil {
		return nil, err
	}
	return r, nil
}

func (s *inlineSource[H, R]) close() {
	if s.a != nil {
		_ = s.a.Close() // read-only
		s.a = nil
	}
}

// chunk is one message of a decoded unit: the head first, then record
// batches, then either end or err. A channel closed before end or err means
// the pipeline was cancelled.
type chunk[H, R any] struct {
	head H
	recs []R
	err  error
	end  bool
}

// produce decodes the unit into out and closes it; it returns early, without
// a terminal chunk, when ctx is cancelled.
func (d unitDecoder[H, R]) produce(ctx context.Context, out chan<- chunk[H, R]) {
	defer close(out)
	if ctx.Err() != nil {
		return
	}
	send := func(c chunk[H, R]) bool {
		select {
		case out <- c:
			return true
		case <-ctx.Done():
			return false
		}
	}
	h, err := d.readHead()
	if err != nil {
		send(chunk[H, R]{err: err})
		return
	}
	if !send(chunk[H, R]{head: h}) {
		return
	}
	a, err := openJSONArray(d.path, d.name, d.zipped)
	if err != nil {
		send(chunk[H, R]{err: err})
		return
	}
	defer func() { _ = a.Close() }() // read-only
	recs := make([]R, 0, decodeBatch)
	var zero R
	for {
		recs = append(recs, zero)
		if err := a.next(&recs[len(recs)-1]); err != nil {
			recs = recs[:len(recs)-1]
			if len(recs) > 0 && !send(chunk[H, R]{recs: recs}) {
				return
			}
			if errors.Is(err, io.EOF) {
				send(chunk[H, R]{end: true})
			} else {
				send(chunk[H, R]{err: err})
			}
			return
		}
		if len(recs) == decodeBatch {
			if !send(chunk[H, R]{recs: recs}) {
				return
			}
			recs = make([]R, 0, decodeBatch)
		}
	}
}

// chanSource consumes a unit decoded by a pipeline worker.
//
// Not safe for concurrent use.
type chanSource[H, R any] struct {
	ctx context.Context //nolint:containedctx // the source lives for one load call; ctx is that call's context
	ch  <-chan chunk[H, R]
	cur []R
	i   int
	eof bool
}

// recv returns the next chunk; a channel closed early means cancellation.
func (s *chanSource[H, R]) recv() (chunk[H, R], error) {
	c, ok := <-s.ch
	if !ok {
		if err := s.ctx.Err(); err != nil {
			return c, err
		}
		return c, context.Canceled
	}
	return c, c.err
}

func (s *chanSource[H, R]) head() (H, error) {
	c, err := s.recv()
	return c.head, err
}

func (s *chanSource[H, R]) next() (*R, error) {
	for s.i >= len(s.cur) {
		if s.eof {
			return nil, io.EOF
		}
		c, err := s.recv()
		if err != nil {
			return nil, err
		}
		if c.end {
			s.eof, s.cur, s.i = true, nil, 0
			return nil, io.EOF
		}
		s.cur, s.i = c.recs, 0
	}
	r := &s.cur[s.i]
	s.i++
	return r, nil
}

func (s *chanSource[H, R]) close() {}

// pipeline runs the decode workers of one load. Workers take units in
// emission order, so the unit the loader waits for always has a worker: every
// unit before it has been taken already.
//
// Not safe for concurrent use; the workers it owns end before stop returns.
type pipeline struct {
	ctx  context.Context //nolint:containedctx // the pipeline lives for one load call
	jobs []func(context.Context)
	wg   sync.WaitGroup
}

// addUnit returns the source of d: an inline source when p is nil, else a
// channel source fed by a worker once start runs.
func addUnit[H, R any](p *pipeline, d unitDecoder[H, R]) recSource[H, R] {
	if p == nil {
		return &inlineSource[H, R]{d: d}
	}
	ch := make(chan chunk[H, R], decodeDepth)
	p.jobs = append(p.jobs, func(ctx context.Context) { d.produce(ctx, ch) })
	return &chanSource[H, R]{ctx: p.ctx, ch: ch}
}

// start launches min(workers, units) workers over the registered units.
func (p *pipeline) start(workers int) {
	queue := make(chan func(context.Context), len(p.jobs))
	for _, j := range p.jobs {
		queue <- j
	}
	close(queue)
	workers = min(workers, len(p.jobs))
	p.wg.Add(workers)
	for range workers {
		go func() {
			defer p.wg.Done()
			for job := range queue {
				job(p.ctx) // a cancelled job closes its channel at once
			}
		}()
	}
}

// wait blocks until every worker has ended; p.ctx must be cancelled or every
// unit consumed first.
func (p *pipeline) wait() { p.wg.Wait() }

// ---- writer ----------------------------------------------------------------

type opKind uint8

const (
	opNode opKind = iota
	opSetProps
	opEdge
)

// sinkOp is one graph write: node(a, b), setProps(a), edge(a, b, c).
type sinkOp struct {
	kind    opKind
	a, b, c string
	ps      []prop
	at      rowPos
}

// writeBuf is one batch of writes and the arena holding their properties.
type writeBuf struct {
	ops   []sinkOp
	props []prop
}

// attributedError is a write error already attributed to the write that
// failed, in the sequential path's words; the loader returns it as is.
type attributedError struct{ err error }

func (e *attributedError) Error() string { return e.err.Error() }
func (e *attributedError) Unwrap() error { return e.err }

func nodeError(id string, err error) error {
	return fmt.Errorf("portalbase: node %s: %w", id, err)
}

func propsError(id string, err error) error {
	return fmt.Errorf("portalbase: properties of %s: %w", id, err)
}

func edgeError(src, dst, typ string, err error) error {
	return fmt.Errorf("portalbase: %s %s->%s: %w", typ, src, dst, err)
}

// asyncSink queues a load's writes to one writer goroutine that applies them,
// in emission order, to dst. The props of each write are copied, so the
// loader may reuse its buffer at once.
//
// Not safe for concurrent use: one loader calls it; the writer goroutine it
// owns ends before finish returns.
type asyncSink struct {
	ctx    context.Context //nolint:containedctx // the sink lives for one load call
	dst    sink
	out    chan *writeBuf
	free   chan *writeBuf
	failed chan struct{} // closed by the writer on its first error
	done   chan struct{} // closed when the writer ends
	err    error         // the writer's error; read after failed or done
	cur    *writeBuf
	at     *rowPos // the loader's current record, read on the loader's goroutine
}

func newAsyncSink(ctx context.Context, dst sink, at *rowPos) *asyncSink {
	s := &asyncSink{
		ctx: ctx, dst: dst, at: at,
		out:    make(chan *writeBuf, writeDepth),
		free:   make(chan *writeBuf, writeDepth+2),
		failed: make(chan struct{}),
		done:   make(chan struct{}),
		cur:    newWriteBuf(),
	}
	go s.run()
	return s
}

func newWriteBuf() *writeBuf {
	return &writeBuf{ops: make([]sinkOp, 0, writeBatch), props: make([]prop, 0, 8*writeBatch)}
}

func (s *asyncSink) run() {
	defer close(s.done)
	for b := range s.out {
		if err := s.ctx.Err(); err != nil {
			if s.err == nil {
				s.err = err // aborted: the queued writes are dropped
			}
			continue
		}
		if err := s.apply(b); err != nil {
			s.err = &attributedError{err: err}
			close(s.failed)
			return
		}
		b.ops, b.props = b.ops[:0], b.props[:0]
		select {
		case s.free <- b:
		default:
		}
	}
}

func (s *asyncSink) apply(b *writeBuf) error {
	for i := range b.ops {
		op := &b.ops[i]
		switch op.kind {
		case opNode:
			if err := s.dst.node(op.a, op.b, op.ps); err != nil {
				return op.at.wrap(nodeError(op.a, err))
			}
		case opSetProps:
			if err := s.dst.setProps(op.a, op.ps); err != nil {
				return op.at.wrap(propsError(op.a, err))
			}
		default:
			if err := s.dst.edge(op.a, op.b, op.c, op.ps); err != nil {
				return op.at.wrap(edgeError(op.a, op.b, op.c, err))
			}
		}
	}
	return nil
}

func (s *asyncSink) add(kind opKind, a, b, c string, ps []prop) error {
	select {
	case <-s.failed:
		return s.err
	default:
	}
	w := s.cur
	start := len(w.props)
	w.props = append(w.props, ps...)
	w.ops = append(w.ops, sinkOp{kind: kind, a: a, b: b, c: c, ps: w.props[start:len(w.props):len(w.props)], at: *s.at})
	if len(w.ops) < writeBatch {
		return nil
	}
	return s.flush()
}

// flush hands the current batch to the writer.
func (s *asyncSink) flush() error {
	if len(s.cur.ops) == 0 {
		return nil
	}
	select {
	case s.out <- s.cur:
	case <-s.failed:
		return s.err
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
	select {
	case s.cur = <-s.free:
	default:
		s.cur = newWriteBuf()
	}
	return nil
}

func (s *asyncSink) node(id, label string, ps []prop) error { return s.add(opNode, id, label, "", ps) }
func (s *asyncSink) setProps(id string, ps []prop) error    { return s.add(opSetProps, id, "", "", ps) }
func (s *asyncSink) edge(src, dst, typ string, ps []prop) error {
	return s.add(opEdge, src, dst, typ, ps)
}

// finish ends the writer. After a load error (loadErr != nil) the caller has
// cancelled s.ctx and the queued writes are dropped; otherwise every queued
// write is applied first and the writer's error, if any, is returned.
func (s *asyncSink) finish(loadErr error) error {
	if loadErr == nil {
		loadErr = s.flush()
	}
	close(s.out)
	<-s.done
	if loadErr != nil {
		return loadErr
	}
	return s.err
}
