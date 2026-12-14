// Package wire is the benchmark task family of the Bolt stack: PackStream
// value encoding and decoding, Bolt chunked framing, and full server round
// trips over the in-memory transport (internal/sim) and real loopback TCP.
//
// Responsibility: task types over bolt/packstream, bolt/proto and
// bolt/server. Every task verifies its own output outside the timed region:
// decode(encode(v)) has v's canonical digest, dechunked messages equal the
// originals, and rows returned over Bolt equal the rows cypher.Engine.Run
// returns for the same query (count and an order-independent digest). A
// mismatch fails the run. Connection churn is measured through the
// bolt-connect-churn workload of bench/perf/tasks/observatory. TLS handshake
// cost is out of scope.
//
// Lucene §11 #13 (verified kernels) and #19 (static, explicit concurrency);
// study /Volumes/DataAUX/refs/lucene-benchmark-study.md.
//
// Concurrency: task instances are per worker (perf.Task) and own their
// buffers and connections. The BoltServer state is safe for concurrent use:
// transports start once under its mutex. Each BoltRoundTrip execution
// connects in Setup and releases in Teardown, so Do is exactly one RUN + PULL
// exchange on an established connection:
//
//   - sim: Setup dials a fresh in-memory connection and completes the Bolt
//     handshake and HELLO; Teardown closes it.
//   - tcp: Setup takes a dedicated neo4j-go-driver/v5 driver whose pool holds
//     exactly one connection, already accepted, handshaken and verified, and
//     opens a session on it; Do borrows that idle connection. Teardown closes
//     the session and returns the driver to the server's free list, so a
//     driver is never shared by two executions at once. The driver pool
//     connects lazily on the first Run, which is why the connection is
//     established in Setup (VerifyConnectivity) rather than left to Do.
//
// Close must run alone.
package wire

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
	"github.com/neo4j/neo4j-go-driver/v5/neo4j/config"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/clock"
	"github.com/FlavioCFOliveira/GoGraph/internal/sim"
)

// ErrMismatch is wrapped by every failed verification.
var ErrMismatch = errors.New("wire: verification failed")

// Transports of BoltRoundTrip.
const (
	TransportSim = "sim"
	TransportTCP = "tcp"
)

// DefaultQuery is BoltRoundTrip's query: scalar columns only, so rows compare
// exactly between the engine and every Bolt client.
const DefaultQuery = "MATCH (n:N) WHERE n.v < 64 RETURN n.v AS v, n.name AS name, n.v * 0.5 AS half"

// maxConns bounds the connections of both servers (sim and tcp). It is four
// times the published top level (1 024 workers): a closed connection's slot is
// freed only when the server's connection goroutine observes the close, so a
// worker's next handshake can arrive while its previous slot is still held, and
// at the server default (1 024) the 1 025th handshake is refused.
const maxConns = 4096

// tcpConnTimeout is the TCP server's per-read deadline. A dedicated driver's
// connection idles in the free list between executions; the default (30 s)
// would let the server close it, and the next Do would then reconnect inside
// the timed region or fail.
const tcpConnTimeout = 10 * time.Minute

// sizes per scale: corpus values, graph nodes.
var scales = map[string][2]int{
	"tiny":  {200, 200},
	"small": {2_000, 2_000},
	"large": {20_000, 20_000},
}

func scaled(rc *perf.RunContext, v int64, i int) (int, error) {
	if v > 0 {
		return int(v), nil
	}
	name, err := rc.PropStr(perf.PropScale)
	if err != nil {
		return 0, err
	}
	s, ok := scales[name]
	if !ok {
		return 0, fmt.Errorf("wire: scale %q is not tiny, small or large", name)
	}
	return s[i], nil
}

// mix is the splitmix64 finaliser.
func mix(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	return x ^ x>>31
}

// rng is a splitmix64 stream.
type rng struct{ s uint64 }

func (r *rng) next() uint64 {
	r.s += 0x9e3779b97f4a7c15
	return mix(r.s)
}

func (r *rng) intn(n int) int { return int(r.next() % uint64(n)) } //nolint:gosec // G115: n > 0

func (r *rng) str(maxLen int) string {
	b := make([]byte, r.intn(maxLen+1))
	for i := range b {
		b[i] = byte('a' + r.intn(26)) //nolint:gosec // G115: in ['a', 'z']
	}
	return string(b)
}

func (r *rng) scalar() packstream.Value {
	switch r.intn(5) {
	case 0:
		return nil
	case 1:
		return r.intn(2) == 1
	case 2:
		return int64(r.next()) //nolint:gosec // G115: any bit pattern is a valid integer
	case 3:
		return float64(r.intn(1<<20)) / 7
	default:
		return r.str(24)
	}
}

