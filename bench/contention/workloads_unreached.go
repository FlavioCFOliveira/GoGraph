package contention

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/generation"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/label"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics/prometheus"
)

// unreachedWorkloads drive the three module surfaces that rmp #2679 recorded as
// never having been driven directly: graph/generation, the index Manager
// (graph/index/manager.go), and internal/metrics.
//
// Each is driven at its own API rather than through a query, because that is
// the only way the surface's own synchronisation can be attributed: reached
// through Cypher, every one of them sits under the write barrier and its
// contribution is indistinguishable from the barrier's.
func unreachedWorkloads() []Workload {
	return []Workload{
		generationWorkload(),
		indexManagerWorkload(),
		metricsWorkload(),
	}
}

// generationPublishEvery is the reciprocal of the publish fraction: one
// operation in this many publishes a new generation, the rest acquire, read and
// release the current one.
//
// It is 1000, not the 10 the index workloads use, because the package
// documents itself as "the read-mostly equivalent of an MVCC snapshot" and a
// 10% publish rate would measure a workload nothing would ever run. The
// ceiling probe varies it rather than the baseline guessing at it.
const generationPublishEvery = 1000

// generationCSRNodes is the size of the immutable CSR the generation workload
// publishes and reads.
const generationCSRNodes = 20000

// generationWorkload drives [generation.Publisher]: a lock-free
// acquire/read/release read path over an [atomic.Pointer], a per-generation
// refcount, and a publishMu that serialises publishers.
//
// The read path takes no lock at all, so a mutex profile is expected to be
// SILENT here even if the workload scales badly — the refcount is one atomic
// on one cache line shared by every reader, and cache-line coherence is not a
// lock. That asymmetry is the reason this workload exists: a surface can be
// contended without a single blocked nanosecond, and only the scaling column
// can say so.
func generationWorkload() Workload {
	return Workload{
		Name:    "generation-publish-read",
		Surface: "graph/generation Publisher, graph/csr",
		// Measured: 150M operations/s at level 1, so 60M keeps the level-1
		// window near 0.4 s while the contended rungs above it run for
		// seconds. A smaller count made the level-1 window 133 ms, and every
		// scaling ratio in the column divides by that number.
		Ops: 60000000,
		Setup: func(_ string) (Fixture, error) {
			c := seedCSR(generationCSRNodes)
			p := generation.New(c)
			op := func(_ context.Context, worker, iter int) (Out, error) {
				return generationOp(p, c, worker, iter)
			}
			teardown := func() error {
				p.Close()
				return nil
			}
			return Fixture{Op: op, Check: checkGeneration(c.Order()), Teardown: teardown}, nil
		},
	}
}

// generationOp is one generation-publish-read operation. It is a named
// function because the ceiling arm must run the IDENTICAL body against an
// unshared publisher; two copies of it would let the arms drift apart and the
// ratio between them would then measure the drift.
//
// Output: Out{Key: 1 when the generation published or acquired holds the
// fixture's CSR, Val: 0 for a publish, the acquired CSR's order for a read}.
func generationOp[W any](p *generation.Publisher[W], c *csr.CSR[W], worker, iter int) (Out, error) {
	if (worker+iter)%generationPublishEvery == 0 {
		// Republishing the SAME immutable CSR: the workload is about the
		// publish protocol and the refcount handover, not about building a
		// snapshot.
		g, err := p.Publish(c)
		if err != nil {
			return Out{}, fmt.Errorf("generation: publish: %w", err)
		}
		return Out{Key: sameCSR(g.CSR(), c)}, nil
	}
	g := p.Acquire()
	if g == nil {
		return Out{}, errors.New("generation: Acquire returned nil")
	}
	// One real read through the held generation, so the acquire is not dead
	// work the compiler could sink.
	held := g.CSR()
	n := held.Order()
	p.Release(g)
	if n == 0 {
		return Out{}, errors.New("generation: acquired an empty CSR")
	}
	return Out{Key: sameCSR(held, c), Val: n}, nil
}

// sameCSR reports pointer identity as 1 or 0.
func sameCSR[W any](a, b *csr.CSR[W]) uint64 {
	if a == b {
		return 1
	}
	return 0
}

