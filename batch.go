package pipelines

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// NewBatch builds a stage that groups its input into batches of up to size
// values. A batch is published when it is full, when maxWait has passed since
// its first value, or when the input is closed; a maxWait of 0 waits for a
// full batch or the end of the input.
//
// Each worker builds its own batches, so with Workers(n) up to n batches fill
// at once. Stats count values, not batches. If the run is cancelled, values in
// unpublished batches are dropped and passed to DeadLetter.
//
// A batch stage takes Workers, Buffer, ErrorHandler, DeadLetter and CopyWith.
// Each child but the last gets its own copy of the batch slice; the values in
// it are shared unless CopyWith is set. Retry, OnResult, RateLimit and Ordered
// apply to worker stages, and NewBatch returns an error for them.
func NewBatch[T any](name string, size int, maxWait time.Duration, opts ...Option) (*Stage[T, []T], error) {
	if size < 1 {
		return nil, fmt.Errorf("pipelines: batch stage %q: size must be at least 1, got %d", name, size)
	}

	if maxWait < 0 {
		return nil, fmt.Errorf("pipelines: batch stage %q: maxWait must not be negative, got %v", name, maxWait)
	}

	unused := func() (Worker[T, []T], error) { return nil, errors.New("a batch stage has no workers") }

	s, err := NewStage(name, unused, opts...)
	if err != nil {
		return nil, err
	}

	unsupported := []struct {
		option string
		set    bool
	}{
		{"Retry", s.settings.retries > 0},
		{"OnResult", len(s.settings.onResult) > 0},
		{"RateLimit", s.settings.limiter != nil},
		{"Ordered", s.settings.ordered},
	}

	for _, u := range unsupported {
		if u.set {
			return nil, fmt.Errorf("pipelines: batch stage %q: %s does not apply to a batch stage", name, u.option)
		}
	}

	if s.copyOut == nil {
		s.copyOut = slices.Clone[[]T]
	}

	s.loop = func(ctx context.Context, input <-chan T, outputs []chan<- []T, rs *runState) {
		batchLoop(ctx, s, input, outputs, rs, size, maxWait)
	}

	return s, nil
}

func batchLoop[T any](ctx context.Context, s *Stage[T, []T], input <-chan T, outputs []chan<- []T, rs *runState, size int, maxWait time.Duration) {
	rs.initialised.Add(1)

	batch := make([]T, 0, size)

	// timeout fires maxWait after a batch's first value; it is nil while the
	// batch is empty, so a stale tick can never flush the next batch early.
	var timer *time.Timer
	var timeout <-chan time.Time

	flush := func() {
		if timer != nil {
			timer.Stop()
			timer, timeout = nil, nil
		}

		if len(batch) == 0 {
			return
		}

		s.publish(batch, outputs)
		s.stats.succeeded.Add(uint64(len(batch)))
		batch = make([]T, 0, size)
	}

	done := ctx.Done()

	cancel := func() {
		cancelErr := fmt.Errorf("%w: stage %q: %w", ErrCancelled, s.name, context.Cause(ctx))

		for _, in := range batch {
			s.drop(in, cancelErr)
			rs.cancelled.Add(1)
		}

		for in := range input {
			s.stats.received.Add(1)
			s.drop(in, cancelErr)
			rs.cancelled.Add(1)
		}

		if timer != nil {
			timer.Stop()
		}
	}

	for {
		select {
		case in, ok := <-input:
			if !ok {
				flush()
				return
			}

			s.stats.received.Add(1)

			if cancelled(done) {
				batch = append(batch, in)
				cancel()
				return
			}

			batch = append(batch, in)

			if len(batch) == 1 && maxWait > 0 {
				timer = time.NewTimer(maxWait)
				timeout = timer.C
			}

			if len(batch) >= size {
				flush()
			}

		case <-timeout:
			timer, timeout = nil, nil
			flush()

		case <-done:
			cancel()
			return
		}
	}
}
