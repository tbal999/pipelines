package pipelines

import (
	"errors"
	"fmt"
)

// Option configures a stage. See NewStage.
type Option func(*settings) error

type settings struct {
	workers      int
	buffer       int
	retries      int
	backoff      Backoff
	errorHandler func(error)
	onResult     []func(Result)
	limiter      *limiter
	ordered      bool

	// Typed hooks are stored untyped and checked against the stage's types
	// in NewStage, because an Option can't carry the stage's type parameters.
	deadLetter any // func(In, error)
	copier     any // func(Out) Out
}

// Workers sets how many goroutines the stage runs. Defaults to 1.
func Workers(n int) Option {
	return func(s *settings) error {
		if n < 1 {
			return fmt.Errorf("Workers must be at least 1, got %d", n)
		}

		s.workers = n
		return nil
	}
}

// Buffer sets the capacity of the stage's input queue, which its parents
// publish to. Defaults to 0 (unbuffered). It has no effect on the stage Run
// is called on, which reads the caller's channel.
func Buffer(n int) Option {
	return func(s *settings) error {
		if n < 0 {
			return fmt.Errorf("Buffer must not be negative, got %d", n)
		}

		s.buffer = n
		return nil
	}
}

// Retry makes the stage try a failed Action up to retries more times, waiting
// backoff(n) before retry n. A nil backoff retries immediately. Errors marked
// with Permanent, and panics, are not retried, and cancelling the run stops
// the wait.
//
// A []byte input is copied for each attempt. For other types, an Action that
// is retried must not modify its input.
func Retry(retries int, backoff Backoff) Option {
	return func(s *settings) error {
		if retries < 0 {
			return fmt.Errorf("Retry must not be negative, got %d", retries)
		}

		s.retries = retries
		s.backoff = backoff
		return nil
	}
}

// ErrorHandler is called with every error in the stage: a worker failing to
// start, close or process a value (once, after the last attempt), and a panic
// in a DeadLetter or OnResult handler. Defaults to discarding errors.
//
// Handlers run on the stage's worker goroutines, so they must be safe for
// concurrent use and should be quick. A panic in the handler is recovered and
// counted in Stats.Panics.
func ErrorHandler(handler func(error)) Option {
	return func(s *settings) error {
		if handler == nil {
			return errors.New("ErrorHandler must not be nil")
		}

		s.errorHandler = handler
		return nil
	}
}

// OnResult is called after every value the stage processes, successfully or
// not, with how long it took. Use it for metrics and tracing. It can be given
// more than once: every hook is called, in order. Hooks run on the stage's
// worker goroutines; a panic in one is recovered and reported.
func OnResult(hook func(Result)) Option {
	return func(s *settings) error {
		if hook == nil {
			return errors.New("OnResult must not be nil")
		}

		s.onResult = append(s.onResult, hook)
		return nil
	}
}

// RateLimit makes the stage start at most perSecond actions a second across
// all its workers, allowing bursts of up to burst. Every attempt counts,
// retries included. A value waiting for its turn when the run is cancelled is
// dropped with ErrCancelled.
func RateLimit(perSecond float64, burst int) Option {
	return func(s *settings) error {
		if perSecond <= 0 {
			return fmt.Errorf("RateLimit must be positive, got %v", perSecond)
		}

		if burst < 1 {
			return fmt.Errorf("RateLimit burst must be at least 1, got %d", burst)
		}

		s.limiter = newLimiter(perSecond, burst)
		return nil
	}
}

// Ordered makes the stage publish its results in the order it received its
// input, even with several workers. Values that fail or are filtered out are
// skipped. A worker can run ahead of the oldest unfinished value by a bounded
// window, so one slow value holds results back rather than letting them pile
// up without limit. Ordering applies within the stage: a stage with several
// parents receives their values interleaved.
func Ordered() Option {
	return func(s *settings) error {
		s.ordered = true
		return nil
	}
}

// DeadLetter is called with every value the stage does not process
// successfully, with the reason:
//
//   - ErrAction: Action failed on its last attempt (ErrPanic too if it panicked)
//   - ErrCancelled: the run was cancelled before the value was processed
//   - ErrInit: no worker in the stage was running to process it
//
// With a dead-letter handler, no value leaves the pipeline silently. A []byte
// value arrives as it was received; other values arrive as the worker left
// them. The handler's In must be the stage's input type, or NewStage returns
// an error. It runs on the stage's worker goroutines, so slow work should be
// handed off; a panic in it is recovered and reported.
func DeadLetter[In any](handler func(in In, err error)) Option {
	return func(s *settings) error {
		if handler == nil {
			return errors.New("DeadLetter must not be nil")
		}

		s.deadLetter = handler
		return nil
	}
}

// CopyWith sets how the stage copies a result when it publishes to more than
// one child: every child but the last gets copy(result). Without it, children
// share the value, so they must not modify it. A []byte result is copied
// automatically. The function's T must be the stage's output type, or
// NewStage returns an error.
func CopyWith[T any](copy func(T) T) Option {
	return func(s *settings) error {
		if copy == nil {
			return errors.New("CopyWith must not be nil")
		}

		s.copier = copy
		return nil
	}
}