// checkGeneration verifies a generation-publish-read operation: every
// generation, published or acquired, holds the one CSR the fixture publishes,
// and a read sees its full order. Which generation a read acquires depends on
// scheduling, but every generation holds the same CSR, so the output is
// deterministic and digested whole.
func checkGeneration(order uint64) Check {
	return func(worker, iter int, out Out) (uint64, error) {
		if out.Key != 1 {
			return 0, outputErr(worker, iter, "generation holds a CSR other than the one published")
		}
		if (worker+iter)%generationPublishEvery == 0 {
			if out.Val != 0 {
				return 0, outputErr(worker, iter, "publish reported value %d, want 0", out.Val)
			}
			return Digest(kindPublish, out.Key), nil
		}
		if out.Val != order {
			return 0, outputErr(worker, iter, "acquired CSR of order %d, want %d", out.Val, order)
		}
		return Digest(kindRead, out.Key, out.Val), nil
	}
}

const (
	// indexManagerSubscribers is how many real subscribers the Manager fans
	// each change out to.
	indexManagerSubscribers = 3
	// indexManagerReadEvery is the reciprocal of the Manager-only read
	// fraction: one operation in this many asks the Manager about itself
	// (GetIndex + Count) instead of pushing a change through it.
	indexManagerReadEvery = 10
	// indexManagerDDLEvery is the reciprocal of the DDL fraction: one
	// operation in this many creates and drops an index, taking the
	// Manager's EXCLUSIVE lock. DDL under load is the only way that lock is
	// ever taken while the fan-out is running.
	indexManagerDDLEvery = 2000
	// indexManagerLabels bounds the per-worker label space so the
	// subscribers' postings stay bounded over a long window.
	indexManagerLabels = 16
	// indexManagerNodes bounds the node space each change names.
	indexManagerNodes = 1024
)

// indexManagerWorkload drives [index.Manager], the fan-out point that owns one
// sync.RWMutex over every registered subscriber.
//
// # The subscribers are deliberately made easy
//
// Every change names a label drawn from the CALLING WORKER's own disjoint label
// space, so the label indexes' per-entry locks are as uncontended as this
// harness can make them. That is the experimental design, not an oversight: the
// label index's own synchronisation was already measured (rmp #2685, and the
// per-entry rework at commit df7755fc), and leaving it contended here would
// bury the Manager's shared lock underneath it. What remains shared between
// workers is the Manager's RWMutex and nothing else.
//
// [label.NewNodeIndex] is used as the subscriber because it reacts to
// OpAddNodeLabel with no binding to configure; the hash and B-tree indexes
// ignore every change until a Binding is installed, so an unbound one would
// have made the fan-out vacuous.
func indexManagerWorkload() Workload {
	return Workload{
		Name:    "index-manager-fanout",
		Surface: "graph/index Manager fan-out (one RWMutex), graph/index/label",
		Ops:     8000000,
		Setup: func(_ string) (Fixture, error) {
			m, err := newIndexManager()
			if err != nil {
				return Fixture{}, err
			}
			names := newDDLNames()
			op := func(_ context.Context, worker, iter int) (Out, error) {
				return indexManagerOp(m, names, worker, iter)
			}
			return Fixture{Prepare: names.prepare, Op: op, Check: checkIndexManager(m), Teardown: noTeardown}, nil
		},
	}
}

// indexManagerOp is one index-manager-fanout operation. It is a named function
// for the same reason [generationOp] is: the ceiling arm must run the identical
// body against an unshared Manager.
//
// Output: a DDL operation is Out{Key: kindDDL, Val: len(ListIndexes()) while
// its own index existed}; a read is Out{Key: kindRead, Val: Count()}; a change
// is Out{Key: label, Val: node}. See [checkIndexManager].
func indexManagerOp(m *index.Manager, names ddlNames, worker, iter int) (Out, error) {
	switch {
	case (worker+iter)%indexManagerDDLEvery == 0:
		// Names are per worker AND per iteration, so two workers never collide
		// on the same name and ErrIndexExists is a real defect rather than an
		// expected race. Prepare formatted it (ddlNames.prepare).
		name, err := names.name(worker)
		if err != nil {
			return Out{}, err
		}
		if err := m.CreateIndex(name, label.NewNodeIndex()); err != nil {
			return Out{}, fmt.Errorf("CreateIndex: %w", err)
		}
		n := len(m.ListIndexes())
		if n < indexManagerSubscribers {
			return Out{}, fmt.Errorf("ListIndexes returned %d, want >= %d", n, indexManagerSubscribers)
		}
		return Out{Key: kindDDL, Val: uint64(n)}, m.DropIndex(name)
	case (worker+iter)%indexManagerReadEvery == 0:
		if _, err := m.GetIndex("label-0"); err != nil {
			return Out{}, fmt.Errorf("GetIndex: %w", err)
		}
		c := m.Count()
		if c < indexManagerSubscribers {
			return Out{}, fmt.Errorf("Manager.Count() = %d, want >= %d", c, indexManagerSubscribers)
		}
		return Out{Key: kindRead, Val: uint64(c)}, nil
	default:
		// Disjoint per worker: see the doc comment on [indexManagerWorkload].
		lbl, node := indexManagerChange(worker, iter)
		m.Apply(index.Change{
			Op:    index.OpAddNodeLabel,
			Label: lbl,
			Node:  node,
		})
		return Out{Key: uint64(lbl), Val: uint64(node)}, nil
	}
}

