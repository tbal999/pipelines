package pipelines_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/tbal999/pipelines"
)

// failFirst fails each distinct value the first n times it is seen.
func failFirst(n int) pipelines.Factory[[]byte, []byte] {
	var mu sync.Mutex
	seen := map[string]int{}

	return pipelines.Map(func(_ context.Context, in []byte) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()

		seen[string(in)]++
		if seen[string(in)] <= n {
			return nil, errors.New("transient")
		}
		return in, nil
	})
}

func TestRetry(t *testing.T) {
	t.Run("succeeds within the budget", func(t *testing.T) {
		s := stage(t, "s", failFirst(2), pipelines.Retry(2, pipelines.ConstantBackoff(time.Millisecond)))

		report, _ := run(t, s, events(5))

		if stats, _ := report.Stage("s"); stats.Succeeded != 5 || stats.Retries != 10 {
			t.Errorf("stats %+v, want 5 succeeded after 10 retries", stats)
		}
	})

	t.Run("fails once the budget is spent", func(t *testing.T) {
		var mu sync.Mutex
		var attempts []int
		s := stage(t, "s", failFirst(5), pipelines.Retry(1, nil), pipelines.OnResult(func(r pipelines.Result) {
			mu.Lock()
			attempts = append(attempts, r.Attempts)
			mu.Unlock()
		}))

		report, _ := run(t, s, events(3))

		if stats, _ := report.Stage("s"); stats.Failed != 3 || stats.Retries != 3 {
			t.Errorf("stats %+v, want 3 failed after 3 retries", stats)
		}
		for _, a := range attempts {
			if a != 2 {
				t.Fatalf("attempts %v, want 2 for each value", attempts)
			}
		}
	})

	t.Run("each attempt gets the original bytes", func(t *testing.T) {
		var mu sync.Mutex
		var inputs []string
		first := true
		s := stage(t, "s", pipelines.Map(func(_ context.Context, in []byte) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()

			inputs = append(inputs, string(in))
			if first {
				first = false
				copy(in, "XXXX")
				return nil, errors.New("transient")
			}
			return in, nil
		}), pipelines.Retry(1, nil))

		_, _ = run(t, s, events(1))

		if len(inputs) != 2 || inputs[1] != "event 0" {
			t.Errorf("attempts saw %q, want the retry to see \"event 0\"", inputs)
		}
	})

	t.Run("permanent errors are not retried", func(t *testing.T) {
		errBad := errors.New("bad payload")
		dead := &letters[[]byte]{}
		s := stage(t, "s", pipelines.Map(func(context.Context, []byte) ([]byte, error) {
			return nil, pipelines.Permanent(errBad)
		}), pipelines.Retry(5, nil), pipelines.DeadLetter(dead.handler))

		report, _ := run(t, s, events(2))

		if stats, _ := report.Stage("s"); stats.Retries != 0 || stats.Failed != 2 {
			t.Errorf("stats %+v, want 2 failed with no retries", stats)
		}
		if dead.len() != 2 || !errors.Is(dead.errs[0], errBad) || !pipelines.IsPermanent(dead.errs[0]) {
			t.Errorf("dead-letter errors %v should wrap the worker's permanent error", dead.errs)
		}
	})

	t.Run("cancellation interrupts the backoff", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		s := stage(t, "s", pipelines.Map(func(context.Context, []byte) ([]byte, error) {
			cancel()
			return nil, errors.New("transient")
		}), pipelines.Retry(3, pipelines.ConstantBackoff(time.Hour)))

		var report pipelines.Report
		finishes(t, func() { report, _ = s.Run(ctx, events(1)) })

		if stats, _ := report.Stage("s"); stats.Failed != 1 || stats.Retries != 0 {
			t.Errorf("stats %+v, want 1 failed and no retries", stats)
		}
	})
}

func TestExponentialBackoff(t *testing.T) {
	backoff := pipelines.ExponentialBackoff(10*time.Millisecond, time.Second)

	for attempt, ceiling := range map[int]time.Duration{
		1:   10 * time.Millisecond,
		3:   40 * time.Millisecond,
		10:  time.Second,
		100: time.Second,
	} {
		for i := 0; i < 100; i++ {
			if d := backoff(attempt); d < 0 || d > ceiling {
				t.Fatalf("attempt %d waited %v, want between 0 and %v", attempt, d, ceiling)
			}
		}
	}

	if d := pipelines.ExponentialBackoff(0, time.Second)(5); d != 0 {
		t.Errorf("zero base waited %v, want 0", d)
	}
}

func TestPermanent(t *testing.T) {
	if pipelines.Permanent(nil) != nil {
		t.Error("Permanent(nil) should be nil")
	}

	base := errors.New("base")
	if err := pipelines.Permanent(base); !errors.Is(err, base) || err.Error() != "base" {
		t.Errorf("Permanent should wrap transparently, got %v", err)
	}
	if pipelines.IsPermanent(base) {
		t.Error("a plain error is not permanent")
	}
}
