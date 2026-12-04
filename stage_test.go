package pipelines_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tbal999/pipelines"
)

func TestNewStageValidation(t *testing.T) {
	cases := map[string]func() error{
		"empty name": func() error {
			_, err := pipelines.NewStage("", identity())
			return err
		},
		"nil factory": func() error {
			_, err := pipelines.NewStage[[]byte, []byte]("x", nil)
			return err
		},
		"zero workers":     func() error { _, err := pipelines.NewStage("x", identity(), pipelines.Workers(0)); return err },
		"negative buffer":  func() error { _, err := pipelines.NewStage("x", identity(), pipelines.Buffer(-1)); return err },
		"negative retries": func() error { _, err := pipelines.NewStage("x", identity(), pipelines.Retry(-1, nil)); return err },
		"nil handler":      func() error { _, err := pipelines.NewStage("x", identity(), pipelines.ErrorHandler(nil)); return err },
		"nil result hook":  func() error { _, err := pipelines.NewStage("x", identity(), pipelines.OnResult(nil)); return err },
		"nil dead letter": func() error {
			_, err := pipelines.NewStage("x", identity(), pipelines.DeadLetter[[]byte](nil))
			return err
		},
		"dead letter of the wrong type": func() error {
			_, err := pipelines.NewStage("x", identity(), pipelines.DeadLetter(func(string, error) {}))
			return err
		},
		"copy of the wrong type": func() error {
			_, err := pipelines.NewStage("x", identity(), pipelines.CopyWith(func(s string) string { return s }))
			return err
		},
	}

	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			err := build()
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.HasPrefix(err.Error(), "pipelines: ") {
				t.Errorf("error %q should start with \"pipelines: \"", err)
			}
		})
	}

	t.Run("type mismatch names both types", func(t *testing.T) {
		_, err := pipelines.NewStage("decode", identity(), pipelines.DeadLetter(func(int, error) {}))
		if err == nil || !strings.Contains(err.Error(), "[]uint8") || !strings.Contains(err.Error(), `"decode"`) {
			t.Errorf("error %v should name the stage and its input type", err)
		}
	})
}

func TestFactoryLiteralInfersTypes(t *testing.T) {
	// A plain function literal is enough: In and Out are inferred from it.
	s, err := pipelines.NewStage("parse", func() (pipelines.Worker[string, int], error) {
		return pipelines.Func(func(_ context.Context, s string) (int, bool, error) {
			n, err := strconv.Atoi(s)
			return n, true, err
		})()
	})
	if err != nil {
		t.Fatal(err)
	}

	report, err := run(t, s, values("1", "2", "x"))
	if err != nil {
		t.Fatal(err)
	}
	if stats, _ := report.Stage("parse"); stats.Succeeded != 2 || stats.Failed != 1 {
		t.Errorf("stats %+v, want 2 succeeded and 1 failed", stats)
	}
}

func TestTypedPipelineDeliversEverything(t *testing.T) {
	parse := stage(t, "parse", pipelines.Map(func(_ context.Context, b []byte) (int, error) {
		return strconv.Atoi(strings.TrimPrefix(string(b), "event "))
	}), pipelines.Workers(3))
	double := stage(t, "double", pipelines.Map(func(_ context.Context, n int) (int, error) { return n * 2, nil }), pipelines.Workers(2), pipelines.Buffer(4))
	sink := &collector[int]{}
	leaf := stage(t, "sink", sink.factory())

	pipelines.Connect(parse, double)
	pipelines.Connect(double, leaf)

	report, err := run(t, parse, events(100))
	if err != nil {
		t.Fatal(err)
	}

	sum := 0
	for _, n := range sink.got {
		sum += n
	}
	if len(sink.got) != 100 || sum != 2*(99*100/2) {
		t.Errorf("sink got %d values summing to %d, want 100 summing to %d", len(sink.got), sum, 99*100)
	}

	var names []string
	for _, stats := range report.Stages {
		names = append(names, stats.Stage)
		if stats.Succeeded != 100 || stats.Received != 100 {
			t.Errorf("stage %s: %+v, want 100 received and succeeded", stats.Stage, stats)
		}
	}
	if strings.Join(names, ",") != "parse,double,sink" {
		t.Errorf("report order %v, want parse,double,sink", names)
	}
}

func TestFuncCanFilter(t *testing.T) {
	evens := stage(t, "evens", pipelines.Func(func(_ context.Context, n int) (int, bool, error) {
		return n, n%2 == 0, nil
	}))
	sink := &collector[int]{}
	pipelines.Connect(evens, stage(t, "sink", sink.factory()))

	if _, err := run(t, evens, values(1, 2, 3, 4, 5, 6)); err != nil {
		t.Fatal(err)
	}
	if len(sink.got) != 3 {
		t.Errorf("sink got %v, want the 3 even numbers", sink.got)
	}
}

func TestActionGetsTheRunContext(t *testing.T) {
	type key struct{}

	var got atomic.Value
	s := stage(t, "ctx", pipelines.Func(func(ctx context.Context, in int) (int, bool, error) {
		got.Store(ctx.Value(key{}))
		return in, false, nil
	}))

	ctx := context.WithValue(context.Background(), key{}, "run ctx")
	finishes(t, func() { _, _ = s.Run(ctx, values(1)) })

	if got.Load() != "run ctx" {
		t.Errorf("Action saw context value %v, want the run's context", got.Load())
	}
}

func TestClosersAreClosed(t *testing.T) {
	var closed atomic.Int32
	s := stage(t, "closing", func() (pipelines.Worker[[]byte, []byte], error) {
		return &closingWorker{closed: &closed}, nil
	}, pipelines.Workers(3))

	if _, err := run(t, s, events(10)); err != nil {
		t.Fatal(err)
	}
	if closed.Load() != 3 {
		t.Errorf("Close called %d times, want once per worker (3)", closed.Load())
	}
}

func TestRunReportsEachRunAndStatsAccumulate(t *testing.T) {
	s := stage(t, "s", identity())

	_, _ = run(t, s, events(5))
	report, _ := run(t, s, events(3))

	if stats, _ := report.Stage("s"); stats.Received != 3 {
		t.Errorf("second run received %d, want 3", stats.Received)
	}
	if s.Stats().Received != 8 {
		t.Errorf("cumulative received %d, want 8", s.Stats().Received)
	}
	if _, ok := report.Stage("missing"); ok {
		t.Error("Report.Stage found a stage that isn't in the run")
	}
}

func TestOnResultSeesEveryProcessedValue(t *testing.T) {
	var results, failures atomic.Int32
	s := stage(t, "observed", pipelines.Func(func(_ context.Context, n int) (int, bool, error) {
		if n%3 == 0 {
			return 0, false, errors.New("multiple of three")
		}
		return n, true, nil
	}), pipelines.Workers(3), pipelines.OnResult(func(r pipelines.Result) {
		results.Add(1)
		if r.Err != nil {
			failures.Add(1)
		}
		if r.Stage != "observed" || r.Duration < 0 || r.Attempts != 1 {
			t.Errorf("unexpected result %+v", r)
		}
	}))

	_, _ = run(t, s, values(1, 2, 3, 4, 5, 6, 7, 8, 9))

	if results.Load() != 9 || failures.Load() != 3 {
		t.Errorf("results=%d failures=%d, want 9 and 3", results.Load(), failures.Load())
	}
}
