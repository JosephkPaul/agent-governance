// Package metrics holds the counters that a monitoring system can collect.
package metrics

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics is the set of counters of one process.
type Metrics struct {
	registry *prometheus.Registry

	ModelCalls   *prometheus.CounterVec   // agent, model, status
	ModelSeconds *prometheus.HistogramVec // model
	FirstToken   *prometheus.HistogramVec // model
	Tokens       *prometheus.CounterVec   // model, kind
	CostUSD      *prometheus.CounterVec   // agent, model
	Switches     *prometheus.CounterVec   // reason
	ToolCalls    *prometheus.CounterVec   // agent, tool, status
	Refusals     *prometheus.CounterVec   // code
	Halted       prometheus.Gauge
}

// New returns an empty set.
func New() *Metrics {
	r := prometheus.NewRegistry()
	r.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	f := promauto.With(r)
	counter := func(name, help string, labels ...string) *prometheus.CounterVec {
		return f.NewCounterVec(prometheus.CounterOpts{Namespace: "agentgov", Name: name, Help: help}, labels)
	}
	seconds := func(name, help string, buckets []float64) *prometheus.HistogramVec {
		return f.NewHistogramVec(prometheus.HistogramOpts{Namespace: "agentgov", Name: name, Help: help, Buckets: buckets}, []string{"model"})
	}
	return &Metrics{
		registry:     r,
		ModelCalls:   counter("model_calls_total", "Model calls by agent, model, and status.", "agent", "model", "status"),
		ModelSeconds: seconds("model_call_seconds", "Duration of model calls.", []float64{.25, .5, 1, 2, 5, 10, 20, 40, 80, 160, 320}),
		FirstToken:   seconds("first_token_seconds", "Time until the first part of a streamed answer.", []float64{.05, .1, .25, .5, 1, 2, 4, 8, 16, 32}),
		Tokens:       counter("tokens_total", "Tokens by model and kind: input, cached, output, or saved.", "model", "kind"),
		CostUSD:      counter("cost_usd_total", "Cost of model calls in US dollars.", "agent", "model"),
		Switches:     counter("model_switches_total", "Sessions that moved to another model, by reason.", "reason"),
		ToolCalls:    counter("tool_calls_total", "Tool calls by agent, tool, and status.", "agent", "tool", "status"),
		Refusals:     counter("refusals_total", "Requests that the gateway refused, by code.", "code"),
		Halted:       f.NewGauge(prometheus.GaugeOpts{Namespace: "agentgov", Name: "halted", Help: "1 while all agents are stopped."}),
	}
}

// Handler serves the counters in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}
