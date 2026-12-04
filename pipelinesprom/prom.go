// Package pipelinesprom exports pipelines stage metrics to Prometheus.
//
// Metrics is a prometheus.Collector: Watch the stages to export their
// counters, and add Observe to a stage's options for a latency histogram.
//
//	metrics := pipelinesprom.New(pipelinesprom.Namespace("myapp"))
//	decode, _ := pipelines.NewStage("decode", factory, metrics.Observe())
//	_ = metrics.Watch(decode, enrich)
//	prometheus.MustRegister(metrics)
//
// Exported metrics, each labelled with the stage's name:
//
//	pipelines_stage_received_total
//	pipelines_stage_succeeded_total
//	pipelines_stage_failed_total
//	pipelines_stage_dropped_total
//	pipelines_stage_retries_total
//	pipelines_stage_panics_total
//	pipelines_stage_duration_seconds   (histogram, also labelled outcome="success" or "error")
package pipelinesprom

import (
	"fmt"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/tbal999/pipelines"
)

// StatsSource is a stage whose counters can be exported; every
// *pipelines.Stage is one.
type StatsSource interface {
	Name() string
	Stats() pipelines.Stats
}

// Metrics collects stage metrics. Create it with New.
type Metrics struct {
	duration *prometheus.HistogramVec
	counters []counter

	mu     sync.Mutex
	stages []StatsSource
	names  map[string]bool
}

type counter struct {
	desc  *prometheus.Desc
	value func(pipelines.Stats) uint64
}

type config struct {
	namespace string
	buckets   []float64
}

// Option configures Metrics.
type Option func(*config)

// Namespace prefixes every metric name, as in myapp_pipelines_stage_received_total.
func Namespace(namespace string) Option {
	return func(c *config) { c.namespace = namespace }
}

// Buckets sets the duration histogram's buckets, in seconds. Defaults to
// prometheus.DefBuckets.
func Buckets(buckets []float64) Option {
	return func(c *config) { c.buckets = buckets }
}

// New creates Metrics. Register it with a prometheus.Registerer to export.
func New(opts ...Option) *Metrics {
	c := config{buckets: prometheus.DefBuckets}
	for _, opt := range opts {
		opt(&c)
	}

	name := func(metric string) string {
		return prometheus.BuildFQName(c.namespace, "pipelines", metric)
	}

	newCounter := func(metric, help string, value func(pipelines.Stats) uint64) counter {
		return counter{desc: prometheus.NewDesc(name(metric), help, []string{"stage"}, nil), value: value}
	}

	return &Metrics{
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    name("stage_duration_seconds"),
			Help:    "Time to process a value, from its first attempt to its last.",
			Buckets: c.buckets,
		}, []string{"stage", "outcome"}),
		counters: []counter{
			newCounter("stage_received_total", "Values the stage received.", func(s pipelines.Stats) uint64 { return s.Received }),
			newCounter("stage_succeeded_total", "Values the stage processed successfully.", func(s pipelines.Stats) uint64 { return s.Succeeded }),
			newCounter("stage_failed_total", "Values whose action failed on the last attempt.", func(s pipelines.Stats) uint64 { return s.Failed }),
			newCounter("stage_dropped_total", "Values dropped unprocessed: cancelled, or no worker running.", func(s pipelines.Stats) uint64 { return s.Dropped }),
			newCounter("stage_retries_total", "Extra attempts after a failed action.", func(s pipelines.Stats) uint64 { return s.Retries }),
			newCounter("stage_panics_total", "Panics recovered in the stage's workers and handlers.", func(s pipelines.Stats) uint64 { return s.Panics }),
		},
		names: map[string]bool{},
	}
}

// Observe is a stage option that records how long each value takes in the
// duration histogram. It combines with the stage's other OnResult hooks.
func (m *Metrics) Observe() pipelines.Option {
	return pipelines.OnResult(func(r pipelines.Result) {
		outcome := "success"
		if r.Err != nil {
			outcome = "error"
		}

		m.duration.WithLabelValues(r.Stage, outcome).Observe(r.Duration.Seconds())
	})
}

// Watch exports the stages' counters. Stage names must be unique among the
// watched stages, since they become label values.
func (m *Metrics) Watch(stages ...StatsSource) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, s := range stages {
		if m.names[s.Name()] {
			return fmt.Errorf("pipelinesprom: a stage named %q is already watched", s.Name())
		}
	}

	for _, s := range stages {
		m.names[s.Name()] = true
		m.stages = append(m.stages, s)
	}

	return nil
}

// Describe implements prometheus.Collector.
func (m *Metrics) Describe(ch chan<- *prometheus.Desc) {
	for _, c := range m.counters {
		ch <- c.desc
	}

	m.duration.Describe(ch)
}

// Collect implements prometheus.Collector.
func (m *Metrics) Collect(ch chan<- prometheus.Metric) {
	m.mu.Lock()
	stages := append([]StatsSource(nil), m.stages...)
	m.mu.Unlock()

	for _, s := range stages {
		stats := s.Stats()

		for _, c := range m.counters {
			ch <- prometheus.MustNewConstMetric(c.desc, prometheus.CounterValue, float64(c.value(stats)), s.Name())
		}
	}

	m.duration.Collect(ch)
}
