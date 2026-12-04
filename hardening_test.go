package pipelines_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tbal999/pipelines"
)

// letters collects dead-lettered messages.
type letters struct {
	mu   sync.Mutex
	msgs []string
	errs []error
}

func (l *letters) handler(msg []byte, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.msgs = append(l.msgs, string(msg))
	l.errs = append(l.errs, err)
}

func (l *letters) len() int {
	l.mu.Lock()
	defer l.mu.Unlock()

	return len(l.msgs)
}

func TestPanicInActionIsRecoveredAndWorkerReplaced(t *testing.T) {
	var inits atomic.Int32
	dead := &letters{}

	pool := newPool(t, context.Background(),
		pipelines.Name("panicky"),
		pipelines.DeadLetter(dead.handler),
		pipelines.WithWorker(&funcWorker{
			init: func() error { inits.Add(1); return nil },
			action: func(input []byte) ([]byte, bool, error) {
				if string(input) == "event 3" {
					panic("bad event")
				}
				return input, true, nil
			},
		}),
	)

	var stats pipelines.Stats
	var err error
	finishes(t, func() { stats, err = pool.Run(source(10)) })

	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if stats.Succeeded != 9 || stats.Failed != 1 || stats.Panics != 1 || stats.Received != 10 {
		t.Errorf("stats %+v, want 9 succeeded, 1 failed, 1 panic", stats)
	}
	if inits.Load() != 2 {
		t.Errorf("Initialise called %d times, want 2: the worker is replaced after a panic", inits.Load())
	}
	if dead.len() != 1 || dead.msgs[0] != "event 3" {
		t.Fatalf("dead letters %q, want [event 3]", dead.msgs)
	}
	if !errors.Is(dead.errs[0], pipelines.ErrPanic) || !errors.Is(dead.errs[0], pipelines.ErrAction) {
		t.Errorf("dead-letter error %v should wrap ErrPanic and ErrAction", dead.errs[0])
	}
}

func TestPanicInInitialiseDropsInput(t *testing.T) {
	dead := &letters{}
	pool := newPool(t, context.Background(),
		pipelines.WorkerCount(2),
		pipelines.DeadLetter(dead.handler),
		pipelines.WithWorker(&funcWorker{init: func() error { panic("no config") }}),
	)

	var stats pipelines.Stats
	var err error
	finishes(t, func() { stats, err = pool.Run(source(10)) })

	if !errors.Is(err, pipelines.ErrInit) || !errors.Is(err, pipelines.ErrPanic) {
		t.Errorf("Run error %v should wrap ErrInit and ErrPanic", err)
	}
	if stats.Dropped != 10 || dead.len() != 10 {
		t.Errorf("dropped=%d dead letters=%d, want 10 and 10", stats.Dropped, dead.len())
	}
}

func TestFailedReplacementDropsTheRest(t *testing.T) {
	var inits atomic.Int32
	pool := newPool(t, context.Background(), pipelines.WithWorker(&funcWorker{
		init: func() error {
			if inits.Add(1) > 1 {
				return errors.New("cannot reconnect")
			}
			return nil
		},
		action: func([]byte) ([]byte, bool, error) { panic("boom") },
	}))

	var stats pipelines.Stats
	var err error
	finishes(t, func() { stats, err = pool.Run(source(10)) })

	if !errors.Is(err, pipelines.ErrInit) {
		t.Errorf("Run error %v should wrap ErrInit", err)
	}
	if stats.Failed != 1 || stats.Dropped != 9 {
		t.Errorf("stats %+v, want 1 failed and 9 dropped", stats)
	}
}

// failFirst fails each distinct message the first n times it is seen.
func failFirst(n int) func([]byte) ([]byte, bool, error) {
	var mu sync.Mutex
	seen := map[string]int{}

	return func(input []byte) ([]byte, bool, error) {
		mu.Lock()
		defer mu.Unlock()

		seen[string(input)]++
		if seen[string(input)] <= n {
			return nil, false, errors.New("transient")
		}
		return input, true, nil
	}
}

