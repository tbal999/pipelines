package pipelines_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/tbal999/pipelines"
)

func failingFactory(err error) pipelines.Factory[[]byte, []byte] {
	return func() (pipelines.Worker[[]byte, []byte], error) { return nil, err }
}

func TestInitFailureInChildDoesNotDeadlock(t *testing.T) {
	var initErrors atomic.Int32
	parent := stage(t, "parent", identity())
	child := stage(t, "child", failingFactory(errors.New("no config")),
		pipelines.Workers(2),
		pipelines.ErrorHandler(func(err error) {
			if errors.Is(err, pipelines.ErrInit) {
				initErrors.Add(1)
			}
		}),
	)
	pipelines.Connect(parent, child)

	report, err := run(t, parent, events(50))

	if !errors.Is(err, pipelines.ErrInit) {
		t.Errorf("Run error %v should wrap ErrInit", err)
	}
	if initErrors.Load() != 2 {
		t.Errorf("init errors reported: %d, want 2", initErrors.Load())
	}
	if stats, _ := report.Stage("parent"); stats.Succeeded != 50 {
		t.Errorf("parent %+v, want 50 succeeded", stats)
	}
	if stats, _ := report.Stage("child"); stats.Dropped != 50 || stats.Received != 50 {
		t.Errorf("child %+v, want all 50 received and dropped", stats)
	}
}

func TestPartialInitFailureKeepsProcessing(t *testing.T) {
	var calls atomic.Int32
	s := stage(t, "partial", func() (pipelines.Worker[[]byte, []byte], error) {
		if calls.Add(1) == 1 {
			return nil, errors.New("first worker fails")
		}
		return identity()()
	}, pipelines.Workers(3))

	report, err := run(t, s, events(60))
	if err != nil {
		t.Errorf("Run error %v: the stage still had workers", err)
	}
	if stats, _ := report.Stage("partial"); stats.Succeeded != 60 {
		t.Errorf("stats %+v, want all 60 handled by the healthy workers", stats)
	}
}

func TestPanicInActionIsRecoveredAndWorkerReplaced(t *testing.T) {
	var factoryCalls atomic.Int32
	dead := &letters[[]byte]{}

	s := stage(t, "panicky", func() (pipelines.Worker[[]byte, []byte], error) {
		factoryCalls.Add(1)
		return pipelines.Map(func(_ context.Context, b []byte) ([]byte, error) {
			if string(b) == "event 3" {
				panic("bad event")
			}
			return b, nil
		})()
	}, pipelines.DeadLetter(dead.handler))

	report, err := run(t, s, events(10))
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}

	stats, _ := report.Stage("panicky")
	if stats.Succeeded != 9 || stats.Failed != 1 || stats.Panics != 1 {
		t.Errorf("stats %+v, want 9 succeeded, 1 failed, 1 panic", stats)
	}
	if factoryCalls.Load() != 2 {
		t.Errorf("factory called %d times, want 2: the worker is replaced after a panic", factoryCalls.Load())
	}
	if dead.len() != 1 || string(dead.vals[0]) != "event 3" {
		t.Fatalf("dead letters %q, want [event 3]", dead.vals)
	}
	if !errors.Is(dead.errs[0], pipelines.ErrPanic) || !errors.Is(dead.errs[0], pipelines.ErrAction) {
		t.Errorf("dead-letter error %v should wrap ErrPanic and ErrAction", dead.errs[0])
	}
}

func TestPanicInFactoryDropsInput(t *testing.T) {
	dead := &letters[[]byte]{}
	s := stage(t, "broken", func() (pipelines.Worker[[]byte, []byte], error) { panic("no config") },
		pipelines.Workers(2), pipelines.DeadLetter(dead.handler))

	report, err := run(t, s, events(10))

	if !errors.Is(err, pipelines.ErrInit) || !errors.Is(err, pipelines.ErrPanic) {
		t.Errorf("Run error %v should wrap ErrInit and ErrPanic", err)
	}
	if stats, _ := report.Stage("broken"); stats.Dropped != 10 || dead.len() != 10 {
		t.Errorf("stats %+v with %d dead letters, want 10 dropped and dead-lettered", stats, dead.len())
	}
}

