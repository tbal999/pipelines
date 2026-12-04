package pipelines_test

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tbal999/pipelines"
)

func numbers(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

func batchStage[T any](t *testing.T, name string, size int, maxWait time.Duration, opts ...pipelines.Option) *pipelines.Stage[T, []T] {
	t.Helper()

	s, err := pipelines.NewBatch[T](name, size, maxWait, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestBatchBySize(t *testing.T) {
	batches := batchStage[int](t, "batch", 3, 0)
	sink := &collector[[]int]{}
	pipelines.Connect(batches, stage(t, "sink", sink.factory()))

	report, err := run(t, batches, pipelines.FromSlice(numbers(10)))
	if err != nil {
		t.Fatal(err)
	}

	var sizes []int
	for _, b := range sink.got {
		sizes = append(sizes, len(b))
	}
	if !slices.Equal(sizes, []int{3, 3, 3, 1}) {
		t.Errorf("batch sizes %v, want [3 3 3 1]: full batches, then the rest on close", sizes)
	}
	if stats, _ := report.Stage("batch"); stats.Received != 10 || stats.Succeeded != 10 {
		t.Errorf("stats %+v, want 10 values received and published", stats)
	}
}

func TestBatchByTime(t *testing.T) {
	batches := batchStage[int](t, "batch", 100, 20*time.Millisecond)
	sink := &collector[[]int]{}
	pipelines.Connect(batches, stage(t, "sink", sink.factory()))

	input := make(chan int)
	go func() {
		defer close(input)
		input <- 1
		input <- 2
		time.Sleep(200 * time.Millisecond) // long enough for maxWait to flush
		input <- 3
	}()

	if _, err := run(t, batches, input); err != nil {
		t.Fatal(err)
	}

	if len(sink.got) != 2 || len(sink.got[0]) != 2 || len(sink.got[1]) != 1 {
		t.Errorf("batches %v, want [[1 2] [3]]: the first flushed by maxWait", sink.got)
	}
}

func TestBatchCancellationDeadLettersThePendingBatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dead := &letters[int]{}
	batches := batchStage[int](t, "batch", 100, 0, pipelines.DeadLetter(dead.handler))

	input := make(chan int)
	go func() {
		defer close(input)
		input <- 1
		input <- 2
		input <- 3
		cancel()
	}()

	var report pipelines.Report
	var err error
	finishes(t, func() { report, err = batches.Run(ctx, input) })

	if !errors.Is(err, pipelines.ErrCancelled) {
		t.Errorf("Run error %v should wrap ErrCancelled", err)
	}
	if stats, _ := report.Stage("batch"); stats.Dropped != 3 || dead.len() != 3 {
		t.Errorf("stats %+v with %d dead letters, want the 3 pending values dropped", stats, dead.len())
	}
}

func TestBatchFanOutCopiesTheSlice(t *testing.T) {
	batches := batchStage[int](t, "batch", 5, 0)
	mutator := stage(t, "mutator", pipelines.Func(func(_ context.Context, b []int) (struct{}, bool, error) {
		b[0] = -1
		return struct{}{}, false, nil
	}))
	var mu sync.Mutex
	var firsts []int
	reader := stage(t, "reader", pipelines.Func(func(_ context.Context, b []int) (struct{}, bool, error) {
		time.Sleep(time.Millisecond)
		mu.Lock()
		firsts = append(firsts, b[0])
		mu.Unlock()
		return struct{}{}, false, nil
	}))
	pipelines.Connect(batches, mutator)
	pipelines.Connect(batches, reader)

	if _, err := run(t, batches, pipelines.FromSlice(numbers(10))); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(firsts, -1) {
		t.Errorf("reader saw %v: the mutator's change leaked into its batch", firsts)
	}
}

func TestBatchValidation(t *testing.T) {
	cases := map[string][]pipelines.Option{
		"Retry":     {pipelines.Retry(1, nil)},
		"OnResult":  {pipelines.OnResult(func(pipelines.Result) {})},
		"RateLimit": {pipelines.RateLimit(10, 1)},
		"Ordered":   {pipelines.Ordered()},
	}
	for option, opts := range cases {
		if _, err := pipelines.NewBatch[int]("b", 10, 0, opts...); err == nil || !strings.Contains(err.Error(), option) {
			t.Errorf("%s: error %v, want one naming the option", option, err)
		}
	}

	if _, err := pipelines.NewBatch[int]("b", 0, 0); err == nil {
		t.Error("size 0: expected an error")
	}
	if _, err := pipelines.NewBatch[int]("b", 1, -time.Second); err == nil {
		t.Error("negative maxWait: expected an error")
	}
}

func TestSink(t *testing.T) {
	var written atomic.Int32
	failOnce := atomic.Bool{}
	sink := stage(t, "db", pipelines.Sink(func(_ context.Context, n int) error {
		if n == 3 && !failOnce.Swap(true) {
			return errors.New("deadlock, try again")
		}
		written.Add(1)
		return nil
	}), pipelines.Retry(1, nil))

	report, err := run(t, sink, pipelines.FromSlice(numbers(5)))
	if err != nil {
		t.Fatal(err)
	}
	if stats, _ := report.Stage("db"); written.Load() != 5 || stats.Retries != 1 {
		t.Errorf("wrote %d with stats %+v, want 5 written after 1 retry", written.Load(), stats)
	}
}

func TestOnResultHooksCombine(t *testing.T) {
	var first, second atomic.Int32
	s := stage(t, "s", identity(),
		pipelines.OnResult(func(pipelines.Result) { first.Add(1) }),
		pipelines.OnResult(func(pipelines.Result) { panic("broken hook") }),
		pipelines.OnResult(func(pipelines.Result) { second.Add(1) }),
	)

	report, _ := run(t, s, events(5))

	if first.Load() != 5 || second.Load() != 5 {
		t.Errorf("hooks called %d and %d times, want 5 each: a panicking hook must not stop the others", first.Load(), second.Load())
	}
	if stats, _ := report.Stage("s"); stats.Panics != 5 {
		t.Errorf("panics %d, want 5", stats.Panics)
	}
}

func TestRateLimit(t *testing.T) {
	t.Run("spaces out actions across workers", func(t *testing.T) {
		s := stage(t, "limited", identity(), pipelines.Workers(4), pipelines.RateLimit(50, 1))

		start := time.Now()
		_, _ = run(t, s, events(10))

		// One token up front, then one every 20ms.
		if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
			t.Errorf("10 values at 50/s took %v, want at least ~180ms", elapsed)
		}
	})

	t.Run("allows bursts", func(t *testing.T) {
		s := stage(t, "bursty", identity(), pipelines.Workers(4), pipelines.RateLimit(1, 10))

		start := time.Now()
		_, _ = run(t, s, events(10))

		if elapsed := time.Since(start); elapsed > time.Second {
			t.Errorf("a burst of 10 took %v, want it immediate", elapsed)
		}
	})

	t.Run("retries count", func(t *testing.T) {
		s := stage(t, "retrying", failFirst(1), pipelines.RateLimit(20, 1), pipelines.Retry(1, nil))

		start := time.Now()
		report, _ := run(t, s, events(2))

		if stats, _ := report.Stage("retrying"); stats.Succeeded != 2 || stats.Retries != 2 {
			t.Errorf("stats %+v, want 2 succeeded after 2 retries", stats)
		}
		if elapsed := time.Since(start); elapsed < 120*time.Millisecond {
			t.Errorf("4 attempts at 20/s took %v, want at least ~150ms", elapsed)
		}
	})

	t.Run("cancellation drops waiting values", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		dead := &letters[[]byte]{}
		s := stage(t, "slow", identity(), pipelines.RateLimit(0.5, 1), pipelines.DeadLetter(dead.handler))

		time.AfterFunc(50*time.Millisecond, cancel)

		var report pipelines.Report
		var err error
		finishes(t, func() { report, err = s.Run(ctx, events(3)) })

		stats, _ := report.Stage("slow")
		if stats.Succeeded != 1 || stats.Dropped != 2 || dead.len() != 2 {
			t.Errorf("stats %+v with %d dead letters, want 1 through and 2 dropped", stats, dead.len())
		}
		if !errors.Is(err, pipelines.ErrCancelled) {
			t.Errorf("Run error %v should wrap ErrCancelled", err)
		}
	})

	t.Run("validation", func(t *testing.T) {
		for _, opt := range []pipelines.Option{pipelines.RateLimit(0, 1), pipelines.RateLimit(-1, 1), pipelines.RateLimit(10, 0)} {
			if _, err := pipelines.NewStage("x", identity(), opt); err == nil {
				t.Error("expected an error")
			}
		}
	})
}

