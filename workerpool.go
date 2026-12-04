package pipelines

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
)

type Pool struct {
	// mu guards Channels.
	mu *sync.Mutex
	// runMu serialises runs of the same pool: a pool runs once at a time.
	runMu   *sync.Mutex
	options *internalOptions
	success *uint64
	fail    *uint64
	total   *uint64
	ctx     context.Context

	Channels []chan []byte
}

// GetOutputChannels returns the pool's egress channels, one per child in the PoolTree.
func (p *Pool) GetOutputChannels() []chan []byte {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.Channels
}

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

// ErrorHandler is called with every error in the pool. Defaults to discarding errors.
func ErrorHandler(errorHandler func(err error)) PoolOption {
	return func(opt *internalOptions) error {
		if errorHandler == nil {
			return errors.New("must contain an errorHandler")
		}

		opt.errorHandler = errorHandler

		return nil
	}
}

// NewPool builds a Pool. WithWorker is required; WorkerCount defaults to 1
// and ErrorHandler defaults to discarding errors.
func NewPool(ctx context.Context, opts ...PoolOption) (*Pool, error) {
	if ctx == nil {
		return nil, errors.New("must contain a context")
	}

	p := Pool{}

	var success, fail, total uint64

	p.success = &success
	p.fail = &fail
	p.total = &total
	p.ctx = ctx
	p.mu = &sync.Mutex{}
	p.runMu = &sync.Mutex{}

	p.options = &internalOptions{
		workers:      1,
		errorHandler: func(error) {},
	}

	for _, opt := range opts {
		if err := opt(p.options); err != nil {
			return nil, err
		}
	}

	if p.options.worker == nil {
		return nil, errors.New("must contain a worker: use WithWorker")
	}

	return &p, nil
}

func (p *Pool) TotalSuccess() uint64 {
	count := atomic.LoadUint64(p.success)
	return count
}

func (p *Pool) TotalFail() uint64 {
	count := atomic.LoadUint64(p.fail)
	return count
}

func (p *Pool) Total() uint64 {
	count := atomic.LoadUint64(p.total)
	return count
}

func (p *Pool) Name() string {
	return p.options.name
}

func (p *Pool) BufferSize() int {
	return p.options.buffer
}

func (p *Pool) Lock() {
	p.mu.Lock()
}

func (p *Pool) Unlock() {
	p.mu.Unlock()
}

// Start runs the pool's workers over inputChan until it is closed, then
// closes the pool's output channels. It always reads inputChan until it is
// closed, even if every worker failed to initialise, so a producer feeding
// this pool can never be left blocked.
func (p *Pool) Start(inputChan <-chan []byte) {
	p.run(inputChan, p.GetOutputChannels())
}

func (p *Pool) run(inputChan <-chan []byte, channels []chan []byte) {
	p.runMu.Lock()
	defer p.runMu.Unlock()

	wg := &sync.WaitGroup{}

	for i := 0; i < p.options.workers; i++ {
		wg.Add(1)

		go func() {
			defer wg.Done()
			p.startWorker(inputChan, channels)
		}()
	}

	wg.Wait()

	for index := range channels {
		close(channels[index])
	}

	// Workers that are still healthy only return once inputChan is closed,
	// so this only has work to do when every worker failed to initialise.
	for range inputChan {
		atomic.AddUint64(p.fail, 1)
		atomic.AddUint64(p.total, 1)
	}
}

func (p *Pool) startWorker(inputChan <-chan []byte, channels []chan []byte) {
	clonedWorker := p.options.worker.Clone()

	if err := clonedWorker.Initialise(p.options.configBytes); err != nil {
		p.options.errorHandler(fmt.Errorf("%w: worker name: %s -> %v", ErrInit, p.options.name, err))
		return
	}

	defer func() {
		if err := clonedWorker.Close(); err != nil {
			p.options.errorHandler(fmt.Errorf("%w: worker name: %s -> %v", ErrClose, p.options.name, err))
		}
	}()

	for x := range inputChan {
		select {
		case <-p.ctx.Done():
			for range inputChan {
				// drain and finish
			}
			return
		default:
			// continue processing
		}

		result, send, err := clonedWorker.Action(x)
		if err != nil {
			p.options.errorHandler(fmt.Errorf("%w: worker name: %s -> %v", ErrAction, p.options.name, err))
			atomic.AddUint64(p.fail, 1)
		} else {
			if !p.options.end && send {
				p.publish(result, channels)
			}
			atomic.AddUint64(p.success, 1)
		}

		atomic.AddUint64(p.total, 1)
	}
}

// publish sends result to every child. Each child except the last gets its
// own copy, so a worker that modifies its input cannot affect a sibling branch.
// A child pool always reads its input until it is closed (see Start), so
// these sends cannot block forever.
func (p *Pool) publish(result []byte, channels []chan []byte) {
	for i, ch := range channels {
		msg := result
		if i < len(channels)-1 {
			msg = bytes.Clone(result)
		}

		ch <- msg
	}
}
