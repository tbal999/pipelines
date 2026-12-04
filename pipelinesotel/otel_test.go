package pipelinesotel_test

import (
	"context"
	"errors"
	"testing"

	"github.com/tbal999/pipelines"
	"github.com/tbal999/pipelines/pipelinesotel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = provider.Shutdown(context.Background()) }()

	metrics, err := pipelinesotel.New(provider.Meter("test"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = metrics.Close() }()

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
	if err := metrics.Watch(sink); err == nil {
		t.Error("watching a stage name twice should fail")
	}

	if _, err := decode.Run(context.Background(), pipelines.FromSlice([]int{1, 2, 3, 4, 5, 6, 7, 8})); err != nil {
		t.Fatal(err)
	}

	var data metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &data); err != nil {
		t.Fatal(err)
	}

	counters := map[string]int64{}
	histograms := map[string]uint64{}

	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					counters[m.Name+"/"+attr(p.Attributes, "pipelines.stage")] = p.Value
				}
			case metricdata.Histogram[float64]:
				for _, p := range d.DataPoints {
					histograms[attr(p.Attributes, "pipelines.stage")+"/"+attr(p.Attributes, "pipelines.outcome")] = p.Count
				}
			}
		}
	}

	for key, want := range map[string]int64{
		"pipelines.stage.received/decode":  8,
		"pipelines.stage.succeeded/decode": 6,
		"pipelines.stage.failed/decode":    2,
		"pipelines.stage.dropped/decode":   0,
		"pipelines.stage.received/sink":    6,
	} {
		if got, ok := counters[key]; !ok || got != want {
			t.Errorf("%s = %d (present %v), want %d", key, got, ok, want)
		}
	}

	if histograms["decode/success"] != 6 || histograms["decode/error"] != 2 || histograms["sink/success"] != 6 {
		t.Errorf("duration counts %v, want decode 6 success and 2 error, sink 6 success", histograms)
	}
}

func attr(set attribute.Set, key string) string {
	v, _ := set.Value(attribute.Key(key))
	return v.AsString()
}
