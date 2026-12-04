// Package pipelinesotel exports pipelines stage metrics through
// OpenTelemetry.
//
// Watch the stages to export their counters, and add Observe to a stage's
// options for a latency histogram:
//
//	metrics, err := pipelinesotel.New(otel.Meter("myapp"))
//	decode, _ := pipelines.NewStage("decode", factory, metrics.Observe())
//	_ = metrics.Watch(decode, enrich)
//	defer metrics.Close()
//
// Instruments, each with a "pipelines.stage" attribute naming the stage:
//
//	pipelines.stage.received    counter
//	pipelines.stage.succeeded   counter
//	pipelines.stage.failed      counter
//	pipelines.stage.dropped     counter
//	pipelines.stage.retries     counter
//	pipelines.stage.panics      counter
//	pipelines.stage.duration    histogram, seconds, also with "pipelines.outcome" = "success" or "error"
package pipelinesotel

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/tbal999/pipelines"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// StatsSource is a stage whose counters can be exported; every
// *pipelines.Stage is one.
type StatsSource interface {
	Name() string
	Stats() pipelines.Stats
}

// Metrics records stage metrics with an OpenTelemetry meter. Create it with New.
type Metrics struct {
	duration     metric.Float64Histogram
	counters     []counter
	registration metric.Registration

	mu     sync.Mutex
	stages []StatsSource
	names  map[string]bool
}

type counter struct {
	instrument metric.Int64ObservableCounter
	value      func(pipelines.Stats) uint64
}

var (
	successAttr = attribute.String("pipelines.outcome", "success")
	errorAttr   = attribute.String("pipelines.outcome", "error")
)

// New creates the instruments on meter and registers the callback that
// reports watched stages' counters. Call Close to unregister it.
func New(meter metric.Meter) (*Metrics, error) {
	m := &Metrics{names: map[string]bool{}}

	var err error

	m.duration, err = meter.Float64Histogram("pipelines.stage.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Time to process a value, from its first attempt to its last."))
	if err != nil {
		return nil, fmt.Errorf("pipelinesotel: %w", err)
	}

	for _, def := range []struct {
		name, description string
		value             func(pipelines.Stats) uint64
	}{
		{"pipelines.stage.received", "Values the stage received.", func(s pipelines.Stats) uint64 { return s.Received }},
		{"pipelines.stage.succeeded", "Values the stage processed successfully.", func(s pipelines.Stats) uint64 { return s.Succeeded }},
		{"pipelines.stage.failed", "Values whose action failed on the last attempt.", func(s pipelines.Stats) uint64 { return s.Failed }},
		{"pipelines.stage.dropped", "Values dropped unprocessed: cancelled, or no worker running.", func(s pipelines.Stats) uint64 { return s.Dropped }},
		{"pipelines.stage.retries", "Extra attempts after a failed action.", func(s pipelines.Stats) uint64 { return s.Retries }},
		{"pipelines.stage.panics", "Panics recovered in the stage's workers and handlers.", func(s pipelines.Stats) uint64 { return s.Panics }},
	} {
		instrument, err := meter.Int64ObservableCounter(def.name, metric.WithUnit("{value}"), metric.WithDescription(def.description))
		if err != nil {
			return nil, fmt.Errorf("pipelinesotel: %w", err)
		}

		m.counters = append(m.counters, counter{instrument: instrument, value: def.value})
	}

	observables := make([]metric.Observable, len(m.counters))
	for i, c := range m.counters {
		observables[i] = c.instrument
	}

	m.registration, err = meter.RegisterCallback(m.observe, observables...)
	if err != nil {
		return nil, fmt.Errorf("pipelinesotel: %w", err)
	}

	return m, nil
}

// Observe is a stage option that records how long each value takes in the
// duration histogram. It combines with the stage's other OnResult hooks.
func (m *Metrics) Observe() pipelines.Option {
	return pipelines.OnResult(func(r pipelines.Result) {
		outcome := successAttr
		if r.Err != nil {
			outcome = errorAttr
		}

		m.duration.Record(context.Background(), r.Duration.Seconds(),
			metric.WithAttributes(attribute.String("pipelines.stage", r.Stage), outcome))
	})
}

// Watch exports the stages' counters. Stage names must be unique among the
// watched stages, since they become attribute values.
func (m *Metrics) Watch(stages ...StatsSource) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, s := range stages {
		if m.names[s.Name()] {
			return fmt.Errorf("pipelinesotel: a stage named %q is already watched", s.Name())
		}
	}

	for _, s := range stages {
		m.names[s.Name()] = true
		m.stages = append(m.stages, s)
	}

	return nil
}

// Close unregisters the counters' callback.
func (m *Metrics) Close() error {
	if m.registration == nil {
		return errors.New("pipelinesotel: Metrics was not created with New")
	}

	return m.registration.Unregister()
}

func (m *Metrics) observe(_ context.Context, o metric.Observer) error {
	m.mu.Lock()
	stages := append([]StatsSource(nil), m.stages...)
	m.mu.Unlock()

	for _, s := range stages {
		stats := s.Stats()
		attrs := metric.WithAttributes(attribute.String("pipelines.stage", s.Name()))

		for _, c := range m.counters {
			o.ObserveInt64(c.instrument, int64(c.value(stats)), attrs)
		}
	}

	return nil
}