func TestNilWorkerFromFactoryIsAnInitError(t *testing.T) {
	s := stage(t, "nil", func() (pipelines.Worker[[]byte, []byte], error) { return nil, nil })

	if _, err := run(t, s, events(3)); !errors.Is(err, pipelines.ErrInit) {
		t.Errorf("Run error %v should wrap ErrInit", err)
	}
}

func TestFailedReplacementDropsTheRest(t *testing.T) {
	var calls atomic.Int32
	s := stage(t, "s", func() (pipelines.Worker[[]byte, []byte], error) {
		if calls.Add(1) > 1 {
			return nil, errors.New("cannot reconnect")
		}
		return pipelines.Map(func(context.Context, []byte) ([]byte, error) { panic("boom") })()
	})

	report, err := run(t, s, events(10))

	if !errors.Is(err, pipelines.ErrInit) {
		t.Errorf("Run error %v should wrap ErrInit", err)
	}
	if stats, _ := report.Stage("s"); stats.Failed != 1 || stats.Dropped != 9 {
		t.Errorf("stats %+v, want 1 failed and 9 dropped", stats)
	}
}

func TestDeadLetterGetsTheOriginalBytes(t *testing.T) {
	dead := &letters[[]byte]{}
	s := stage(t, "s", pipelines.Map(func(_ context.Context, b []byte) ([]byte, error) {
		copy(b, "XXXX")
		return nil, errors.New("failed")
	}), pipelines.DeadLetter(dead.handler))

	_, _ = run(t, s, events(1))

	if dead.len() != 1 || string(dead.vals[0]) != "event 0" {
		t.Errorf("dead letters %q, want [\"event 0\"] as received", dead.vals)
	}
}

func TestCancellationDeadLettersEveryValue(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	dead := &letters[[]byte]{}
	parent := stage(t, "parent", identity(), pipelines.DeadLetter(dead.handler))
	pipelines.Connect(parent, stage(t, "child", identity()))

	var report pipelines.Report
	var err error
	finishes(t, func() { report, err = parent.Run(ctx, events(100)) })

	if stats, _ := report.Stage("parent"); stats.Dropped != 100 || stats.Succeeded+stats.Failed != 0 || dead.len() != 100 {
		t.Errorf("parent %+v with %d dead letters, want all 100 dropped and dead-lettered", stats, dead.len())
	}
	if !errors.Is(err, pipelines.ErrCancelled) || !errors.Is(err, context.Canceled) {
		t.Errorf("Run error %v should wrap ErrCancelled and context.Canceled", err)
	}
	if !errors.Is(dead.errs[0], pipelines.ErrCancelled) {
		t.Errorf("dead-letter error %v should wrap ErrCancelled", dead.errs[0])
	}
}

func TestPanickingHandlersAreContained(t *testing.T) {
	failing := pipelines.Map(func(context.Context, []byte) ([]byte, error) { return nil, errors.New("fail") })

	t.Run("DeadLetter", func(t *testing.T) {
		var reported atomic.Int32
		s := stage(t, "s", failing,
			pipelines.DeadLetter(func([]byte, error) { panic("dlq down") }),
			pipelines.ErrorHandler(func(err error) {
				if errors.Is(err, pipelines.ErrPanic) {
					reported.Add(1)
				}
			}),
		)

		report, _ := run(t, s, events(4))

		if stats, _ := report.Stage("s"); stats.Panics != 4 || stats.Failed != 4 || reported.Load() != 4 {
			t.Errorf("stats %+v with %d reported, want 4 panics, counted and reported", stats, reported.Load())
		}
	})

	t.Run("OnResult", func(t *testing.T) {
		s := stage(t, "s", identity(), pipelines.OnResult(func(pipelines.Result) { panic("metrics down") }))

		report, _ := run(t, s, events(4))

		if stats, _ := report.Stage("s"); stats.Panics != 4 || stats.Succeeded != 4 {
			t.Errorf("stats %+v, want 4 succeeded and 4 panics", stats)
		}
	})

	t.Run("ErrorHandler", func(t *testing.T) {
		s := stage(t, "s", failing, pipelines.ErrorHandler(func(error) { panic("logger down") }))

		report, _ := run(t, s, events(4))

		if stats, _ := report.Stage("s"); stats.Panics != 4 || stats.Failed != 4 {
			t.Errorf("stats %+v, want 4 failed and 4 panics", stats)
		}
	})
}