func (r *rng) props(n int) map[string]packstream.Value {
	m := make(map[string]packstream.Value, n)
	for i := range n {
		m["k"+strconv.Itoa(i)] = r.scalar()
	}
	return m
}

// Bolt 5 structure tags.
const (
	tagNode          = 0x4E
	tagRelationship  = 0x52
	tagUnboundRel    = 0x72
	tagPath          = 0x50
	tagDate          = 0x44
	tagTime          = 0x54
	tagLocalTime     = 0x74
	tagLocalDateTime = 0x64
	tagDateTime      = 0x49
	tagDuration      = 0x45
)

func (r *rng) node(id int64) packstream.Struct {
	return packstream.Struct{Tag: tagNode, Fields: []packstream.Value{id, []packstream.Value{"Person"}, r.props(3), "4:n:" + strconv.FormatInt(id, 10)}}
}

func (r *rng) temporal() packstream.Struct {
	switch r.intn(6) {
	case 0:
		return packstream.Struct{Tag: tagDate, Fields: []packstream.Value{int64(r.intn(40000))}}
	case 1:
		return packstream.Struct{Tag: tagTime, Fields: []packstream.Value{int64(r.intn(86_400_000_000)), int64(r.intn(50400))}}
	case 2:
		return packstream.Struct{Tag: tagLocalTime, Fields: []packstream.Value{int64(r.intn(86_400_000_000))}}
	case 3:
		return packstream.Struct{Tag: tagLocalDateTime, Fields: []packstream.Value{int64(r.intn(2_000_000_000)), int64(r.intn(1_000_000_000))}}
	case 4:
		return packstream.Struct{Tag: tagDateTime, Fields: []packstream.Value{int64(r.intn(2_000_000_000)), int64(r.intn(1_000_000_000)), int64(r.intn(50400))}}
	default:
		return packstream.Struct{Tag: tagDuration, Fields: []packstream.Value{int64(r.intn(24)), int64(r.intn(31)), int64(r.intn(86400)), int64(r.intn(1_000_000_000))}}
	}
}

// Corpus returns n seeded PackStream values cycling through every kind:
// scalars, bytes, lists, maps, Bolt 5 nodes, relationships and paths, and the
// temporal structures. Equal (seed, n) give equal values.
func Corpus(seed uint64, n int) []packstream.Value {
	r := &rng{s: seed}
	out := make([]packstream.Value, n)
	for i := range out {
		id := int64(i)
		switch i % 10 {
		case 0, 1:
			out[i] = r.scalar()
		case 2:
			b := make([]byte, r.intn(65))
			for j := range b {
				b[j] = byte(r.next()) //nolint:gosec // G115: truncation is the intent //nolint:gosec // G115: truncation is the intent
			}
			out[i] = b
		case 3:
			l := make([]packstream.Value, r.intn(9))
			for j := range l {
				l[j] = r.scalar()
			}
			out[i] = l
		case 4:
			out[i] = r.props(r.intn(7))
		case 5:
			out[i] = r.node(id)
		case 6:
			out[i] = packstream.Struct{Tag: tagRelationship, Fields: []packstream.Value{
				id, id + 1, id + 2, "KNOWS", r.props(2), "5:r:" + strconv.FormatInt(id, 10), "4:n:1", "4:n:2",
			}}
		case 7:
			rel := packstream.Struct{Tag: tagUnboundRel, Fields: []packstream.Value{id, "KNOWS", r.props(1), "5:r:" + strconv.FormatInt(id, 10)}}
			out[i] = packstream.Struct{Tag: tagPath, Fields: []packstream.Value{
				[]packstream.Value{r.node(id), r.node(id + 1)}, []packstream.Value{rel}, []packstream.Value{int64(1), int64(1)},
			}}
		default:
			out[i] = r.temporal()
		}
	}
	return out
}

// hashStr folds s into h.
func hashStr(h uint64, s string) uint64 {
	h = mix(h ^ uint64(len(s)))
	for i := 0; i < len(s); i++ {
		h = mix(h ^ uint64(s[i]))
	}
	return h
}

// Digest returns the canonical digest of a value as decoded by PackStream or
// the neo4j driver: map keys are visited in sorted order, so equal values
// digest equally whatever their encoding order. Types outside the PackStream
// model (and the driver's entity types) are an error.
func Digest(v any) (uint64, error) { return digest(1, v) }

