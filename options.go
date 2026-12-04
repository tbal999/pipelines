package pipelines

import (
	"errors"
	"fmt"
	"strings"
)

// PoolOption functional options within Pool
type PoolOption func(opt *internalOptions) error

type internalOptions struct {
	// the worker that is used in the pool
	worker Worker
	// the config bytes used by the worker
	configBytes []byte
	// how many workers do we want in the workerpool?
	workers int
	// the name of the workerpool
	name string
	// the error handler - what we want to do against errors within this worker pool?
	errorHandler func(err error)
	// called with every message the pool fails or drops
	deadLetter func(msg []byte, err error)
	// called after every message the pool processes
	onResult func(Result)

	// extra attempts after a failed Action, and the wait before each
	retries int
	backoff Backoff

	end bool

	buffer int
}

// Name of the Pool
func Name(name string) PoolOption {
	return func(opt *internalOptions) error {
		if strings.TrimSpace(name) == "" {
			return errors.New("must contain a name")
		}

		opt.name = name
		return nil
	}
}

// WorkerCount is how many workers are created. Defaults to 1.
func WorkerCount(workers int) PoolOption {
	return func(opt *internalOptions) error {
		if workers < 1 {
			return fmt.Errorf("worker count must be at least 1, got %d", workers)
		}

		opt.workers = workers
		return nil
	}
}

// BufferSize is the size of the egress channels buffer
func BufferSize(buffer int) PoolOption {
	return func(opt *internalOptions) error {
		if buffer < 0 {
			return fmt.Errorf("buffer size must not be negative, got %d", buffer)
		}

		opt.buffer = buffer
		return nil
	}
}

// Final makes the pool discard its results instead of publishing them,
// even if it has children in the PoolTree. A pool with no children
// discards its results anyway, so Final is optional on leaf pools.
func Final() PoolOption {
	return func(opt *internalOptions) error {
		opt.end = true
		return nil
	}
}

// WorkerConfigBytes is whatever the config is needed for the worker to work
func WorkerConfigBytes(workerConfig []byte) PoolOption {
	return func(opt *internalOptions) error {
		opt.configBytes = workerConfig
		return nil
	}
}

// WithWorker sets the worker that is cloned for each goroutine in the pool. Required.
func WithWorker(worker Worker) PoolOption {
	return func(opt *internalOptions) error {
		if worker == nil {
			return errors.New("must contain a worker")
		}

		opt.worker = worker

		return nil
	}
}

// ErrorHandler is called with every error in the pool: a worker failing to
// initialise or close, and a message failing (once, after its last attempt).
// Defaults to discarding errors. It is called from worker goroutines, so it
// must be safe for concurrent use.
func ErrorHandler(errorHandler func(err error)) PoolOption {
	return func(opt *internalOptions) error {
		if errorHandler == nil {
			return errors.New("must contain an errorHandler")
		}

		opt.errorHandler = errorHandler

		return nil
	}
}

// DeadLetter is called with every message the pool does not process
// successfully, as it was received, and the reason:
//
//   - ErrAction: Action failed on its last attempt (ErrPanic too if it panicked)
//   - ErrCancelled: the context was cancelled before the message was processed
//   - ErrInit: no worker in the pool was running to process it
//
// With a dead-letter handler, no message leaves the pipeline silently. It is
// called from worker goroutines, so it must be safe for concurrent use, and
// it holds up the worker that calls it, so slow work should be handed off.
func DeadLetter(handler func(msg []byte, err error)) PoolOption {
	return func(opt *internalOptions) error {
		if handler == nil {
			return errors.New("must contain a dead-letter handler")
		}

		opt.deadLetter = handler
		return nil
	}
}

// Retry makes the pool try a failed Action up to retries more times, waiting
// backoff(n) before retry n. A nil backoff retries immediately. Errors wrapped
// with Permanent, and panics, are not retried. Each attempt gets its own copy
// of the message, so a worker may modify its input.
func Retry(retries int, backoff Backoff) PoolOption {
	return func(opt *internalOptions) error {
		if retries < 0 {
			return fmt.Errorf("retries must not be negative, got %d", retries)
		}

		opt.retries = retries
		opt.backoff = backoff
		return nil
	}
}

// OnResult is called after every message the pool processes, successfully or
// not, with how long it took. Use it to feed metrics or tracing. It is called
// from worker goroutines, so it must be safe for concurrent use.
func OnResult(hook func(Result)) PoolOption {
	return func(opt *internalOptions) error {
		if hook == nil {
			return errors.New("must contain a result hook")
		}

		opt.onResult = hook
		return nil
	}
}
