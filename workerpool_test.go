package pipelines_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tbal999/pipelines"
)

// funcWorker is a Worker built from functions; nil functions are no-ops.
type funcWorker struct {
	init   func() error
	action func(input []byte) ([]byte, bool, error)
}

func (w *funcWorker) Clone() pipelines.Worker {
	clone := *w
	return &clone
}

func (w *funcWorker) Initialise([]byte) error {
	if w.init == nil {
		return nil
	}
	return w.init()
}

func (w *funcWorker) Close() error { return nil }

func (w *funcWorker) Action(input []byte) ([]byte, bool, error) {
	if w.action == nil {
		return input, true, nil
	}
	return w.action(input)
}

// source sends n events and closes the channel.
func source(n int) <-chan []byte {
	ch := make(chan []byte)
	go func() {
		defer close(ch)
		for i := 0; i < n; i++ {
			ch <- []byte(fmt.Sprintf("event %d", i))
		}
	}()
	return ch
}

// finishes fails the test if fn has not returned within a few seconds.
func finishes(t *testing.T, fn func()) {
	t.Helper()

	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("did not finish: pipeline is deadlocked")
	}
}

func newPool(t *testing.T, ctx context.Context, opts ...pipelines.PoolOption) *pipelines.Pool {
	t.Helper()

	pool, err := pipelines.NewPool(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return pool
}

func TestNewPoolValidation(t *testing.T) {
	ctx := context.Background()
	worker := pipelines.WithWorker(&funcWorker{})

	cases := map[string][]pipelines.PoolOption{
		"no worker":       {pipelines.Name("x")},
		"zero workers":    {worker, pipelines.WorkerCount(0)},
		"negative buffer": {worker, pipelines.BufferSize(-1)},
		"empty name":      {worker, pipelines.Name(" ")},
		"nil handler":     {worker, pipelines.ErrorHandler(nil)},
	}
	for name, opts := range cases {
		t.Run(name, func(t *testing.T) {
			pool, err := pipelines.NewPool(ctx, opts...)
			if err == nil {
				t.Fatal("expected an error")
			}
			if pool != nil {
				t.Fatal("expected no pool alongside an error")
			}
		})
	}

	t.Run("nil context", func(t *testing.T) {
		//nolint:staticcheck // passing nil on purpose
		if _, err := pipelines.NewPool(nil, worker); err == nil {
			t.Fatal("expected an error")
		}
	})

	t.Run("defaults run one worker and discard errors", func(t *testing.T) {
		pool := newPool(t, ctx, pipelines.WithWorker(&funcWorker{
			action: func([]byte) ([]byte, bool, error) { return nil, false, errors.New("boom") },
		}))

		finishes(t, func() { pool.Start(source(5)) })

		if pool.TotalFail() != 5 || pool.Total() != 5 {
			t.Fatalf("fail=%d total=%d, want 5 and 5", pool.TotalFail(), pool.Total())
		}
	})
}

func TestTreeDeliversEveryEvent(t *testing.T) {
	ctx := context.Background()

	var received atomic.Uint64
	stage1 := newPool(t, ctx, pipelines.Name("1"), pipelines.WorkerCount(2), pipelines.WithWorker(&funcWorker{}))
	stage2 := newPool(t, ctx, pipelines.Name("2"), pipelines.WorkerCount(2), pipelines.BufferSize(4), pipelines.WithWorker(&funcWorker{}))
	leaf := newPool(t, ctx, pipelines.Name("3"), pipelines.WorkerCount(2), pipelines.WithWorker(&funcWorker{
		action: func(input []byte) ([]byte, bool, error) {
			received.Add(1)
			return input, true, nil
		},
	}))

	tree := pipelines.PoolTree{
		WorkerPool: stage1,
		PublishTo: []pipelines.PoolTree{{
			WorkerPool: stage2,
			PublishTo:  []pipelines.PoolTree{{WorkerPool: leaf}},
		}},
	}

	finishes(t, func() { tree.Start(source(100)) })

	for _, pool := range []*pipelines.Pool{stage1, stage2, leaf} {
		if pool.TotalSuccess() != 100 {
			t.Errorf("pool %s: success=%d, want 100", pool.Name(), pool.TotalSuccess())
		}
	}
	if received.Load() != 100 {
		t.Errorf("leaf received %d events, want 100", received.Load())
	}
}

func TestInitFailureInChildDoesNotDeadlock(t *testing.T) {
	ctx := context.Background()

	var initErrors atomic.Uint64
	parent := newPool(t, ctx, pipelines.Name("parent"), pipelines.WithWorker(&funcWorker{}))
	child := newPool(t, ctx,
		pipelines.Name("child"),
		pipelines.WorkerCount(2),
		pipelines.WithWorker(&funcWorker{init: func() error { return errors.New("no config") }}),
		pipelines.ErrorHandler(func(err error) {
			if errors.Is(err, pipelines.ErrInit) {
				initErrors.Add(1)
			}
		}),
	)

	tree := pipelines.PoolTree{
		WorkerPool: parent,
		PublishTo:  []pipelines.PoolTree{{WorkerPool: child}},
	}

	finishes(t, func() { tree.Start(source(50)) })

	if initErrors.Load() != 2 {
		t.Errorf("init errors reported: %d, want 2", initErrors.Load())
	}
	if parent.TotalSuccess() != 50 {
		t.Errorf("parent success=%d, want 50", parent.TotalSuccess())
	}
	if stats := child.Stats(); stats.Dropped != 50 || stats.Received != 50 {
		t.Errorf("child dropped=%d received=%d, want every event received and dropped", stats.Dropped, stats.Received)
	}
}

func TestPartialInitFailureKeepsProcessing(t *testing.T) {
	var clones atomic.Int32
	pool := newPool(t, context.Background(),
		pipelines.WorkerCount(3),
		pipelines.WithWorker(&funcWorker{init: func() error {
			if clones.Add(1) == 1 {
				return errors.New("first worker fails")
			}
			return nil
		}}),
	)

	finishes(t, func() { pool.Start(source(60)) })

	if pool.TotalSuccess() != 60 {
		t.Fatalf("success=%d, want all 60 events handled by the healthy workers", pool.TotalSuccess())
	}
}

func TestFanOutGivesEachChildItsOwnCopy(t *testing.T) {
	ctx := context.Background()

	parent := newPool(t, ctx, pipelines.Name("parent"), pipelines.WithWorker(&funcWorker{}))
	mutator := newPool(t, ctx, pipelines.Name("mutator"), pipelines.WithWorker(&funcWorker{
		action: func(input []byte) ([]byte, bool, error) {
			for i := range input {
				input[i] = 'X'
			}
			return input, true, nil
		},
	}))

	var mu sync.Mutex
	var seen []string
	reader := newPool(t, ctx, pipelines.Name("reader"), pipelines.WithWorker(&funcWorker{
		action: func(input []byte) ([]byte, bool, error) {
			time.Sleep(time.Millisecond) // give the mutator time to write first
			mu.Lock()
			seen = append(seen, string(input))
			mu.Unlock()
			return input, true, nil
		},
	}))

	for _, order := range [][]pipelines.PoolTree{
		{{WorkerPool: mutator}, {WorkerPool: reader}},
		{{WorkerPool: reader}, {WorkerPool: mutator}},
	} {
		seen = nil
		tree := pipelines.PoolTree{WorkerPool: parent, PublishTo: order}

		finishes(t, func() { tree.Start(source(20)) })

		if len(seen) != 20 {
			t.Fatalf("reader saw %d events, want 20", len(seen))
		}
		for _, s := range seen {
			if s[0] == 'X' {
				t.Fatalf("reader saw %q: a sibling's mutation leaked into its input", s)
			}
		}
	}
}

func TestGetOutputChannelsDuringRun(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	pool := newPool(t, context.Background(), pipelines.WithWorker(&funcWorker{
		action: func(input []byte) ([]byte, bool, error) {
			close(entered)
			<-release
			return input, true, nil
		},
	}))
	tree := pipelines.PoolTree{
		WorkerPool: pool,
		PublishTo:  []pipelines.PoolTree{{WorkerPool: newPool(t, context.Background(), pipelines.WithWorker(&funcWorker{}))}},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		tree.Start(source(1))
	}()

	<-entered // the pool is now mid-run

	finishes(t, func() {
		if got := len(pool.GetOutputChannels()); got != 1 {
			t.Errorf("got %d output channels, want 1", got)
		}
	})

	close(release)
	finishes(t, func() { <-done })
}

func TestCancelledContextStillReturns(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	parent := newPool(t, ctx, pipelines.Name("parent"), pipelines.WithWorker(&funcWorker{}))
	child := newPool(t, ctx, pipelines.Name("child"), pipelines.WithWorker(&funcWorker{}))
	tree := pipelines.PoolTree{WorkerPool: parent, PublishTo: []pipelines.PoolTree{{WorkerPool: child}}}

	finishes(t, func() { tree.Start(source(100)) })

	if stats := parent.Stats(); stats.Succeeded+stats.Failed != 0 || stats.Dropped != 100 {
		t.Errorf("parent after cancellation: %+v, want all 100 events dropped", stats)
	}
}

func TestDuplicatePoolPanics(t *testing.T) {
	pool := newPool(t, context.Background(), pipelines.Name("twice"), pipelines.WithWorker(&funcWorker{}))
	tree := pipelines.PoolTree{
		WorkerPool: newPool(t, context.Background(), pipelines.WithWorker(&funcWorker{})),
		PublishTo:  []pipelines.PoolTree{{WorkerPool: pool}, {WorkerPool: pool}},
	}

	defer func() {
		if recover() == nil {
			t.Fatal("expected a panic for a pool used twice")
		}
	}()

	tree.Start(source(1))
}
