package contention

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/sim"
)

// This file holds the output side of the workloads: the helpers that turn a
// module result into an [Out] inside an operation, and the checkers that
// verify and digest it afterwards. The split is deliberate: everything an
// operation does here is reading what the module returned, never hashing it,
// so the timed operation carries no digest work.

// ErrOutput is wrapped by every [Check] error: the module produced output the
// workload must not produce.
var ErrOutput = errors.New("contention: unexpected operation output")

// Digest folds parts into one 64-bit digest: FNV-1a over splitmix64-mixed
// words, so equal parts in a different order or position give a different
// digest. It is a pure function, safe for concurrent use.
func Digest(parts ...uint64) uint64 {
	h := uint64(0xcbf29ce484222325)
	for _, p := range parts {
		h ^= mix64(p)
		h *= 0x100000001b3
	}
	return h
}

// mix64 is the splitmix64 finaliser.
func mix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}

// Operation kinds, digested beside a key so a read and a write of the same key
// never share a digest.
const (
	kindRead uint64 = iota + 1
	kindWrite
	kindCreate
	kindDDL
	kindPublish
	kindApply
	kindEmit
	kindRun
)

// outputErr builds a [Check] error naming the workload operation.
func outputErr(worker, iter int, format string, args ...any) error {
	return fmt.Errorf("%w (worker %d, iter %d): %s", ErrOutput, worker, iter, fmt.Sprintf(format, args...))
}

// --- Cypher -----------------------------------------------------------------

// createQuery is the write every Cypher write workload issues.
const createQuery = "CREATE (:Account {id: $id})"

// createID is the id an operation's CREATE writes: worker in the high bits,
// iteration in the low, so every key is disjoint.
func createID(worker, iter int) int64 { return int64(worker)<<40 + int64(iter) }

// packCounters packs the write effects one statement reported: nodes created,
// labels added and properties set in three 16-bit lanes, and the sum of every
// other counter in the top lane, so a statement that also deleted or removed
// anything cannot pack to the value of a clean create.
func packCounters(c *exec.QueryCounters) uint64 {
	other := c.NodesDeleted + c.RelationshipsCreated + c.RelationshipsDeleted +
		c.PropertiesRemoved + c.LabelsRemoved + c.IndexesAdded + c.IndexesRemoved +
		c.ConstraintsAdded + c.ConstraintsRemoved
	return lane(c.NodesCreated) | lane(c.LabelsAdded)<<16 | lane(c.PropertiesSet)<<32 | lane(other)<<48
}

// lane clamps a counter into a 16-bit lane; a negative or overflowing counter
// saturates to 0xFFFF, which no expected value uses.
func lane(v int64) uint64 {
	if v < 0 || v > 0xFFFE {
		return 0xFFFF
	}
	return uint64(v)
}

// createEffects is the packed counters of n clean single-node creates, each
// adding one label and setting one property.
func createEffects(n uint64) uint64 { return n | n<<16 | n<<32 }

// txRunner is the write entry point shared by [cypher.Engine] and
// [cypher.Session].
type txRunner interface {
	RunInTx(ctx context.Context, query string, params map[string]expr.Value) (*cypher.Result, error)
}

// errNotPrepared is returned by an Op whose parameter map its Prepare did not
// bind: a workload that forgot to declare its [Prepare].
var errNotPrepared = errors.New("contention: operation parameters not prepared")

// idParams is n reusable Cypher parameter maps {"id": …} per worker, one per
// statement of an operation. The workload's [Prepare] binds the operation's
// ids into its worker's maps (bind), outside the timed operation; the
// operation only looks the maps up (params), so it neither builds a map nor
// writes one. A map is written and read only by its own worker, and the
// engine keeps no reference to it once the statement's Result is closed.
type idParams struct {
	slots *perWorker[[]map[string]expr.Value]
	n     int
}

// newIDParams returns the parameter maps of a one-statement operation.
func newIDParams() idParams { return newIDParamsN(1) }

// newIDParamsN returns the parameter maps of an n-statement operation.
func newIDParamsN(n int) idParams {
	return idParams{slots: newPerWorker[[]map[string]expr.Value](), n: n}
}

