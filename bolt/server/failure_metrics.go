package server

// failure_metrics.go — Bolt FAILURE responses and connection-slot utilisation
// (rmp #2201).
//
// bolt.server.failures counts every FAILURE message the server writes, labelled
// with the Neo4j status-code classification — the second segment of
// "Neo.<Classification>.<Category>.<Title>": ClientError, ClientNotification,
// TransientError or DatabaseError. A code outside that grammar lands in
// classification="other", so the label set is closed and the series count is
// bounded no matter what a handler puts in a code. A failure counted here is one
// the server PRODUCED; it is counted before the write, so a FAILURE whose write
// then fails is still counted (the connection is torn down on that write error).
//
// bolt.server.conn.slots.capacity and bolt.server.conn.slots.in_use are the
// utilisation of the MaxConnections semaphore, the server's one bounded pool:
// capacity is published when Serve starts and in_use on every admission and
// release. Both are process-wide gauges; a process running several Servers sees
// the most recent writer's values. The paired counters conn.accepted and
// conn.closed remain the exact, per-event record.

import (
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

const (
	metricFailures      = "bolt.server.failures"
	metricSlotsCapacity = "bolt.server.conn.slots.capacity"
	metricSlotsInUse    = "bolt.server.conn.slots.in_use"
)

// failureClass indexes the closed set of FAILURE classifications.
type failureClass uint8

const (
	failureClientError failureClass = iota
	failureClientNotification
	failureTransientError
	failureDatabaseError
	failureOther
	failureClassCount
)

// failureClassLabel holds each classification's label set, built once.
var failureClassLabel = [failureClassCount]metrics.Labels{
	failureClientError:        classLabels("ClientError"),
	failureClientNotification: classLabels("ClientNotification"),
	failureTransientError:     classLabels("TransientError"),
	failureDatabaseError:      classLabels("DatabaseError"),
	failureOther:              classLabels("other"),
}

func classLabels(v string) metrics.Labels {
	return metrics.NewLabels(metrics.Label{Name: "classification", Value: v})
}

// failureClassOf classifies a Neo4j status code without allocating.
func failureClassOf(code string) failureClass {
	rest, ok := strings.CutPrefix(code, "Neo.")
	if !ok {
		return failureOther
	}
	if i := strings.IndexByte(rest, '.'); i >= 0 {
		rest = rest[:i]
	} else {
		return failureOther
	}
	switch rest {
	case "ClientError":
		return failureClientError
	case "ClientNotification":
		return failureClientNotification
	case "TransientError":
		return failureTransientError
	case "DatabaseError":
		return failureDatabaseError
	}
	return failureOther
}

// noteFailure counts one FAILURE response under its classification.
func noteFailure(code string) {
	metrics.IncCounterLabelled(metricFailures, failureClassLabel[failureClassOf(code)], 1)
}

// noteSlots publishes the MaxConnections semaphore's current occupancy. It publishes again
// until the occupancy is the one it published: of two connections that end together, the one
// that looked first may publish last.
func noteSlots(sem chan struct{}) {
	for n := -1; n != len(sem); {
		n = len(sem)
		metrics.SetGauge(metricSlotsInUse, float64(n))
	}
}