// indexManagerChange is the (label, node) one change operation applies.
func indexManagerChange(worker, iter int) (uint32, graph.NodeID) {
	return uint32(worker*indexManagerLabels + iter%indexManagerLabels), //nolint:gosec // G115: bounded by the loop indices
		graph.NodeID(uint64(iter % indexManagerNodes)) //nolint:gosec // G115: bounded by indexManagerNodes
}

// indexManagerDDLName is the index one DDL operation creates and drops.
func indexManagerDDLName(worker, iter int) string { return fmt.Sprintf("ddl-%d-%d", worker, iter) }

// ddlNames holds, per worker, the index name of that worker's next
// index-manager-fanout DDL operation: its [Prepare] (prepare) formats the
// name outside the timed operation, which only reads it (name).
type ddlNames struct {
	slots *perWorker[string]
}

func newDDLNames() ddlNames { return ddlNames{slots: newPerWorker[string]()} }

// prepare is the [Prepare] of index-manager-fanout: a DDL operation's name is
// formatted into its worker's slot; other operations bind nothing.
func (d ddlNames) prepare(worker, iter int) error {
	if (worker+iter)%indexManagerDDLEvery != 0 {
		return nil
	}
	s, err := d.slots.get(worker)
	if err != nil {
		return err
	}
	*s = indexManagerDDLName(worker, iter)
	return nil
}

// name returns the name prepare formatted for worker's operation.
func (d ddlNames) name(worker int) (string, error) {
	s, err := d.slots.get(worker)
	if err != nil {
		return "", err
	}
	if *s == "" {
		return "", errNotPrepared
	}
	return *s, nil
}

// newIndexManager builds a Manager with its [indexManagerSubscribers] label
// indexes.
func newIndexManager() (*index.Manager, error) {
	m := index.NewManager()
	for i := range indexManagerSubscribers {
		if err := m.CreateIndex(fmt.Sprintf("label-%d", i), label.NewNodeIndex()); err != nil {
			return nil, fmt.Errorf("CreateIndex: %w", err)
		}
	}
	return m, nil
}

// checkIndexManager returns the [Check] of index-manager-fanout over m.
//
// A change must have reached every subscriber: the Check reads each label
// index outside the timed region and requires the node under the label, which
// no other worker can add or remove (label spaces are disjoint). The DDL and
// read outputs count indexes other workers create and drop concurrently, so
// they are verified against their sound bounds and only their kind is
// digested: a DDL saw its own index plus the subscribers (at least
// subscribers+1, at most subscribers+maxWorkers), and its index must be gone
// after the drop; a read saw subscribers..subscribers+maxWorkers.
func checkIndexManager(m *index.Manager) Check {
	return func(worker, iter int, out Out) (uint64, error) {
		switch {
		case (worker+iter)%indexManagerDDLEvery == 0:
			if out.Key != kindDDL || out.Val < indexManagerSubscribers+1 || out.Val > indexManagerSubscribers+maxWorkers {
				return 0, outputErr(worker, iter, "DDL output kind %d, %d indexes; want %d..%d", out.Key, out.Val,
					indexManagerSubscribers+1, indexManagerSubscribers+maxWorkers)
			}
			if _, err := m.GetIndex(indexManagerDDLName(worker, iter)); err == nil {
				return 0, outputErr(worker, iter, "index %s still registered after DropIndex", indexManagerDDLName(worker, iter))
			}
			return Digest(kindDDL), nil
		case (worker+iter)%indexManagerReadEvery == 0:
			if out.Key != kindRead || out.Val < indexManagerSubscribers || out.Val > indexManagerSubscribers+maxWorkers {
				return 0, outputErr(worker, iter, "read output kind %d, Count %d; want %d..%d", out.Key, out.Val,
					indexManagerSubscribers, indexManagerSubscribers+maxWorkers)
			}
			return Digest(kindRead), nil
		default:
			lbl, node := indexManagerChange(worker, iter)
			if out.Key != uint64(lbl) || out.Val != uint64(node) {
				return 0, outputErr(worker, iter, "applied (%d, %d), want (%d, %d)", out.Key, out.Val, lbl, node)
			}
			for i := range indexManagerSubscribers {
				sub, err := m.GetIndex(fmt.Sprintf("label-%d", i))
				if err != nil {
					return 0, outputErr(worker, iter, "subscriber label-%d: %v", i, err)
				}
				li, ok := sub.(*label.Index)
				if !ok || !li.Has(lbl, node) {
					return 0, outputErr(worker, iter, "subscriber label-%d (%T) lacks node %d under label %d", i, sub, node, lbl)
				}
			}
			return Digest(kindApply, out.Key, out.Val), nil
		}
	}
}

