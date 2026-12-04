package pipelines

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

// Pool runs a number of cloned workers over one input channel.
type Pool struct {
	// mu guards Channels.
	mu *sync.Mutex
	// runMu serialises runs of the same pool: a pool runs once at a time.
	runMu   *sync.Mutex
	options *internalOptions
	stats   *counters
	ctx     context.Context

	// Channels are the pool's output channels, one per child in the PoolTree.
	//
	// Deprecated: Channels is managed by PoolTree; use GetOutputChannels to
	// read it and do not modify it.
	Channels []chan []byte
}

// GetOutputChannels returns the pool's egress channels, one per child in the PoolTree.
func (p *Pool) GetOutputChannels() []chan []byte {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.Channels
}

// NewPool builds a Pool. WithWorker is required; WorkerCount defaults to 1
// and ErrorHandler defaults to discarding errors. The context controls every
// run of the pool: once it is cancelled, the pool drops what is left.
func NewPool(ctx context.Context, opts ...PoolOption) (*Pool, error) {
	if ctx == nil {
		return nil, errors.New("must contain a context")
	}

	p := Pool{
		mu:    &sync.Mutex{},
		runMu: &sync.Mutex{},
		stats: &counters{},
		ctx:   ctx,
		options: &internalOptions{
			workers:      1,
			errorHandler: func(error) {},
		},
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

// Stats returns the pool's counts across every run so far.
func (p *Pool) Stats() Stats {
	return p.stats.snapshot(p.options.name)
}

// TotalSuccess counts messages processed successfully, across every run.
func (p *Pool) TotalSuccess() uint64 {
	return p.stats.succeeded.Load()
}

// TotalFail counts messages whose Action failed, across every run.
func (p *Pool) TotalFail() uint64 {
	return p.stats.failed.Load()
}

// Total counts every message the pool received, across every run:
// succeeded, failed and dropped.
func (p *Pool) Total() uint64 {
	return p.stats.received.Load()
}

func (p *Pool) Name() string {
	return p.options.name
}

func (p *Pool) BufferSize() int {
	return p.options.buffer
}

// Lock locks the pool's channel mutex.
//
// Deprecated: internal to PoolTree; it will be removed.
func (p *Pool) Lock() {
	p.mu.Lock()
}

// Unlock unlocks the pool's channel mutex.
//
// Deprecated: internal to PoolTree; it will be removed.
func (p *Pool) Unlock() {
	p.mu.Unlock()
}

// Start runs the pool and discards the outcome. See Run.
func (p *Pool) Start(inputChan <-chan []byte) {
	_, _ = p.Run(inputChan)
}

// Run runs the pool's workers over inputChan until it is closed, then closes
// the pool's output channels. It returns the pool's stats for this run.
//
// Run always reads inputChan until it is closed, so a producer feeding the
// pool is never left blocked: messages that can't be processed are dropped
// and passed to the DeadLetter handler. The error is non-nil if no worker was
// running to process messages (ErrInit) or messages were dropped because the
// context was cancelled (ErrCancelled). A message whose Action fails is
// counted in the stats, not returned as an error.
func (p *Pool) Run(inputChan <-chan []byte) (Stats, error) {
	return p.run(inputChan, p.GetOutputChannels())
}

// runState is what the workers of one run share.
type runState struct {
	initialised atomic.Int32
	cancelled   atomic.Uint64

	mu       sync.Mutex
	initErrs []error
}

func (rs *runState) addInitErr(err error) {
	rs.mu.Lock()
	defer rs.mu.Unlock()

	rs.initErrs = append(rs.initErrs, err)
}

func (p *Pool) run(inputChan <-chan []byte, channels []chan []byte) (Stats, error) {
	p.runMu.Lock()
	defer p.runMu.Unlock()

	before := p.Stats()
	rs := &runState{}

	wg := &sync.WaitGroup{}

	for i := 0; i < p.options.workers; i++ {
		wg.Add(1)

		go func() {
			defer wg.Done()
			p.startWorker(inputChan, channels, rs)
		}()
	}

	wg.Wait()

	for index := range channels {
		close(channels[index])
	}

	p.forget(channels)

	// Healthy workers only return once inputChan is closed, so anything
	// left means every worker failed to start or could not be replaced.
	noWorkers := fmt.Errorf("%w: pool %q has no running workers: %w", ErrInit, p.options.name, errors.Join(rs.initErrs...))

	var errs []error
	drained := 0

	for msg := range inputChan {
		p.stats.received.Add(1)
		p.drop(msg, noWorkers)
		drained++
	}

	if rs.initialised.Load() == 0 || drained > 0 {
		errs = append(errs, noWorkers)
	}

	if n := rs.cancelled.Load(); n > 0 {
		errs = append(errs, fmt.Errorf("%w: pool %q dropped %d messages: %w", ErrCancelled, p.options.name, n, context.Cause(p.ctx)))
	}

	return p.Stats().sub(before), errors.Join(errs...)
}

func (p *Pool) startWorker(inputChan <-chan []byte, channels []chan []byte, rs *runState) {
	worker, err := p.newWorker()
	if err != nil {
		rs.addInitErr(err)
		p.options.errorHandler(err)
		return
	}

	rs.initialised.Add(1)

	defer func() {
		if worker != nil {
			p.closeWorker(worker)
		}
	}()

	done := p.ctx.Done()

	for msg := range inputChan {
		p.stats.received.Add(1)

		if cancelled(done) {
			cancelErr := fmt.Errorf("%w: pool %q: %w", ErrCancelled, p.options.name, context.Cause(p.ctx))

			p.drop(msg, cancelErr)
			rs.cancelled.Add(1)

			for msg := range inputChan {
				p.stats.received.Add(1)
				p.drop(msg, cancelErr)
				rs.cancelled.Add(1)
			}

			return
		}

		if panicked := p.process(worker, msg, channels); !panicked {
			continue
		}

		// A worker that panicked may be in any state: replace it.
		p.closeWorker(worker)

		worker, err = p.newWorker()
		if err != nil {
			rs.addInitErr(err)
			p.options.errorHandler(err)
			return
		}
	}
}

// forget clears the pool's output channels if they are the ones a run just
// closed, so a later run without a PoolTree can't send on a closed channel.
func (p *Pool) forget(closed []chan []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if len(closed) > 0 && len(p.Channels) > 0 && p.Channels[0] == closed[0] {
		p.Channels = nil
	}
}

// cancelled reports whether done is closed. It is cheaper than ctx.Err,
// which takes a lock, and it runs once per message.
func cancelled(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// newWorker clones and initialises a worker, turning a panic into an error.
func (p *Pool) newWorker() (Worker, error) {
	var worker Worker

	_, err := p.safely(func() error {
		worker = p.options.worker.Clone()
		if worker == nil {
			return errors.New("Clone returned nil")
		}

		return worker.Initialise(p.options.configBytes)
	})
	if err != nil {
		return nil, fmt.Errorf("%w: worker name: %s -> %w", ErrInit, p.options.name, err)
	}

	return worker, nil
}

func (p *Pool) closeWorker(worker Worker) {
	if _, err := p.safely(worker.Close); err != nil {
		p.options.errorHandler(fmt.Errorf("%w: worker name: %s -> %w", ErrClose, p.options.name, err))
	}
}

// safely runs fn, turning a panic into an error that wraps ErrPanic.
func (p *Pool) safely(fn func() error) (panicked bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			p.stats.panics.Add(1)
			err = fmt.Errorf("%w: %v\n%s", ErrPanic, r, debug.Stack())
			panicked = true
		}
	}()

	return false, fn()
}

// process runs one message through the worker, with retries, and publishes
// or dead-letters the outcome. It reports whether the worker panicked.
func (p *Pool) process(worker Worker, msg []byte, channels []chan []byte) (panicked bool) {
	var start time.Time
	if p.options.onResult != nil {
		start = time.Now()
	}

	// The worker may modify its input, so keep the original whenever it is
	// needed again: for a retry, or for the dead-letter handler.
	keepOriginal := p.options.retries > 0 || p.options.deadLetter != nil

	var (
		result   []byte
		send     bool
		err      error
		attempts int
	)

	for {
		attempts++

		input := msg
		if keepOriginal {
			input = bytes.Clone(msg)
		}

		panicked, err = p.safely(func() error {
			var actionErr error
			result, send, actionErr = p.action(worker, input)
			return actionErr
		})

		if err == nil || panicked || IsPermanent(err) || attempts > p.options.retries || !p.wait(attempts) {
			break
		}

		p.stats.retries.Add(1)
	}

	if err != nil {
		err = fmt.Errorf("%w: worker name: %s -> %w", ErrAction, p.options.name, err)
		p.stats.failed.Add(1)
		p.options.errorHandler(err)

		if p.options.deadLetter != nil {
			p.options.deadLetter(msg, err)
		}
	} else {
		if !p.options.end && send {
			p.publish(result, channels)
		}
		p.stats.succeeded.Add(1)
	}

	if p.options.onResult != nil {
		p.options.onResult(Result{Pool: p.options.name, Duration: time.Since(start), Attempts: attempts, Err: err})
	}

	return panicked
}

func (p *Pool) action(worker Worker, input []byte) ([]byte, bool, error) {
	if contextWorker, ok := worker.(ContextWorker); ok {
		return contextWorker.ActionContext(p.ctx, input)
	}

	return worker.Action(input)
}

// wait sleeps for the backoff before the given retry. It returns false if the
// context was cancelled first, in which case the message is not retried.
func (p *Pool) wait(retry int) bool {
	if p.ctx.Err() != nil {
		return false
	}

	if p.options.backoff == nil {
		return true
	}

	delay := p.options.backoff(retry)
	if delay <= 0 {
		return true
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-timer.C:
		return true
	case <-p.ctx.Done():
		return false
	}
}

func (p *Pool) drop(msg []byte, err error) {
	p.stats.dropped.Add(1)

	if p.options.deadLetter != nil {
		p.options.deadLetter(msg, err)
	}
}

// publish sends result to every child. Each child except the last gets its
// own copy, so a worker that modifies its input cannot affect a sibling branch.
// A child pool always reads its input until it is closed (see Run), so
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