// bind writes id into worker's map of statement k. It is Prepare's work.
func (p idParams) bind(worker, k int, id int64) error {
	ms, err := p.slots.get(worker)
	if err != nil {
		return err
	}
	if *ms == nil {
		*ms = make([]map[string]expr.Value, p.n)
		for i := range *ms {
			(*ms)[i] = make(map[string]expr.Value, 1)
		}
	}
	(*ms)[k]["id"] = expr.IntegerValue(id)
	return nil
}

// params returns worker's map of statement k, as its Prepare bound it.
func (p idParams) params(worker, k int) (map[string]expr.Value, error) {
	ms, err := p.slots.get(worker)
	if err != nil {
		return nil, err
	}
	if *ms == nil {
		return nil, errNotPrepared
	}
	return (*ms)[k], nil
}

// prepareCreate is the [Prepare] of an operation that is one [cypherCreate]
// of createID(worker, iter).
func (p idParams) prepareCreate(worker, iter int) error {
	return p.bind(worker, 0, createID(worker, iter))
}

// cypherCreate runs one CREATE of id through r, with worker's parameter map
// from ps, which the workload's Prepare bound to id (prepareCreate), and
// returns Out{Key: id, Val: packed counters}. It closes the Result, as the
// cypher.Result contract requires of every successful call. The counters are
// packed before the Close because the Result owns them.
func cypherCreate(ctx context.Context, r txRunner, ps idParams, worker int, id int64) (Out, error) {
	params, err := ps.params(worker, 0)
	if err != nil {
		return Out{}, err
	}
	res, err := r.RunInTx(ctx, createQuery, params)
	if err != nil {
		return Out{}, err
	}
	out := Out{Key: uint64(id), Val: packCounters(res.Counters())} //nolint:gosec // G115: id is non-negative (worker<<40 + iter)
	if err := res.Close(); err != nil {
		return Out{}, err
	}
	return out, nil
}

// checkCreate verifies an operation that created node createID(worker, iter)
// as one clean create.
func checkCreate(worker, iter int, out Out) (uint64, error) {
	return checkCreateID(worker, iter, out, uint64(createID(worker, iter)), createEffects(1)) //nolint:gosec // G115: non-negative
}

// checkCreateID verifies Out{Key: id, Val: effects}.
func checkCreateID(worker, iter int, out Out, id, effects uint64) (uint64, error) {
	if out.Key != id {
		return 0, outputErr(worker, iter, "wrote id %d, want %d", out.Key, id)
	}
	if out.Val != effects {
		return 0, outputErr(worker, iter, "write counters %#x, want %#x", out.Val, effects)
	}
	return Digest(kindCreate, out.Key, out.Val), nil
}

// cypherRows runs a read query and returns Out{Ref: the open *cypher.Result}.
// The operation does not read the rows: reading a columnar result boxes every
// cell (one allocation per row for most integers), work the timed operation
// never did before it had an output. [checkRows] drains, verifies and closes
// the Result outside the timed region. A caller that never checks the output
// (the sweep's drive) leaves the Result to the cypher.Result finaliser.
func cypherRows(ctx context.Context, eng *cypher.Engine, query string) (Out, error) {
	res, err := eng.Run(ctx, query, nil)
	if err != nil {
		return Out{}, err
	}
	return Out{Ref: res}, nil
}

// drainRows reads every row of res, closes it, and returns the row count and
// the sum of the first column, every value of which must be an integer.
func drainRows(res *cypher.Result) (rows, sum uint64, err error) {
	for res.Next() {
		v, ok := res.ValueAt(0).(expr.IntegerValue)
		if !ok {
			return 0, 0, errors.Join(fmt.Errorf("row %d: column 0 is %T, want an integer", rows, res.ValueAt(0)), res.Close())
		}
		rows++
		sum += uint64(v) //nolint:gosec // G115: two's-complement sum, compared bit for bit
	}
	return rows, sum, errors.Join(res.Err(), res.Close())
}

// checkRows returns a [Check] requiring the read's Result to hold rows rows
// whose first column sums to sum. It rejects an Out carrying anything but the
// Result before touching the Result.
func checkRows(rows, sum uint64) Check {
	return func(worker, iter int, out Out) (uint64, error) {
		res, ok := out.Ref.(*cypher.Result)
		if !ok || out.Key != 0 || out.Val != 0 {
			return 0, outputErr(worker, iter, "read output %#x/%#x/%T, want a bare *cypher.Result", out.Key, out.Val, out.Ref)
		}
		n, s, err := drainRows(res)
		if err != nil {
			return 0, outputErr(worker, iter, "reading the result: %v", err)
		}
		if n != rows || s != sum {
			return 0, outputErr(worker, iter, "returned %d rows summing to %d, want %d rows summing to %d", n, s, rows, sum)
		}
		return Digest(kindRead, n, s), nil
	}
}