// metricsWorkload drives internal/metrics with a REAL backend installed.
//
// # Driving it as shipped would measure nothing
//
// The default backend is a no-op behind an atomic.Pointer, so every call is a
// pointer load and an empty method. That is worth knowing and is not worth a
// workload. What a consumer actually runs is the Prometheus-compatible backend,
// so the workload installs [prometheus.New] and drives the three Backend
// methods through the package-level entry points every wired call site uses.
//
// # It mutates process-global state
//
// [metrics.SetBackend] is process-global. That is safe here only because the
// observatory runs exactly one workload per child process (see the package
// documentation); the teardown restores the no-op default so an in-process
// caller — a unit test — cannot leak the registry into a later measurement.
//
// # No clock is read
//
// [metrics.Time] would put a time.Now pair inside the measured operation and
// the clock would then dominate the backend. The latency observation is fed a
// synthetic duration instead, so what is measured is the histogram, which is
// what the surface is.
func metricsWorkload() Workload {
	return Workload{
		Name:    "metrics-emit",
		Surface: "internal/metrics, internal/metrics/prometheus registry",
		Ops:     40000000,
		Setup: func(_ string) (Fixture, error) {
			reg := prometheus.New()
			metrics.SetBackend(reg)
			names := newMetricNames("")
			op := func(_ context.Context, worker, iter int) (Out, error) {
				return metricsOp(names, worker, iter), nil
			}
			teardown := func() error {
				metrics.SetBackend(nil)
				return nil
			}
			check, final := checkMetrics(reg, []string{""})
			return Fixture{Op: op, Check: check, Final: final, Teardown: teardown}, nil
		},
	}
}

const (
	// metricsLatencyEvery and metricsGaugeEvery are the reciprocals of the
	// latency-observation and gauge fractions. Every operation increments the
	// counter; the other two are sampled, because that is the ratio the wired
	// call sites emit at (a latency per call, a counter only on the error
	// path, a gauge only on a reclamation pass).
	metricsLatencyEvery = 4
	metricsGaugeEvery   = 16
)

// metricNames are the three metric names one metrics-emit operation emits
// to, each the base name followed by a suffix, built by the fixture so the
// timed operation concatenates none.
type metricNames struct{ ops, latency, gauge string }

func newMetricNames(suffix string) metricNames {
	return metricNames{
		ops:     "bench.contention.ops" + suffix,
		latency: "bench.contention.latency" + suffix,
		gauge:   "bench.contention.gauge" + suffix,
	}
}

// metricsOp is one metrics-emit operation. The names carry a suffix
// appended to every metric name, which is how the ceiling arm gives each replica its own counter
// through the same shared registry; the base workload passes "".
//
// The facade returns nothing, so an operation's Out records the emissions it
// made: Out{Key: emission mask (1 counter, 2 latency, 4 gauge), Val: the
// latency in microseconds}. The emissions are verified as an end state by
// [checkMetrics]'s Final against the registry.
func metricsOp(n metricNames, worker, iter int) Out {
	metrics.IncCounter(n.ops, 1)
	out := Out{Key: metricsEmitCounter}
	if (worker+iter)%metricsLatencyEvery == 0 {
		metrics.ObserveLatency(n.latency,
			time.Duration(iter%1000)*time.Microsecond)
		out.Key |= metricsEmitLatency
		out.Val = uint64(iter % 1000) //nolint:gosec // G115: non-negative
	}
	if (worker+iter)%metricsGaugeEvery == 0 {
		metrics.SetGauge(n.gauge, float64(iter))
		out.Key |= metricsEmitGauge
	}
	return out
}