func TestRetry(t *testing.T) {
	t.Run("succeeds within the retry budget", func(t *testing.T) {
		pool := newPool(t, context.Background(),
			pipelines.Retry(2, pipelines.ConstantBackoff(time.Millisecond)),
			pipelines.WithWorker(&funcWorker{action: failFirst(2)}),
		)

		var stats pipelines.Stats
		finishes(t, func() { stats, _ = pool.Run(source(5)) })

		if stats.Succeeded != 5 || stats.Retries != 10 {
			t.Errorf("stats %+v, want 5 succeeded after 10 retries", stats)
		}
	})

	t.Run("fails once the budget is spent", func(t *testing.T) {
		var attempts []int
		var mu sync.Mutex
		pool := newPool(t, context.Background(),
			pipelines.Retry(1, nil),
			pipelines.OnResult(func(r pipelines.Result) {
				mu.Lock()
				attempts = append(attempts, r.Attempts)
				mu.Unlock()
			}),
			pipelines.WithWorker(&funcWorker{action: failFirst(5)}),
		)

		var stats pipelines.Stats
		finishes(t, func() { stats, _ = pool.Run(source(3)) })

		if stats.Failed != 3 || stats.Retries != 3 {
			t.Errorf("stats %+v, want 3 failed after 3 retries", stats)
		}
		for _, a := range attempts {
			if a != 2 {
				t.Errorf("attempts %v, want 2 for each message", attempts)
				break
			}
		}
	})

	t.Run("each attempt gets the original message", func(t *testing.T) {
		var mu sync.Mutex
		var inputs []string
		first := true
		pool := newPool(t, context.Background(),
			pipelines.Retry(1, nil),
			pipelines.WithWorker(&funcWorker{action: func(input []byte) ([]byte, bool, error) {
				mu.Lock()
				defer mu.Unlock()

				inputs = append(inputs, string(input))
				if first {
					first = false
					copy(input, "XXXX")
					return nil, false, errors.New("transient")
				}
				return input, true, nil
			}}),
		)

		finishes(t, func() { _, _ = pool.Run(source(1)) })

		if len(inputs) != 2 || inputs[1] != "event 0" {
			t.Errorf("attempts saw %q, want the retry to see \"event 0\"", inputs)
		}
	})

	t.Run("permanent errors are not retried", func(t *testing.T) {
		errBad := errors.New("bad payload")
		dead := &letters{}
		pool := newPool(t, context.Background(),
			pipelines.Retry(5, nil),
			pipelines.DeadLetter(dead.handler),
			pipelines.WithWorker(&funcWorker{action: func([]byte) ([]byte, bool, error) {
				return nil, false, pipelines.Permanent(errBad)
			}}),
		)

		var stats pipelines.Stats
		finishes(t, func() { stats, _ = pool.Run(source(2)) })

		if stats.Retries != 0 || stats.Failed != 2 {
			t.Errorf("stats %+v, want 2 failed with no retries", stats)
		}
		if dead.len() != 2 || !errors.Is(dead.errs[0], errBad) || !pipelines.IsPermanent(dead.errs[0]) {
			t.Errorf("dead-letter errors %v should wrap the worker's permanent error", dead.errs)
		}
	})

	t.Run("cancellation interrupts the backoff", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		pool := newPool(t, ctx,
			pipelines.Retry(3, pipelines.ConstantBackoff(time.Hour)),
			pipelines.WithWorker(&funcWorker{action: func([]byte) ([]byte, bool, error) {
				cancel()
				return nil, false, errors.New("transient")
			}}),
		)

		var stats pipelines.Stats
		finishes(t, func() { stats, _ = pool.Run(source(1)) })

		if stats.Failed != 1 || stats.Retries != 0 {
			t.Errorf("stats %+v, want 1 failed and no retries", stats)
		}
	})
}

func TestDeadLetterGetsTheOriginalMessage(t *testing.T) {
	dead := &letters{}
	pool := newPool(t, context.Background(),
		pipelines.DeadLetter(dead.handler),
		pipelines.WithWorker(&funcWorker{action: func(input []byte) ([]byte, bool, error) {
			copy(input, "XXXX")
			return nil, false, errors.New("failed")
		}}),
	)

	finishes(t, func() { _, _ = pool.Run(source(1)) })

	if dead.len() != 1 || dead.msgs[0] != "event 0" {
		t.Errorf("dead letters %q, want [\"event 0\"] as received", dead.msgs)
	}
}

func TestCancellationDeadLettersEveryMessage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	dead := &letters{}
	pool := newPool(t, ctx, pipelines.Name("cancelled"), pipelines.DeadLetter(dead.handler), pipelines.WithWorker(&funcWorker{}))

	var stats pipelines.Stats
	var err error
	finishes(t, func() { stats, err = pool.Run(source(100)) })

	if stats.Dropped != 100 || dead.len() != 100 {
		t.Errorf("dropped=%d dead letters=%d, want 100 and 100", stats.Dropped, dead.len())
	}
	if !errors.Is(err, pipelines.ErrCancelled) || !errors.Is(err, context.Canceled) {
		t.Errorf("Run error %v should wrap ErrCancelled and context.Canceled", err)
	}
	if !errors.Is(dead.errs[0], pipelines.ErrCancelled) {
		t.Errorf("dead-letter error %v should wrap ErrCancelled", dead.errs[0])
	}
}