// --- Bolt -------------------------------------------------------------------

// Bolt reply flags, packed above the row count in Out.Key. A workload's
// operation sets one bit per message the server answered with SUCCESS, and
// boltNonInt when a returned value was not an integer.
const (
	boltRunOK uint64 = 1 << (32 + iota)
	boltPullOK
	boltBeginOK
	boltCommitOK
	boltNonInt
)

// boltRecs is one record slot per worker: a Bolt operation leaves the records
// it pulled in its worker's slot and its Out points at the slot, so walking
// the records (the first-column sum and the integer check) is Check's work
// (boltResolve), not the timed operation's. A slot is valid until its
// worker's next operation; Check runs before it.
type boltRecs = perWorker[[]*proto.Record]

func newBoltRecs() *boltRecs { return newPerWorker[[]*proto.Record]() }

// boltRead sends one RUN and PULL over c, leaves the records in slot and
// returns Out{Key: rows | reply flags, Ref: slot}; boltResolve completes it
// with the first-column sum. It returns an error only for a transport
// failure; a FAILURE reply clears its flag instead, so the operation's timed
// body is unchanged and Check reports the refusal.
func boltRead(c *sim.WireClient, query string, slot *[]*proto.Record) (Out, error) {
	reply, err := c.Run(query, nil)
	if err != nil {
		return Out{}, err
	}
	recs, term, err := c.PullAll()
	if err != nil {
		return Out{}, err
	}
	*slot = recs
	out := Out{Key: uint64(len(recs)), Ref: slot}
	if _, ok := reply.(*proto.Success); ok {
		out.Key |= boltRunOK
	}
	if _, ok := term.(*proto.Success); ok {
		out.Key |= boltPullOK
	}
	return out, nil
}

// boltRecords returns Out{Key: len(recs), Val: sum of every record's first
// value}, flagging boltNonInt when a record's first value is not an integer.
func boltRecords(recs []*proto.Record) Out {
	out := Out{Key: uint64(len(recs))}
	for _, r := range recs {
		if len(r.Data) == 0 {
			out.Key |= boltNonInt
			continue
		}
		v, ok := r.Data[0].(int64)
		if !ok {
			out.Key |= boltNonInt
			continue
		}
		out.Val += uint64(v) //nolint:gosec // G115: two's-complement sum; Check compares it bit for bit
	}
	return out
}

// boltResolve completes a Bolt operation's Out from the records its Ref slot
// holds: the first-column sum is added to Val, which the operation leaves 0,
// and Key gains boltNonInt when a record's first value is not an integer. An
// Out without a slot is returned unchanged.
func boltResolve(out Out) Out {
	slot, ok := out.Ref.(*[]*proto.Record)
	if !ok {
		return out
	}
	r := boltRecords(*slot)
	out.Key |= r.Key &^ 0xFFFFFFFF
	out.Val += r.Val
	out.Ref = nil
	return out
}

// checkBolt returns a [Check] requiring every flag in want, no boltNonInt,
// rows records and a first-column sum of sum.
func checkBolt(want, rows, sum uint64) Check {
	return func(worker, iter int, out Out) (uint64, error) {
		out = boltResolve(out)
		flags, n := out.Key&^0xFFFFFFFF, out.Key&0xFFFFFFFF
		if flags != want {
			return 0, outputErr(worker, iter, "Bolt reply flags %#x, want %#x (a clear bit is a non-SUCCESS reply)", flags>>32, want>>32)
		}
		if n != rows || out.Val != sum {
			return 0, outputErr(worker, iter, "Bolt returned %d records summing to %d, want %d summing to %d", n, out.Val, rows, sum)
		}
		return Digest(kindRun, out.Key, out.Val), nil
	}
}

// --- Per-worker ledgers -----------------------------------------------------

// writeLedger records, per worker and key, how many writes a [Check] has
// confirmed, so a later read by the same worker can be required to observe
// them. Each worker touches only its own slot, in its own operation order.
type writeLedger struct {
	slots *perWorker[map[uint64]int64]
}

