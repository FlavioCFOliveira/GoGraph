package server_test

import (
	"net"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// labelledServerProbe records labelled counters by "<name><labels>" and the
// last value of every gauge.
type labelledServerProbe struct {
	mu     sync.Mutex
	c      map[string]uint64
	gauges map[string]float64
}

func (p *labelledServerProbe) IncCounter(n string, d uint64) {
	p.IncCounterLabelled(n, cmetrics.Labels{}, d)
}
func (p *labelledServerProbe) ObserveLatency(string, time.Duration) {}
func (p *labelledServerProbe) SetGauge(n string, v float64) {
	p.mu.Lock()
	p.gauges[n] = v
	p.mu.Unlock()
}
func (p *labelledServerProbe) IncCounterLabelled(n string, ls cmetrics.Labels, d uint64) {
	p.mu.Lock()
	p.c[n+ls.String()] += d
	p.mu.Unlock()
}
func (p *labelledServerProbe) ObserveLatencyLabelled(string, cmetrics.Labels, time.Duration) {}
func (p *labelledServerProbe) SetGaugeLabelled(string, cmetrics.Labels, float64)             {}

func (p *labelledServerProbe) counter(s string) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.c[s]
}

func (p *labelledServerProbe) gauge(s string) (float64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	v, ok := p.gauges[s]
	return v, ok
}

// TestServerMetrics_FailuresByClassification drives one FAILURE over the wire
// and requires it on its classification's series and on no other.
func TestServerMetrics_FailuresByClassification(t *testing.T) {
	probe := &labelledServerProbe{c: map[string]uint64{}, gauges: map[string]float64{}}
	cmetrics.SetBackend(probe)
	t.Cleanup(func() { cmetrics.SetBackend(nil) })

	addr := startTestServer(t, server.Options{ConnTimeout: 5 * time.Second})
	c := newBoltTestClient(t, addr)
	c.negotiate(t)
	c.hello(t)
	c.sendRequest(t, &proto.Run{Query: "RETURN (", Extra: map[string]any{}})
	f := c.recvFailure(t)
	if want := "Neo.ClientError.Statement.SyntaxError"; f.Code != want {
		t.Fatalf("FAILURE code = %q, want %q", f.Code, want)
	}
	if got := probe.counter(`bolt.server.failures{classification="ClientError"}`); got != 1 {
		t.Errorf("failures{ClientError} = %d, want 1", got)
	}
	for _, other := range []string{"DatabaseError", "TransientError", "ClientNotification", "other"} {
		if got := probe.counter(`bolt.server.failures{classification="` + other + `"}`); got != 0 {
			t.Errorf("failures{%s} = %d, want 0", other, got)
		}
	}
	c.close(t)
}

// TestServerMetrics_ConnectionSlots pins the MaxConnections semaphore's
// utilisation gauges: capacity at Serve, in_use rising on admission and falling
// back to zero on release.
func TestServerMetrics_ConnectionSlots(t *testing.T) {
	probe := &labelledServerProbe{c: map[string]uint64{}, gauges: map[string]float64{}}
	cmetrics.SetBackend(probe)
	t.Cleanup(func() { cmetrics.SetBackend(nil) })

	addr := startTestServer(t, server.Options{MaxConnections: 3, ConnTimeout: 5 * time.Second})
	if !waitFor(func() bool { v, ok := probe.gauge("bolt.server.conn.slots.capacity"); return ok && v == 3 }, 2*time.Second) {
		v, _ := probe.gauge("bolt.server.conn.slots.capacity")
		t.Fatalf("conn.slots.capacity = %v, want 3", v)
	}
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	boltHandshake(t, conn)
	if !waitFor(func() bool { v, _ := probe.gauge("bolt.server.conn.slots.in_use"); return v == 1 }, 2*time.Second) {
		v, _ := probe.gauge("bolt.server.conn.slots.in_use")
		t.Fatalf("conn.slots.in_use = %v with one live connection, want 1", v)
	}
	_ = conn.Close()
	if !waitFor(func() bool { v, _ := probe.gauge("bolt.server.conn.slots.in_use"); return v == 0 }, 3*time.Second) {
		v, _ := probe.gauge("bolt.server.conn.slots.in_use")
		t.Fatalf("conn.slots.in_use = %v after the connection closed, want 0", v)
	}
}