func digest(h uint64, v any) (uint64, error) {
	var err error
	switch x := v.(type) {
	case nil:
		return mix(h ^ 0x10), nil
	case bool:
		if x {
			return mix(h ^ 0x21), nil
		}
		return mix(h ^ 0x20), nil
	case int64:
		return mix(mix(h^0x30) ^ uint64(x)), nil //nolint:gosec // G115: bit pattern
	case int:
		return mix(mix(h^0x30) ^ uint64(x)), nil //nolint:gosec // G115: bit pattern
	case float64:
		return mix(mix(h^0x40) ^ math.Float64bits(x)), nil
	case string:
		return hashStr(mix(h^0x50), x), nil
	case []byte:
		return hashStr(mix(h^0x60), string(x)), nil
	case []any:
		h = mix(h ^ 0x70 ^ uint64(len(x))<<8)
		for _, e := range x {
			if h, err = digest(h, e); err != nil {
				return 0, err
			}
		}
		return h, nil
	case map[string]any:
		h = mix(h ^ 0x80 ^ uint64(len(x))<<8)
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			h = hashStr(h, k)
			if h, err = digest(h, x[k]); err != nil {
				return 0, err
			}
		}
		return h, nil
	case packstream.Struct:
		h = mix(h ^ 0x90 ^ uint64(x.Tag)<<8 ^ uint64(len(x.Fields))<<16)
		for _, e := range x.Fields {
			if h, err = digest(h, e); err != nil {
				return 0, err
			}
		}
		return h, nil
	default:
		return 0, fmt.Errorf("%w: value of type %T has no canonical digest", ErrMismatch, v)
	}
}

// digestAll folds the digests of vs in order.
func digestAll(vs []packstream.Value) (uint64, error) {
	h := uint64(len(vs))
	for _, v := range vs {
		d, err := Digest(v)
		if err != nil {
			return 0, err
		}
		h = mix(h ^ d)
	}
	return h, nil
}

// fromExpr converts an engine value to the PackStream model.
func fromExpr(v expr.Value) (any, error) {
	if v == nil || v.Kind() == expr.KindNull {
		return nil, nil
	}
	switch x := v.(type) {
	case expr.IntegerValue:
		return int64(x), nil
	case expr.FloatValue:
		return float64(x), nil
	case expr.StringValue:
		return string(x), nil
	case expr.BoolValue:
		return bool(x), nil
	case expr.ListValue:
		out := make([]any, len(x))
		for i, e := range x {
			c, err := fromExpr(e)
			if err != nil {
				return nil, err
			}
			out[i] = c
		}
		return out, nil
	case expr.MapValue:
		out := make(map[string]any, len(x))
		for k, e := range x {
			c, err := fromExpr(e)
			if err != nil {
				return nil, err
			}
			out[k] = c
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%w: engine value of kind %v is outside the verified scalar model", ErrMismatch, v.Kind())
	}
}

// Rows is a row count and an order-independent digest of the rows.
//
// Rows is a plain value, safe for concurrent reads.
type Rows struct {
	Count  int64
	Digest uint64
}

func (r *Rows) add(row []any) error {
	d, err := Digest(row)
	if err != nil {
		return err
	}
	r.Count++
	r.Digest += mix(d)
	return nil
}

// task adapts closures to perf.Task; nil setup or teardown does nothing.
type task struct {
	setup    func(context.Context, *perf.RunContext) error
	do       func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error)
	teardown func(context.Context, *perf.RunContext, perf.Result) error
}

func (t *task) Setup(ctx context.Context, rc *perf.RunContext) error {
	if t.setup == nil {
		return nil
	}
	return t.setup(ctx, rc)
}

func (t *task) Do(ctx context.Context, rc *perf.RunContext, w perf.Worker) (perf.Result, error) {
	return t.do(ctx, rc, w)
}

func (t *task) Teardown(ctx context.Context, rc *perf.RunContext, res perf.Result) error {
	if t.teardown == nil {
		return nil
	}
	return t.teardown(ctx, rc, res)
}

// corpus is a task instance's verified input: the values and their digest.
type corpus struct {
	vals []packstream.Value
	sum  uint64
}

func loadCorpus(rc *perf.RunContext, c *corpus, n int64) error {
	if c.vals != nil {
		return nil
	}
	count, err := scaled(rc, n, 0)
	if err != nil {
		return err
	}
	seed, err := rc.Seed()
	if err != nil {
		return err
	}
	c.vals = Corpus(seed, count)
	c.sum, err = digestAll(c.vals)
	return err
}

func encodeAll(enc *packstream.Encoder, vals []packstream.Value) error {
	for _, v := range vals {
		if err := enc.WriteValue(v); err != nil {
			return err
		}
	}
	return enc.Flush()
}