func newWriteLedger() writeLedger { return writeLedger{slots: newPerWorker[map[uint64]int64]()} }

// add records one confirmed write of key by worker and returns the worker's
// total for key.
func (l writeLedger) add(worker int, key uint64) (int64, error) {
	m, err := l.slots.get(worker)
	if err != nil {
		return 0, err
	}
	if *m == nil {
		*m = make(map[uint64]int64)
	}
	(*m)[key]++
	return (*m)[key], nil
}

// own returns how many writes of key worker has confirmed.
func (l writeLedger) own(worker int, key uint64) (int64, error) {
	m, err := l.slots.get(worker)
	if err != nil {
		return 0, err
	}
	return (*m)[key], nil
}

// --- Search references ------------------------------------------------------

// bfsLimit bounds every search-bfs-csr walk.
const bfsLimit = 512

// bfsOut packs a bounded BFS's output: Key = visited count. The operation's
// visitor only counts; the reference walk's node-id sum is Check's own.
func bfsOut(seen uint64) Out { return Out{Key: seen} }

// bfsScratch is one worker's reusable reference-BFS state: a generation-stamped
// visited table, so no Check clears or allocates it.
type bfsScratch struct {
	mark  []uint32
	gen   uint32
	queue []graph.NodeID
}

// referenceBFS walks c from src in plain FIFO order, visiting at most limit
// nodes, and returns the same packed output the operation reports. It is the
// independent reference for search.BFS, whose visit order is documented as
// non-decreasing depth and was measured to equal FIFO order on this graph.
func referenceBFS(c *csr.CSR[float64], src graph.NodeID, limit int, s *bfsScratch) Out {
	n := csrSlots(c)
	if len(s.mark) < n {
		s.mark = make([]uint32, n)
		s.gen = 0
	}
	s.gen++
	if s.gen == 0 {
		clear(s.mark)
		s.gen = 1
	}
	s.queue = append(s.queue[:0], src)
	s.mark[src] = s.gen
	var seen uint64
	for head := 0; head < len(s.queue) && int(seen) < limit; head++ {
		u := s.queue[head]
		seen++
		for v := range c.NeighboursByID(u) {
			if s.mark[v] != s.gen {
				s.mark[v] = s.gen
				s.queue = append(s.queue, v)
			}
		}
	}
	return bfsOut(seen)
}

// csrSlots is the NodeID range of c: its slot count, which exceeds Order when
// the NodeID packing leaves ghost slots (seedCSR leaves some below Order too).
func csrSlots(c *csr.CSR[float64]) int { return len(c.VerticesSlice()) - 1 }

// ssspCertificate verifies that d holds the exact shortest-path distances from
// src over c, with positive weights, without a second shortest-path run:
//
//   - d(src) = 0;
//   - every edge (u,v,w) out of a reached node u reaches v with
//     d(v) <= d(u)+w, so the reached set is closed under out-edges and holds
//     every node reachable from src;
//   - every reached node but src has an in-edge with d(v) = d(u)+w from a
//     reached u, so following tight edges back strictly lowers the distance
//     and ends at src: every reached distance is attained by a real path.
//
// Together these certify that the reached set is exactly the set reachable
// from src and that every distance is optimal. tight must hold csrSlots(c)
// entries. It returns the number of reached nodes and the sum of their
// distances, which are integral for the seed weights and so summed exactly.
func ssspCertificate(c *csr.CSR[float64], src graph.NodeID, d interface {
	Distance(graph.NodeID) (float64, bool)
}, tight []bool,
) (reached, sum uint64, err error) {
	n := csrSlots(c)
	if ds, ok := d.Distance(src); !ok || ds != 0 {
		return 0, 0, fmt.Errorf("distance to the source %d is %v (reached %v), want 0", src, ds, ok)
	}
	clear(tight[:n])
	var total float64
	for u := range n {
		du, ok := d.Distance(graph.NodeID(u))
		if !ok {
			continue
		}
		if du != math.Trunc(du) || du < 0 {
			return 0, 0, fmt.Errorf("node %d at distance %v over positive integral weights", u, du)
		}
		reached++
		total += du
		for v, w := range c.NeighboursByID(graph.NodeID(u)) {
			dv, ok := d.Distance(v)
			switch {
			case !ok:
				return 0, 0, fmt.Errorf("edge %d->%d leaves the reached set: %d is reachable but unreached", u, v, v)
			case dv > du+w:
				return 0, 0, fmt.Errorf("edge %d->%d (w %v) violates d(%d)=%v > d(%d)+w=%v", u, v, w, v, dv, u, du+w)
			case dv == du+w:
				tight[v] = true
			}
		}
	}
	for v := range n {
		if _, ok := d.Distance(graph.NodeID(v)); ok && graph.NodeID(v) != src && !tight[v] {
			return 0, 0, fmt.Errorf("node %d has no tight in-edge: its distance is not attained", v)
		}
	}
	return reached, uint64(total), nil
}