func TestTreeRunReport(t *testing.T) {
	ctx := context.Background()
	failing := &funcWorker{action: func(input []byte) ([]byte, bool, error) {
		if strings.HasSuffix(string(input), "0") {
			return nil, false, errors.New("ends in zero")
		}
		return input, true, nil
	}}

	tree := pipelines.PoolTree{
		WorkerPool: newPool(t, ctx, pipelines.Name("root"), pipelines.WithWorker(&funcWorker{})),
		PublishTo: []pipelines.PoolTree{
			{WorkerPool: newPool(t, ctx, pipelines.Name("left"), pipelines.WithWorker(failing))},
			{WorkerPool: newPool(t, ctx, pipelines.Name("right"), pipelines.WithWorker(&funcWorker{}))},
		},
	}

	var report pipelines.Report
	var err error
	finishes(t, func() { report, err = tree.Run(source(20)) })

	if err != nil {
		t.Fatalf("Run error: %v", err)
	}

	var names []string
	for _, stats := range report.Pools {
		names = append(names, stats.Name)
	}
	if strings.Join(names, ",") != "root,left,right" {
		t.Errorf("report order %v, want pre-order root,left,right", names)
	}

	left, ok := report.Pool("left")
	if !ok || left.Succeeded != 18 || left.Failed != 2 {
		t.Errorf("left stats %+v, want 18 succeeded and 2 failed", left)
	}

	// A second run reports only its own messages.
	finishes(t, func() { report, _ = tree.Run(source(5)) })
	if root, _ := report.Pool("root"); root.Received != 5 {
		t.Errorf("second run: root received %d, want 5", root.Received)
	}
}

func TestTreeRunRejectsInvalidTrees(t *testing.T) {
	ctx := context.Background()
	pool := newPool(t, ctx, pipelines.Name("twice"), pipelines.WithWorker(&funcWorker{}))

	cases := map[string]pipelines.PoolTree{
		"nil root":       {},
		"nil child":      {WorkerPool: pool, PublishTo: []pipelines.PoolTree{{}}},
		"duplicate pool": {WorkerPool: pool, PublishTo: []pipelines.PoolTree{{WorkerPool: pool}}},
	}
	for name, tree := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := tree.Run(make(chan []byte)); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

type contextWorker struct {
	funcWorker
	gotCtx *atomic.Bool
}

func (w *contextWorker) Clone() pipelines.Worker {
	clone := *w
	return &clone
}

func (w *contextWorker) Action([]byte) ([]byte, bool, error) {
	return nil, false, errors.New("Action should not be called on a ContextWorker")
}

func (w *contextWorker) ActionContext(ctx context.Context, input []byte) ([]byte, bool, error) {
	if ctx != nil {
		w.gotCtx.Store(true)
	}
	return input, true, nil
}

func TestContextWorkerGetsTheContext(t *testing.T) {
	gotCtx := &atomic.Bool{}
	pool := newPool(t, context.Background(), pipelines.WithWorker(&contextWorker{gotCtx: gotCtx}))

	var stats pipelines.Stats
	finishes(t, func() { stats, _ = pool.Run(source(3)) })

	if stats.Succeeded != 3 || !gotCtx.Load() {
		t.Errorf("stats %+v, ctx passed=%v: want ActionContext used for all 3", stats, gotCtx.Load())
	}
}

func TestOnResultSeesEveryProcessedMessage(t *testing.T) {
	var results, failures atomic.Int32
	pool := newPool(t, context.Background(),
		pipelines.WorkerCount(3),
		pipelines.OnResult(func(r pipelines.Result) {
			results.Add(1)
			if r.Err != nil {
				failures.Add(1)
			}
			if r.Pool != "observed" || r.Duration < 0 || r.Attempts != 1 {
				t.Errorf("unexpected result %+v", r)
			}
		}),
		pipelines.Name("observed"),
		pipelines.WithWorker(&funcWorker{action: failFirst(1)}),
	)

	finishes(t, func() { _, _ = pool.Run(source(30)) })

	if results.Load() != 30 || failures.Load() != 30 {
		t.Errorf("results=%d failures=%d, want 30 and 30", results.Load(), failures.Load())
	}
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

func TestPoolRunsAloneAfterATreeRun(t *testing.T) {
	ctx := context.Background()
	parent := newPool(t, ctx, pipelines.Name("parent"), pipelines.WithWorker(&funcWorker{}))
	tree := pipelines.PoolTree{
		WorkerPool: parent,
		PublishTo:  []pipelines.PoolTree{{WorkerPool: newPool(t, ctx, pipelines.WithWorker(&funcWorker{}))}},
	}

	finishes(t, func() { _, _ = tree.Run(source(5)) })

	// The tree closed the parent's output channels; running it alone must not send on them.
	var stats pipelines.Stats
	finishes(t, func() { stats, _ = parent.Run(source(5)) })

	if stats.Succeeded != 5 {
		t.Errorf("stats %+v, want 5 succeeded", stats)
	}
}