func decodeAll(data []byte, out []packstream.Value) error {
	return readAll(packstream.NewDecoder(bytes.NewReader(data)), out)
}

// readAll decodes len(out) values from dec into out: the measured decode,
// over a decoder built before the clock starts.
func readAll(dec *packstream.Decoder, out []packstream.Value) error {
	for i := range out {
		v, err := dec.ReadValue()
		if err != nil {
			return err
		}
		out[i] = v
	}
	return nil
}

func checkDecoded(out []packstream.Value, want uint64) error {
	got, err := digestAll(out)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("%w: decoded corpus digest %016x, encoded %016x", ErrMismatch, got, want)
	}
	return nil
}

// messages is a task instance's framing input: Bolt RECORD messages, one per
// corpus value, plus large payloads that span several chunks.
type messages struct {
	msgs [][]byte
	sum  uint64
}

func loadMessages(rc *perf.RunContext, m *messages, n, big int64) error {
	if m.msgs != nil {
		return nil
	}
	var c corpus
	if err := loadCorpus(rc, &c, n); err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := packstream.NewEncoder(&buf)
	// The digest is the corpus's canonical one plus the large payloads: the
	// encoded RECORD bytes depend on Go's map iteration order, so hashing them
	// would differ between runs that did identical work.
	m.sum = mix(c.sum ^ uint64(big)) //nolint:gosec // G115: big >= 0
	for _, v := range c.vals {
		buf.Reset()
		if err := proto.EncodeResponse(enc, &proto.Record{Data: []packstream.Value{v}}); err != nil {
			return err
		}
		if err := enc.Flush(); err != nil {
			return err
		}
		m.msgs = append(m.msgs, bytes.Clone(buf.Bytes()))
	}
	r := &rng{s: c.sum}
	for range big {
		b := make([]byte, 150_000) // three chunks of at most 65 535 bytes
		for j := range b {
			b[j] = byte(r.next()) //nolint:gosec // G115: truncation is the intent
		}
		m.msgs = append(m.msgs, b)
		m.sum = hashStr(m.sum, string(b))
	}
	return nil
}

// encodeChunks frames msgs into w as Bolt chunked messages.
func encodeChunks(w io.Writer, msgs [][]byte) error {
	cw := proto.NewChunkedWriter(w)
	cw.SetAutoFlush(false)
	for _, msg := range msgs {
		if err := cw.WriteMessage(msg); err != nil {
			return err
		}
	}
	return cw.Flush()
}

func dechunk(stream []byte, out [][]byte) error {
	return readChunks(proto.NewChunkedReaderWithLimit(bytes.NewReader(stream), proto.DefaultMaxMessageBytes), out)
}

// readChunks reads len(out) messages from cr into out: the measured
// dechunking, over a reader built before the clock starts.
func readChunks(cr *proto.ChunkedReader, out [][]byte) error {
	for i := range out {
		msg, err := cr.ReadMessage()
		if err != nil {
			return err
		}
		out[i] = msg
	}
	return nil
}

func checkMessages(got, want [][]byte) error {
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			return fmt.Errorf("%w: dechunked message %d differs from the original", ErrMismatch, i)
		}
	}
	return nil
}

// startSim starts the in-memory Bolt server, its connection cap at maxConns.
func startSim(eng *cypher.Engine) (*sim.SimServer, error) {
	return sim.NewSimServer(eng, clock.Real(), sim.WithLogger(sim.DiscardLogger()), sim.WithMaxConnections(maxConns))
}

// countingListener counts the connections its listener accepts.
type countingListener struct {
	net.Listener
	accepts *atomic.Int64
}

// Accept implements net.Listener.
func (l countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.accepts.Add(1)
	}
	return c, err
}

// tcpServer is a Bolt server on a loopback TCP socket and the free list of
// the dedicated single-connection drivers BoltRoundTrip(transport: "tcp")
// executions borrow.
//
// Concurrency: acquire and release are safe for concurrent use; close must
// run alone, after every acquired driver was released.
type tcpServer struct {
	srv     *server.Server
	url     string
	cancel  context.CancelFunc
	served  chan error
	accepts atomic.Int64 // connections the listener accepted

	mu   sync.Mutex
	idle []neo4j.DriverWithContext // released drivers, each holding one open connection
	all  []neo4j.DriverWithContext // every driver created, closed by close

	// dial serialises the creation of new connections. A block of 1024
	// workers that all connect at once overflows the listener's accept
	// backlog (kern.ipc.somaxconn, 128 by default on macOS), and the kernel
	// resets the excess handshakes; one connect at a time never queues more
	// than one. It is held only while the free list is empty, in Setup.
	dial sync.Mutex
}