// referencePageRank is an independent textbook power iteration (push form,
// dangling mass redistributed over the live nodes, L1 convergence test) over
// c, returning the ranks and the iteration count.
func referencePageRank(c *csr.CSR[float64], damping, tol float64, maxIter int) ([]float64, int) {
	verts := c.VerticesSlice()
	n := len(verts) - 1
	outdeg := make([]int, n)
	live := make([]bool, n)
	for u := range n {
		for v := range c.NeighboursByID(graph.NodeID(u)) {
			outdeg[u]++
			live[u], live[v] = true, true
		}
	}
	nLive := 0
	for _, l := range live {
		if l {
			nLive++
		}
	}
	cur, next := make([]float64, n), make([]float64, n)
	for i := range n {
		if live[i] {
			cur[i] = 1 / float64(nLive)
		}
	}
	for it := 1; it <= maxIter; it++ {
		var dangling float64
		for i := range n {
			if live[i] && outdeg[i] == 0 {
				dangling += cur[i]
			}
		}
		base := (1-damping)/float64(nLive) + damping*dangling/float64(nLive)
		for i := range n {
			next[i] = 0
			if live[i] {
				next[i] = base
			}
		}
		for u := range n {
			if outdeg[u] == 0 {
				continue
			}
			share := damping * cur[u] / float64(outdeg[u])
			for v := range c.NeighboursByID(graph.NodeID(u)) {
				next[v] += share
			}
		}
		var delta float64
		for i := range n {
			delta += math.Abs(next[i] - cur[i])
		}
		cur, next = next, cur
		if delta < tol {
			return cur, it
		}
	}
	return cur, maxIter
}

// --- Secondary indexes ------------------------------------------------------

// checkIndexRW returns the [Check] of the btree and hash read/write workloads
// over keys seeded keys.
//
// Output: a write is Out{Key: k}, after which the index must hold at least two
// nodes under k (the seeded node k and this worker's node keys+worker), which
// the Check confirms by reading the index outside the timed region. A read is
// Out{Key: k, Val: Cardinality(k)}. Concurrent writers can add their own node
// to k at any moment, so the cardinality depends on scheduling: it is verified
// against its sound bounds, 1 (the seeded node) to 1+maxWorkers (one distinct
// node per possible writer), and only (kind, k) is digested.
func checkIndexRW(keys, writeEvery int, card func(int64) uint64) Check {
	return func(worker, iter int, out Out) (uint64, error) {
		return verifyIndexRW(keys, writeEvery, card, worker, iter, out)
	}
}

// replicaIndexCheck is [checkIndexRW] for a ceiling arm, whose cardinality
// function depends on the replica the worker meets.
func replicaIndexCheck(cardOf func(worker int) func(int64) uint64) Check {
	return func(worker, iter int, out Out) (uint64, error) {
		return verifyIndexRW(ceilingIndexKeys, ceilingWriteEvery, cardOf(worker), worker, iter, out)
	}
}

func verifyIndexRW(keys, writeEvery int, card func(int64) uint64, worker, iter int, out Out) (uint64, error) {
	k := uint64((worker*7919 + iter) % keys) //nolint:gosec // G115: non-negative
	if out.Key != k {
		return 0, outputErr(worker, iter, "addressed key %d, want %d", out.Key, k)
	}
	if (worker+iter)%writeEvery == 0 {
		if c := card(int64(k)); c < 2 { //nolint:gosec // G115: k < keys
			return 0, outputErr(worker, iter, "after inserting node %d under key %d the index holds %d node(s), want >= 2", keys+worker, k, c)
		}
		return Digest(kindWrite, k), nil
	}
	if out.Val < 1 || out.Val > 1+maxWorkers {
		return 0, outputErr(worker, iter, "Cardinality(%d) = %d, want 1..%d", k, out.Val, 1+maxWorkers)
	}
	return Digest(kindRead, k), nil
}