// jitter sleeps a random few hundred microseconds, so workers finish out of order.
func jitter() {
	time.Sleep(time.Duration(rand.IntN(500)) * time.Microsecond)
}

func TestOrdered(t *testing.T) {
	t.Run("publishes in input order", func(t *testing.T) {
		s := stage(t, "ordered", pipelines.Map(func(_ context.Context, n int) (int, error) {
			jitter()
			return n, nil
		}), pipelines.Workers(8), pipelines.Ordered())
		sink := &collector[int]{}
		pipelines.Connect(s, stage(t, "sink", sink.factory()))

		if _, err := run(t, s, pipelines.FromSlice(numbers(300))); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(sink.got, numbers(300)) {
			t.Errorf("sink got values out of order: %v", sink.got[:20])
		}
	})

	t.Run("skips failed, filtered and panicking values in place", func(t *testing.T) {
		s := stage(t, "ordered", pipelines.Func(func(_ context.Context, n int) (int, bool, error) {
			jitter()
			switch {
			case n%11 == 0:
				panic("eleven")
			case n%5 == 0:
				return 0, false, errors.New("five")
			}
			return n, n%7 != 0, nil
		}), pipelines.Workers(6), pipelines.Ordered())
		sink := &collector[int]{}
		pipelines.Connect(s, stage(t, "sink", sink.factory()))

		_, _ = run(t, s, pipelines.FromSlice(numbers(200)))

		var want []int
		for _, n := range numbers(200) {
			if n%11 != 0 && n%5 != 0 && n%7 != 0 {
				want = append(want, n)
			}
		}
		if !slices.Equal(sink.got, want) {
			t.Errorf("sink got %v..., want %v...", sink.got[:10], want[:10])
		}
	})

	t.Run("a slow value holds the rest back", func(t *testing.T) {
		release := make(chan struct{})
		s := stage(t, "ordered", pipelines.Map(func(_ context.Context, n int) (int, error) {
			if n == 0 {
				<-release
			}
			return n, nil
		}), pipelines.Workers(4), pipelines.Ordered())
		sink := &collector[int]{}
		pipelines.Connect(s, stage(t, "sink", sink.factory()))

		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = s.Run(context.Background(), pipelines.FromSlice(numbers(50)))
		}()

		time.Sleep(50 * time.Millisecond)
		if got := sink.seen.Load(); got != 0 {
			t.Errorf("sink got %d values while value 0 was still running, want 0", got)
		}

		close(release)
		finishes(t, func() { <-done })

		if !slices.Equal(sink.got, numbers(50)) {
			t.Errorf("sink got %d values, want all 50 in order", len(sink.got))
		}
	})

	t.Run("cancellation still finishes", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var processed atomic.Int32
		s := stage(t, "ordered", pipelines.Map(func(_ context.Context, n int) (int, error) {
			if processed.Add(1) == 20 {
				cancel()
			}
			jitter()
			return n, nil
		}), pipelines.Workers(4), pipelines.Ordered())
		pipelines.Connect(s, stage(t, "sink", (&collector[int]{}).factory()))

		var report pipelines.Report
		finishes(t, func() { report, _ = s.Run(ctx, pipelines.FromSlice(numbers(500))) })

		if stats, _ := report.Stage("ordered"); stats.Received != 500 || stats.Succeeded+stats.Failed+stats.Dropped != 500 {
			t.Errorf("stats %+v, want all 500 accounted for", stats)
		}
	})
}