func startTCP(ctx context.Context, eng *cypher.Engine) (*tcpServer, error) {
	srv, err := server.NewServer(eng, server.Options{
		Auth:           server.NoAuthHandler{},
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		MaxConnections: maxConns,
		ConnTimeout:    tcpConnTimeout,
	})
	if err != nil {
		return nil, err
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	sctx, cancel := context.WithCancel(context.Background())
	t := &tcpServer{srv: srv, url: "bolt://" + ln.Addr().String(), cancel: cancel, served: make(chan error, 1)}
	go func() { t.served <- srv.Serve(sctx, countingListener{Listener: ln, accepts: &t.accepts}) }()
	// One driver verifies the server end to end and seeds the free list.
	d, err := t.acquire(ctx)
	if err != nil {
		return nil, errors.Join(err, t.close())
	}
	t.release(d)
	return t, nil
}

// acquire returns a released driver, or a new one whose single pooled
// connection is opened and verified before it is returned, so the caller's
// next Run borrows an established connection.
func (t *tcpServer) acquire(ctx context.Context) (neo4j.DriverWithContext, error) {
	t.mu.Lock()
	if n := len(t.idle); n > 0 {
		d := t.idle[n-1]
		t.idle = t.idle[:n-1]
		t.mu.Unlock()
		return d, nil
	}
	t.mu.Unlock()
	t.dial.Lock()
	defer t.dial.Unlock()
	d, err := neo4j.NewDriverWithContext(t.url, neo4j.NoAuth(), func(c *config.Config) {
		c.MaxConnectionPoolSize = 1
		c.TelemetryDisabled = true // no TELEMETRY message pipelined with the measured RUN
	})
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.all = append(t.all, d)
	t.mu.Unlock()
	if err := d.VerifyConnectivity(ctx); err != nil {
		return nil, err
	}
	return d, nil
}

// release returns an acquired driver to the free list.
func (t *tcpServer) release(d neo4j.DriverWithContext) {
	t.mu.Lock()
	t.idle = append(t.idle, d)
	t.mu.Unlock()
}

func (t *tcpServer) close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	t.mu.Lock()
	errs := make([]error, 0, len(t.all)+2)
	for _, d := range t.all {
		errs = append(errs, d.Close(ctx))
	}
	t.all, t.idle = nil, nil
	t.mu.Unlock()
	errs = append(errs, t.srv.Shutdown(ctx))
	t.cancel()
	errs = append(errs, <-t.served)
	return errors.Join(errs...)
}

// BoltServer is the state of an in-memory graph of nodes (:N {v, name})
// served over Bolt: the cypher.Engine, and the transports started on first
// use.
//
// Concurrency: see the package documentation.
type BoltServer struct {
	eng    *cypher.Engine
	mu     sync.Mutex
	sim    *sim.SimServer
	tcp    *tcpServer
	expect map[string]Rows
	closed bool
}

// NewBoltServer builds the graph, on the paged engine's in-memory mode
// (fixture.NewStringGraph), and the engine; no transport is started. Close
// closes the engine and with it the graph.
func NewBoltServer(nodes int) (*BoltServer, error) {
	g, err := fixture.NewStringGraph(context.Background())
	if err != nil {
		return nil, err
	}
	for i := range nodes {
		id := "n" + strconv.Itoa(i)
		err := g.AddNode(id)
		if err == nil {
			err = g.SetNodeLabel(id, "N")
		}
		if err == nil {
			err = g.SetNodeProperty(id, "v", lpg.Int64Value(int64(i)))
		}
		if err == nil {
			err = g.SetNodeProperty(id, "name", lpg.StringValue(id))
		}
		if err != nil {
			return nil, errors.Join(err, g.Close())
		}
	}
	eng := cypher.NewEngineWithOptions(g, cypher.EngineOptions{MaxResultRows: 1_000_000})
	return &BoltServer{eng: eng, expect: make(map[string]Rows)}, nil
}

// start starts transport once and records it in the run header.
func (s *BoltServer) start(ctx context.Context, rc *perf.RunContext, transport string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("wire: BoltServer is closed")
	}
	switch transport {
	case TransportSim:
		if s.sim != nil {
			return nil
		}
		srv, err := startSim(s.eng)
		if err != nil {
			return err
		}
		s.sim = srv
	case TransportTCP:
		if s.tcp != nil {
			return nil
		}
		t, err := startTCP(ctx, s.eng)
		if err != nil {
			return err
		}
		s.tcp = t
	default:
		return fmt.Errorf("wire: transport %q is neither %s nor %s", transport, TransportSim, TransportTCP)
	}
	return rc.Annotate("wire.transport."+transport, "bolt/server on "+map[string]string{
		TransportSim: "internal/sim SimListener (in-memory)",
		TransportTCP: "127.0.0.1 TCP, neo4j-go-driver/v5 client: one dedicated single-connection driver per execution, connected and verified in Setup, telemetry off",
	}[transport])
}