// checkCountRW returns the [Check] of the count-store workloads; rtOf is the
// relationship type an operation addresses, and every type is seeded with one
// edge.
//
// Output: a write is Out{Key: rt} and a read is Out{Key: rt, Val: CountE(rt)}.
// Other workers' writes make the count depend on scheduling, so a read is
// verified against its sound lower bound: the seeded edge plus every write
// this worker made to rt and had confirmed, which a correct store must show
// it (each worker's operations are sequential). A write is confirmed by
// reading the count outside the timed region against the same bound. Only
// (kind, rt) is digested.
func checkCountRW(rtOf func(worker, iter int) uint32, writeEvery int, countE func(uint32) int64) Check {
	verify := checkCountRWLedger(rtOf, writeEvery, newWriteLedger())
	return func(worker, iter int, out Out) (uint64, error) {
		return verify(countE, worker, iter, out)
	}
}

// checkCountRWLedger is [checkCountRW] with the count function supplied per
// call, so a ceiling arm can pass the replica the worker meets.
func checkCountRWLedger(rtOf func(worker, iter int) uint32, writeEvery int, ledger writeLedger) func(countE func(uint32) int64, worker, iter int, out Out) (uint64, error) {
	return func(countE func(uint32) int64, worker, iter int, out Out) (uint64, error) {
		rt := uint64(rtOf(worker, iter))
		if out.Key != rt {
			return 0, outputErr(worker, iter, "addressed relationship type %d, want %d", out.Key, rt)
		}
		if (worker+iter)%writeEvery == 0 {
			own, err := ledger.add(worker, rt)
			if err != nil {
				return 0, err
			}
			if c := countE(uint32(rt)); c < 1+own { //nolint:gosec // G115: rt came from a uint32
				return 0, outputErr(worker, iter, "after %d own write(s) CountE(%d) = %d, want >= %d", own, rt, c, 1+own)
			}
			return Digest(kindWrite, rt), nil
		}
		own, err := ledger.own(worker, rt)
		if err != nil {
			return 0, err
		}
		if int64(out.Val) < 1+own { //nolint:gosec // G115: Val came from a positive int64
			return 0, outputErr(worker, iter, "CountE(%d) = %d after %d own write(s), want >= %d", rt, out.Val, own, 1+own)
		}
		return Digest(kindRead, rt), nil
	}
}

// hotRT is the one relationship type index-count-hot addresses.
func hotRT(int, int) uint32 { return 1 }

// spreadRT returns the relationship type an index-count-spread operation
// addresses among types.
func spreadRT(types int) func(worker, iter int) uint32 {
	return func(worker, iter int) uint32 {
		return uint32((worker*7919 + iter) % types) //nolint:gosec // G115: non-negative and below types
	}
}

// --- Metrics ----------------------------------------------------------------

// The emissions one metrics-emit operation records in Out.Key.
const (
	metricsEmitCounter uint64 = 1 << iota
	metricsEmitLatency
	metricsEmitGauge
)

// metricsTally is one worker's confirmed emissions per metric-name suffix.
type metricsTally struct {
	ops, latencies map[string]uint64
	latencyMicros  map[string]uint64
	gauges         map[string]map[uint64]bool
}

