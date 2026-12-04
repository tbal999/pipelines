package pipelines_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tbal999/pipelines"
)

// events sends n []byte values, "event 0" to "event n-1", and closes the channel.
func events(n int) <-chan []byte {
	ch := make(chan []byte)
	go func() {
		defer close(ch)
		for i := 0; i < n; i++ {
			ch <- []byte(fmt.Sprintf("event %d", i))
		}
	}()
	return ch
}

// values sends vs and closes the channel.
func values[T any](vs ...T) <-chan T {
	ch := make(chan T)
	go func() {
		defer close(ch)
		for _, v := range vs {
			ch <- v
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

func stage[In, Out any](t *testing.T, name string, factory pipelines.Factory[In, Out], opts ...pipelines.Option) *pipelines.Stage[In, Out] {
	t.Helper()

	s, err := pipelines.NewStage(name, factory, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func identity() pipelines.Factory[[]byte, []byte] {
	return pipelines.Map(func(_ context.Context, b []byte) ([]byte, error) { return b, nil })
}

// run runs s over input and fails the test if it doesn't finish.
func run[In, Out any](t *testing.T, s *pipelines.Stage[In, Out], input <-chan In) (pipelines.Report, error) {
	t.Helper()

	var report pipelines.Report
	var err error
	finishes(t, func() { report, err = s.Run(context.Background(), input) })
	return report, err
}

// collector is a leaf stage worker that records what it receives.
type collector[T any] struct {
	mu   sync.Mutex
	got  []T
	seen atomic.Int64
}

func (c *collector[T]) factory() pipelines.Factory[T, struct{}] {
	return pipelines.Func(func(_ context.Context, v T) (struct{}, bool, error) {
		c.mu.Lock()
		defer c.mu.Unlock()

		c.got = append(c.got, v)
		c.seen.Add(1)
		return struct{}{}, false, nil
	})
}

// letters collects dead-lettered values.
type letters[T any] struct {
	mu   sync.Mutex
	vals []T
	errs []error
}

func (l *letters[T]) handler(v T, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.vals = append(l.vals, v)
	l.errs = append(l.errs, err)
}

func (l *letters[T]) len() int {
	l.mu.Lock()
	defer l.mu.Unlock()

	return len(l.vals)
}

// closingWorker is a stateful worker that counts its Close calls.
type closingWorker struct {
	action func(context.Context, []byte) ([]byte, bool, error)
	closed *atomic.Int32
}

func (w *closingWorker) Action(ctx context.Context, in []byte) ([]byte, bool, error) {
	if w.action == nil {
		return in, true, nil
	}
	return w.action(ctx, in)
}

func (w *closingWorker) Close() error {
	w.closed.Add(1)
	return nil
}
