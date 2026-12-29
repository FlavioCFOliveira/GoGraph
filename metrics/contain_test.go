package metrics_test

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	internalmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/metrics"
)

// plainHost records the events it gets, and panics when it is broken.
type plainHost struct {
	got    []string
	broken bool
}

func (h *plainHost) event(what string) {
	h.got = append(h.got, what)
	if h.broken {
		panic("host")
	}
}
func (h *plainHost) IncCounter(name string, _ uint64)            { h.event("counter " + name) }
func (h *plainHost) ObserveLatency(name string, _ time.Duration) { h.event("latency " + name) }
func (h *plainHost) SetGauge(name string, _ float64)             { h.event("gauge " + name) }

// labelledHost also takes labels.
type labelledHost struct{ plainHost }

func (h *labelledHost) IncCounterLabelled(name string, l metrics.Labels, _ uint64) {
	h.event("counter " + name + l.String())
}

func (h *labelledHost) ObserveLatencyLabelled(name string, l metrics.Labels, _ time.Duration) {
	h.event("latency " + name + l.String())
}

func (h *labelledHost) SetGaugeLabelled(name string, l metrics.Labels, _ float64) {
	h.event("gauge " + name + l.String())
}

// TestSetBackendContainsPanics_4147: a backend of a host gets every event, with labels when it takes
// them; its panics do not reach the caller and are logged once.
func TestSetBackendContainsPanics_4147(t *testing.T) {
	testfw.Begin(t)
	prev := slog.Default()
	defer slog.SetDefault(prev)
	defer metrics.SetBackend(nil)
	for _, labels := range []bool{false, true} {
		for _, broken := range []bool{false, true} {
			var log bytes.Buffer
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			lh := &labelledHost{plainHost{broken: broken}}
			h, suffix := &lh.plainHost, ""
			if labels {
				metrics.SetBackend(lh)
				suffix = `{k="v"}`
			} else {
				metrics.SetBackend(h)
			}
			l := metrics.NewLabels(metrics.Label{Name: "k", Value: "v"})
			internalmetrics.IncCounter("a", 1)
			internalmetrics.ObserveLatency("b", 1)
			internalmetrics.SetGauge("c", 1)
			internalmetrics.Time("d").Stop()
			internalmetrics.IncCounterLabelled("e", l, 1)
			internalmetrics.ObserveLatencyLabelled("f", l, 1)
			internalmetrics.SetGaugeLabelled("g", l, 1)
			want := "counter a,latency b,gauge c,latency d,counter e" + suffix + ",latency f" + suffix + ",gauge g" + suffix
			if got := strings.Join(h.got, ","); got != want {
				t.Errorf("labels %v, broken %v: %s, want %s", labels, broken, got, want)
			}
			reports := strings.Count(log.String(), "the metrics backend panicked")
			if want := map[bool]int{true: 1}[broken]; reports != want {
				t.Errorf("labels %v, broken %v: %d reports, want %d: %s", labels, broken, reports, want, log.String())
			}
		}
	}
}
