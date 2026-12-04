package pipelinesprom_test

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/tbal999/pipelines"
	"github.com/tbal999/pipelines/pipelinesprom"
)

func TestMetrics(t *testing.T) {
	metrics := pipelinesprom.New(pipelinesprom.Namespace("app"))

	decode, err := pipelines.NewStage("decode", pipelines.Map(func(_ context.Context, n int) (int, error) {
		if n%4 == 0 {
			return 0, errors.New("bad")
		}
		return n, nil
	}), metrics.Observe(), pipelines.Workers(2))
	if err != nil {
		t.Fatal(err)
	}

	sink, err := pipelines.NewStage("sink", pipelines.Sink(func(context.Context, int) error { return nil }), metrics.Observe())
	if err != nil {
		t.Fatal(err)
	}

	pipelines.Connect(decode, sink)

	if err := metrics.Watch(decode, sink); err != nil {
		t.Fatal(err)
	}
	if err := metrics.Watch(decode); err == nil {
		t.Error("watching a stage name twice should fail")
	}

	registry := prometheus.NewRegistry()
	registry.MustRegister(metrics)

	if _, err := decode.Run(context.Background(), pipelines.FromSlice([]int{1, 2, 3, 4, 5, 6, 7, 8})); err != nil {
		t.Fatal(err)
	}

	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}

	counter := func(name, stage string) float64 {
		for _, f := range families {
			if f.GetName() != name {
				continue
			}
			for _, m := range f.GetMetric() {
				if label(m, "stage") == stage {
					return m.GetCounter().GetValue()
				}
			}
		}
		t.Fatalf("no %s for stage %s", name, stage)
		return 0
	}

	for _, check := range []struct {
		name, stage string
		want        float64
	}{
		{"app_pipelines_stage_received_total", "decode", 8},
		{"app_pipelines_stage_succeeded_total", "decode", 6},
		{"app_pipelines_stage_failed_total", "decode", 2},
		{"app_pipelines_stage_dropped_total", "decode", 0},
		{"app_pipelines_stage_received_total", "sink", 6},
	} {
		if got := counter(check.name, check.stage); got != check.want {
			t.Errorf("%s{stage=%q} = %v, want %v", check.name, check.stage, got, check.want)
		}
	}

	samples := map[string]uint64{}
	for _, f := range families {
		if f.GetName() != "app_pipelines_stage_duration_seconds" {
			continue
		}
		for _, m := range f.GetMetric() {
			samples[label(m, "stage")+"/"+label(m, "outcome")] = m.GetHistogram().GetSampleCount()
		}
	}

	if samples["decode/success"] != 6 || samples["decode/error"] != 2 || samples["sink/success"] != 6 {
		t.Errorf("duration samples %v, want decode 6 success and 2 error, sink 6 success", samples)
	}
}

func label(m *dto.Metric, name string) string {
	for _, l := range m.GetLabel() {
		if l.GetName() == name {
			return l.GetValue()
		}
	}
	return ""
}