// checkMetrics returns the [Check] and the Final of the metrics-emit
// workloads over reg, whose operations emit under the metric names suffixed by
// suffixes[worker%len(suffixes)].
//
// The facade returns nothing, so the Check verifies that an operation recorded
// exactly the emissions its (worker, iter) calls for and tallies them per
// worker; it digests (mask, latency), a function of (worker, iter). Final then
// verifies the registry's end state against the tallies: every counter equals
// the operations that incremented it, every histogram's count equals the
// latencies observed and its sum their total (within the 6 significant digits
// the text exposition prints), and every gauge holds one of the values
// written to it. Final is meaningful only after Check ran for every operation.
func checkMetrics(reg interface{ WriteText(io.Writer) error }, suffixes []string) (Check, func() error) {
	tallies := newPerWorker[metricsTally]()
	check := func(worker, iter int, out Out) (uint64, error) {
		want := metricsEmitCounter
		var lat uint64
		if (worker+iter)%metricsLatencyEvery == 0 {
			want |= metricsEmitLatency
			lat = uint64(iter % 1000) //nolint:gosec // G115: non-negative
		}
		if (worker+iter)%metricsGaugeEvery == 0 {
			want |= metricsEmitGauge
		}
		if out.Key != want || out.Val != lat {
			return 0, outputErr(worker, iter, "emissions %#x latency %dus, want %#x latency %dus", out.Key, out.Val, want, lat)
		}
		t, err := tallies.get(worker)
		if err != nil {
			return 0, err
		}
		if t.ops == nil {
			t.ops, t.latencies, t.latencyMicros = map[string]uint64{}, map[string]uint64{}, map[string]uint64{}
			t.gauges = map[string]map[uint64]bool{}
		}
		sfx := suffixes[worker%len(suffixes)]
		t.ops[sfx]++
		if want&metricsEmitLatency != 0 {
			t.latencies[sfx]++
			t.latencyMicros[sfx] += lat
		}
		if want&metricsEmitGauge != 0 {
			if t.gauges[sfx] == nil {
				t.gauges[sfx] = map[uint64]bool{}
			}
			t.gauges[sfx][uint64(iter)] = true //nolint:gosec // G115: non-negative
		}
		return Digest(kindEmit, out.Key, out.Val), nil
	}
	final := func() error {
		ops, lats, micros := map[string]uint64{}, map[string]uint64{}, map[string]uint64{}
		gauges := map[string]map[uint64]bool{}
		tallies.each(func(t *metricsTally) {
			for k, v := range t.ops {
				ops[k] += v
			}
			for k, v := range t.latencies {
				lats[k] += v
			}
			for k, v := range t.latencyMicros {
				micros[k] += v
			}
			for k, set := range t.gauges {
				if gauges[k] == nil {
					gauges[k] = map[uint64]bool{}
				}
				for g := range set {
					gauges[k][g] = true
				}
			}
		})
		var buf bytes.Buffer
		if err := reg.WriteText(&buf); err != nil {
			return fmt.Errorf("metrics: render registry: %w", err)
		}
		samples := parseExposition(buf.String())
		var errs []error
		for sfx, n := range ops {
			name := exposedName("bench.contention.ops" + sfx)
			if got, ok := samples[name]; !ok || got != float64(n) {
				errs = append(errs, fmt.Errorf("%w: counter %s = %v (present %v), want %d", ErrOutput, name, got, ok, n))
			}
		}
		for sfx, n := range lats {
			name := exposedName("bench.contention.latency" + sfx)
			if got, ok := samples[name+"_count"]; !ok || got != float64(n) {
				errs = append(errs, fmt.Errorf("%w: histogram %s count = %v (present %v), want %d", ErrOutput, name, got, ok, n))
			}
			wantSum := float64(micros[sfx]) / 1e6
			if got := samples[name+"_sum"]; math.Abs(got-wantSum) > 1e-5*math.Max(wantSum, 1e-6) {
				errs = append(errs, fmt.Errorf("%w: histogram %s sum = %vs, want %vs", ErrOutput, name, got, wantSum))
			}
		}
		for sfx, set := range gauges {
			name := exposedName("bench.contention.gauge" + sfx)
			got, ok := samples[name]
			hit := false
			for g := range set {
				if math.Abs(got-float64(g)) <= 1e-5*math.Max(float64(g), 1) {
					hit = true
					break
				}
			}
			if !ok || !hit {
				errs = append(errs, fmt.Errorf("%w: gauge %s = %v (present %v), not a value written to it", ErrOutput, name, got, ok))
			}
		}
		return errors.Join(errs...)
	}
	return check, final
}

// exposedName is the Prometheus exposition name of a dotted metric name: every
// byte outside [A-Za-z0-9_:] becomes '_', as the registry renders it. The
// metric names used here start with a letter.
func exposedName(name string) string {
	b := []byte(name)
	for i, c := range b {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != ':' {
			b[i] = '_'
		}
	}
	return string(b)
}

// parseExposition returns the unlabelled samples of a Prometheus text
// exposition by name. Comment, labelled and malformed lines are skipped.
func parseExposition(text string) map[string]float64 {
	out := map[string]float64{}
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || strings.ContainsRune(line, '{') {
			continue
		}
		name, val, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
		if err != nil {
			continue
		}
		out[name] = v
	}
	return out
}