// Expected returns the rows cypher.Engine.Run returns for query, computed
// once per query.
func (s *BoltServer) Expected(ctx context.Context, query string) (Rows, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.expect[query]; ok {
		return r, nil
	}
	res, err := s.eng.Run(ctx, query, nil)
	if err != nil {
		return Rows{}, err
	}
	var rows Rows
	cols := len(res.Columns())
	for res.Next() {
		row := make([]any, cols)
		for i := range row {
			if row[i], err = fromExpr(res.ValueAt(i)); err != nil {
				return Rows{}, errors.Join(err, res.Close())
			}
		}
		if err := rows.add(row); err != nil {
			return Rows{}, errors.Join(err, res.Close())
		}
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		return Rows{}, err
	}
	s.expect[query] = rows
	return rows, nil
}

// Close stops every started transport.
func (s *BoltServer) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	var errs []error
	if s.tcp != nil {
		errs = append(errs, s.tcp.close())
		s.tcp = nil
	}
	if s.sim != nil {
		errs = append(errs, s.sim.Close())
		s.sim = nil
	}
	if s.eng != nil {
		errs = append(errs, s.eng.Close())
		s.eng = nil
	}
	return errors.Join(errs...)
}

// conn is one execution's client: a sim WireClient, or a session on a
// dedicated driver borrowed from the tcp free list.
type conn struct {
	sim  *sim.WireClient
	sess neo4j.SessionWithContext
	drv  neo4j.DriverWithContext
	tcp  *tcpServer
}

func (s *BoltServer) open(ctx context.Context, transport string) (conn, error) {
	s.mu.Lock()
	srv, t := s.sim, s.tcp
	s.mu.Unlock()
	if transport == TransportSim {
		c, err := srv.Dial()
		if err != nil {
			return conn{}, err
		}
		if err := c.Connect(ctx); err != nil {
			return conn{}, errors.Join(err, c.Close())
		}
		return conn{sim: c}, nil
	}
	d, err := t.acquire(ctx)
	if err != nil {
		return conn{}, err
	}
	return conn{sess: d.NewSession(ctx, neo4j.SessionConfig{AccessMode: neo4j.AccessModeRead}), drv: d, tcp: t}, nil
}

func (c conn) close(ctx context.Context) error {
	if c.sim != nil {
		return c.sim.Close()
	}
	if c.sess != nil {
		err := c.sess.Close(ctx)
		if err == nil {
			c.tcp.release(c.drv) // a driver whose session failed to close is not reused; close closes it
		}
		return err
	}
	return nil
}

// roundTrip runs query and appends every row's values to rows.
func (c conn) roundTrip(ctx context.Context, query string, rows [][]any) ([][]any, error) {
	if c.sim != nil {
		resp, err := c.sim.Run(query, nil)
		if err != nil {
			return rows, err
		}
		if f, ok := resp.(*proto.Failure); ok {
			return rows, fmt.Errorf("wire: RUN failed: %s: %s", f.Code, f.Message)
		}
		recs, term, err := c.sim.PullAll()
		if err != nil {
			return rows, err
		}
		if f, ok := term.(*proto.Failure); ok {
			return rows, fmt.Errorf("wire: PULL failed: %s: %s", f.Code, f.Message)
		}
		for _, r := range recs {
			rows = append(rows, r.Data)
		}
		return rows, nil
	}
	res, err := c.sess.Run(ctx, query, nil)
	if err != nil {
		return rows, err
	}
	for res.Next(ctx) {
		rows = append(rows, res.Record().Values)
	}
	return rows, res.Err()
}

// Keys are the run-state keys of one registry, created by Register.
//
// Keys is immutable and safe for concurrent use.
type Keys struct {
	Server perf.StateKey[*BoltServer]
}

// NewKeys returns fresh state keys.
func NewKeys() Keys { return Keys{Server: perf.NewStateKey[*BoltServer]("wire.server")} }

// Register declares the wire task types with fresh state keys.
func Register(reg *perf.Registry) error { return RegisterWith(reg, NewKeys()) }

// RegisterWith declares the wire task types over k.
//
//nolint:funlen // one declaration per task type
func RegisterWith(reg *perf.Registry, k Keys) error {
	var errs []error
	valuesParam := perf.ParamSpec{Name: "values", Kind: perf.KindInt, Default: "0", Doc: "corpus values (0: by scale)"}
	bigParam := perf.ParamSpec{Name: "big", Kind: perf.KindInt, Default: "1", Doc: "extra 150 000-byte messages (multi-chunk)"}
	intParams := func(p perf.Params, names ...string) ([]int64, error) {
		out := make([]int64, len(names))
		errs := make([]error, 0, len(names))
		for i, n := range names {
			v, err := p.Int(n)
			if err == nil && v < 0 {
				err = fmt.Errorf("wire: %s must be >= 0, got %d", n, v)
			}
			out[i] = v
			errs = append(errs, err)
		}
		return out, errors.Join(errs...)
	}
	errs = append(errs,
		reg.Register(&perf.TaskType{
			Name: "PackStreamEncode", Unit: "value", Packages: []string{"bolt/packstream"}, Params: []perf.ParamSpec{valuesParam},
			New: func(p perf.Params) (perf.Task, error) {
				v, err := intParams(p, "values")
				if err != nil {
					return nil, err
				}
				var (
					c   corpus
					buf bytes.Buffer
					enc = packstream.NewEncoder(&buf)
					out []packstream.Value
				)
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) error {
						buf.Reset() // emptied before the clock starts
						return loadCorpus(rc, &c, v[0])
					},
					do: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
						if err := encodeAll(enc, c.vals); err != nil {
							return perf.Result{}, err
						}
						return perf.Result{Count: int64(len(c.vals)), Digest: c.sum}, nil
					},
					teardown: func(context.Context, *perf.RunContext, perf.Result) error {
						out = slices.Grow(out[:0], len(c.vals))[:len(c.vals)]
						if err := decodeAll(buf.Bytes(), out); err != nil {
							return err
						}
						return checkDecoded(out, c.sum)
					},
				}, nil
			},
		}),
		reg.Register(&perf.TaskType{
			Name: "PackStreamDecode", Unit: "value", Packages: []string{"bolt/packstream"}, Params: []perf.ParamSpec{valuesParam},
			New: func(p perf.Params) (perf.Task, error) {
				v, err := intParams(p, "values")
				if err != nil {
					return nil, err
				}
				var (
					c    corpus
					data []byte
					out  []packstream.Value
					dec  *packstream.Decoder
				)
				// Setup builds the decoder over the encoded corpus; Do is the
				// decode alone.
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) error {
						if data != nil {
							dec = packstream.NewDecoder(bytes.NewReader(data))
							return nil
						}
						if err := loadCorpus(rc, &c, v[0]); err != nil {
							return err
						}
						var buf bytes.Buffer
						if err := encodeAll(packstream.NewEncoder(&buf), c.vals); err != nil {
							return err
						}
						data, out = buf.Bytes(), make([]packstream.Value, len(c.vals))
						dec = packstream.NewDecoder(bytes.NewReader(data))
						return nil
					},
					do: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
						if err := readAll(dec, out); err != nil {
							return perf.Result{}, err
						}
						return perf.Result{Count: int64(len(out)), Digest: c.sum}, nil
					},
					teardown: func(context.Context, *perf.RunContext, perf.Result) error { return checkDecoded(out, c.sum) },
				}, nil
			},
		}),
		reg.Register(&perf.TaskType{
			Name: "ProtoChunk", Unit: "message", Packages: []string{"bolt/proto"}, Params: []perf.ParamSpec{valuesParam, bigParam},
			New: func(p perf.Params) (perf.Task, error) {
				v, err := intParams(p, "values", "big")
				if err != nil {
					return nil, err
				}
				var (
					m   messages
					buf bytes.Buffer
					cw  = proto.NewChunkedWriter(&buf)
					got [][]byte
				)
				cw.SetAutoFlush(false)
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) error {
						buf.Reset() // emptied before the clock starts
						return loadMessages(rc, &m, v[0], v[1])
					},
					do: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
						for _, msg := range m.msgs {
							if err := cw.WriteMessage(msg); err != nil {
								return perf.Result{}, err
							}
						}
						if err := cw.Flush(); err != nil {
							return perf.Result{}, err
						}
						return perf.Result{Count: int64(len(m.msgs)), Digest: m.sum}, nil
					},
					teardown: func(context.Context, *perf.RunContext, perf.Result) error {
						got = slices.Grow(got[:0], len(m.msgs))[:len(m.msgs)]
						if err := dechunk(buf.Bytes(), got); err != nil {
							return err
						}
						return checkMessages(got, m.msgs)
					},
				}, nil
			},
		}),
		reg.Register(&perf.TaskType{
			Name: "ProtoDechunk", Unit: "message", Packages: []string{"bolt/proto"}, Params: []perf.ParamSpec{valuesParam, bigParam},
			New: func(p perf.Params) (perf.Task, error) {
				v, err := intParams(p, "values", "big")
				if err != nil {
					return nil, err
				}
				var (
					m      messages
					stream []byte
					got    [][]byte
					cr     *proto.ChunkedReader
				)
				// Setup builds the chunked reader over the stream; Do is the
				// dechunking alone.
				newReader := func() {
					cr = proto.NewChunkedReaderWithLimit(bytes.NewReader(stream), proto.DefaultMaxMessageBytes)
				}
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) error {
						if stream != nil {
							newReader()
							return nil
						}
						if err := loadMessages(rc, &m, v[0], v[1]); err != nil {
							return err
						}
						var buf bytes.Buffer
						if err := encodeChunks(&buf, m.msgs); err != nil {
							return err
						}
						stream, got = buf.Bytes(), make([][]byte, len(m.msgs))
						newReader()
						return nil
					},
					do: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
						if err := readChunks(cr, got); err != nil {
							return perf.Result{}, err
						}
						return perf.Result{Count: int64(len(got)), Digest: m.sum}, nil
					},
					teardown: func(context.Context, *perf.RunContext, perf.Result) error { return checkMessages(got, m.msgs) },
				}, nil
			},
		}),
		reg.Register(&perf.TaskType{
			Name: "BoltServer", Unit: "node", Fixture: true, Packages: []string{"cypher", "graph/lpg"},
			Params: []perf.ParamSpec{{Name: "nodes", Kind: perf.KindInt, Default: "0", Doc: "(:N {v, name}) nodes (0: by scale)"}},
			New: func(p perf.Params) (perf.Task, error) {
				v, err := intParams(p, "nodes")
				if err != nil {
					return nil, err
				}
				return &task{do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
					n, err := scaled(rc, v[0], 1)
					if err != nil {
						return perf.Result{}, err
					}
					s, err := NewBoltServer(n)
					if err != nil {
						return perf.Result{}, err
					}
					if err := k.Server.Put(rc, s); err != nil {
						return perf.Result{}, errors.Join(err, s.Close())
					}
					return perf.Result{Count: int64(n), Digest: mix(uint64(n))}, nil //nolint:gosec // G115: n > 0
				}}, nil
			},
		}),
		reg.Register(&perf.TaskType{
			Name: "BoltRoundTrip", Unit: "row", Packages: []string{"bolt/server", "bolt/proto", "bolt/packstream"},
			Params: []perf.ParamSpec{
				{Name: "transport", Kind: perf.KindString, Default: TransportSim, Doc: "sim (in-memory SimListener) or tcp (127.0.0.1, neo4j-go-driver/v5); both connect in Setup"},
				{Name: "query", Kind: perf.KindString, Default: DefaultQuery, Doc: "read query with scalar columns"},
			},
			New: func(p perf.Params) (perf.Task, error) {
				transport, err1 := p.Str("transport")
				query, err2 := p.Str("query")
				if err := errors.Join(err1, err2); err != nil {
					return nil, err
				}
				if transport != TransportSim && transport != TransportTCP {
					return nil, fmt.Errorf("wire: transport %q is neither %s nor %s", transport, TransportSim, TransportTCP)
				}
				var (
					s    *BoltServer
					want Rows
					c    conn
					rows [][]any
				)
				return &task{
					setup: func(ctx context.Context, rc *perf.RunContext) error {
						var ok bool
						if s, ok = k.Server.Get(rc); !ok {
							return errors.New("wire: BoltRoundTrip before BoltServer")
						}
						if err := s.start(ctx, rc, transport); err != nil {
							return err
						}
						var err error
						if want, err = s.Expected(ctx, query); err != nil {
							return err
						}
						c, err = s.open(ctx, transport)
						return err
					},
					do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
						var err error
						rows, err = c.roundTrip(ctx, query, rows[:0])
						if err != nil {
							return perf.Result{}, err
						}
						return perf.Result{Count: int64(len(rows)), Digest: want.Digest}, nil
					},
					teardown: func(ctx context.Context, _ *perf.RunContext, _ perf.Result) error {
						var got Rows
						var err error
						for _, r := range rows {
							if err = got.add(r); err != nil {
								break
							}
						}
						if err == nil && got != want {
							err = fmt.Errorf("%w: %s returned %d rows digest %016x, engine %d rows digest %016x", ErrMismatch, transport, got.Count, got.Digest, want.Count, want.Digest)
						}
						cerr := c.close(ctx)
						c = conn{}
						return errors.Join(err, cerr)
					},
				}, nil
			},
		}),
	)
	return errors.Join(errs...)
}
