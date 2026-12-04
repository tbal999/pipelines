package pipelines

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

var nextStageID atomic.Uint64

// Stage runs a number of workers that turn values of type In into values of
// type Out, and publishes the results to its children. Connect stages into a
// graph and call Run on its root.
//
// A stage runs one run at a time: a run that needs a stage another run is
// using waits for it to finish.
type Stage[In, Out any] struct {
	stageID  uint64
	name     string
	factory  Factory[In, Out]
	settings settings
	stats    counters
	runMu    sync.Mutex

	// loop replaces the worker loop for stages that aren't built from
	// workers, such as batch stages.
	loop func(ctx context.Context, input <-chan In, outputs []chan<- Out, rs *runState)

	deadLetterFn func(In, error)
	copyIn       func(In) In   // nil unless In is []byte
	copyOut      func(Out) Out // nil means children share results

	// The graph, guarded by graphMu.
	parents  []node
	children []inbox[Out]

	// Per run, set by prepare with runMu held.
	input   chan In
	pending atomic.Int32
	outputs []inbox[Out]
}

// NewStage builds a stage named name, whose workers factory creates. Names
// identify stages in errors, stats and results, and must be unique within a
// run. Workers defaults to 1 and ErrorHandler to discarding errors.
func NewStage[In, Out any](name string, factory Factory[In, Out], opts ...Option) (*Stage[In, Out], error) {
	if name == "" {
		return nil, errors.New("pipelines: NewStage needs a name")
	}

	if factory == nil {
		return nil, fmt.Errorf("pipelines: stage %q needs a factory", name)
	}

	s := &Stage[In, Out]{
		stageID: nextStageID.Add(1),
		name:    name,
		factory: factory,
		settings: settings{
			workers:      1,
			errorHandler: func(error) {},
		},
	}

	for _, opt := range opts {
		if err := opt(&s.settings); err != nil {
			return nil, fmt.Errorf("pipelines: stage %q: %w", name, err)
		}
	}

	if s.settings.deadLetter != nil {
		fn, ok := s.settings.deadLetter.(func(In, error))
		if !ok {
			return nil, fmt.Errorf("pipelines: stage %q: DeadLetter handler is %T, but the stage's input is %v", name, s.settings.deadLetter, reflect.TypeFor[In]())
		}

		s.deadLetterFn = fn
	}

	if s.settings.copier != nil {
		fn, ok := s.settings.copier.(func(Out) Out)
		if !ok {
			return nil, fmt.Errorf("pipelines: stage %q: CopyWith function is %T, but the stage's output is %v", name, s.settings.copier, reflect.TypeFor[Out]())
		}

		s.copyOut = fn
	}

	if _, ok := any(*new(In)).([]byte); ok {
		s.copyIn = func(in In) In { return any(bytes.Clone(any(in).([]byte))).(In) }
	}

	if _, ok := any(*new(Out)).([]byte); ok && s.copyOut == nil {
		s.copyOut = func(out Out) Out { return any(bytes.Clone(any(out).([]byte))).(Out) }
	}

	return s, nil
}

// Name returns the stage's name.
func (s *Stage[In, Out]) Name() string {
	return s.name
}

// Stats returns the stage's counts across every run so far.
func (s *Stage[In, Out]) Stats() Stats {
	return s.stats.snapshot(s.name)
}

// Run runs the stage and every stage connected below it until input is
// closed and every stage has finished. It returns a report with each stage's
// stats for this run.
//
// The source owns shutdown: close input to finish. Cancelling ctx makes the
// stages drop the values they have not started, but they still read until
// their input is closed, so the source must close it too. A stage reads its
// input until it is closed even if its workers fail, so a producer is never
// left blocked.
//
// The error is non-nil if the graph can't run (Run was called on a stage with
// parents, or two stages share a name), or if a stage could not do its job:
// no worker was running (ErrInit), or values were dropped because ctx was
// cancelled (ErrCancelled). A value whose Action fails is counted in the
// stats and passed to DeadLetter, not returned as an error.
func (s *Stage[In, Out]) Run(ctx context.Context, input <-chan In) (Report, error) {
	return runGraph(ctx, s, func(ctx context.Context) (Stats, error) {
		return s.process(ctx, input)
	})
}

// node implementation. A Stage[B, C] is the inbox a Stage[A, B] publishes to.
var _ inbox[int] = (*Stage[int, string])(nil)

func (s *Stage[In, Out]) id() uint64        { return s.stageID }
func (s *Stage[In, Out]) stageName() string { return s.name }
func (s *Stage[In, Out]) parentNodes() []node {
	return s.parents
}

func (s *Stage[In, Out]) childNodes() []node {
	nodes := make([]node, len(s.children))
	for i, child := range s.children {
		nodes[i] = child
	}

	return nodes
}

func (s *Stage[In, Out]) lock()   { s.runMu.Lock() }
func (s *Stage[In, Out]) unlock() { s.runMu.Unlock() }

func (s *Stage[In, Out]) prepare(parents int, root bool) {
	s.outputs = slices.Clone(s.children)

	if root {
		s.input = nil
		return
	}

	s.input = make(chan In, s.settings.buffer)
	s.pending.Store(int32(parents))
}

func (s *Stage[In, Out]) execute(ctx context.Context) (Stats, error) {
	return s.process(ctx, s.input)
}

//nolint:unused // called through inbox; unused cannot follow generic interfaces
func (s *Stage[In, Out]) queue() chan<- In {
	return s.input
}

//nolint:unused // called through inbox; unused cannot follow generic interfaces
func (s *Stage[In, Out]) parentDone() {
	if s.pending.Add(-1) == 0 {
		close(s.input)
	}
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

// process runs the stage's workers over input, publishing to the children,
// then tells the children it has finished.
func (s *Stage[In, Out]) process(ctx context.Context, input <-chan In) (Stats, error) {
	before := s.Stats()
	rs := &runState{}

	// Children's queues exist once every stage is prepared, which is before
	// any stage starts.
	outputs := make([]chan<- Out, len(s.outputs))
	for i, child := range s.outputs {
		outputs[i] = child.queue()
	}

	var seq *resequencer[Out]
	if s.settings.ordered {
		seq = newResequencer(max(16, 4*s.settings.workers), func(out Out) { s.publish(out, outputs) })
	}

	wg := &sync.WaitGroup{}

	for i := 0; i < s.settings.workers; i++ {
		wg.Add(1)

		go func() {
			defer wg.Done()

			if s.loop != nil {
				s.loop(ctx, input, outputs, rs)
			} else {
				s.runWorker(ctx, input, outputs, rs, seq)
			}
		}()
	}

	wg.Wait()

	for _, child := range s.outputs {
		child.parentDone()
	}

	// Healthy workers only return once input is closed, so anything left
	// means every worker failed to start or could not be replaced.
	noWorkers := fmt.Errorf("%w: stage %q has no running workers: %w", ErrInit, s.name, errors.Join(rs.initErrs...))

	var errs []error
	drained := 0

	for in := range input {
		s.stats.received.Add(1)
		s.drop(in, noWorkers)
		drained++
	}

	if rs.initialised.Load() == 0 || drained > 0 {
		errs = append(errs, noWorkers)
	}

	if n := rs.cancelled.Load(); n > 0 {
		errs = append(errs, fmt.Errorf("%w: stage %q dropped %d values: %w", ErrCancelled, s.name, n, context.Cause(ctx)))
	}

	return s.Stats().sub(before), errors.Join(errs...)
}

// runWorker processes values until input is closed. In an Ordered stage, seq
// numbers the values and every one of them, whatever its fate, is handed
// back to seq.done so the values after it can be published.
func (s *Stage[In, Out]) runWorker(ctx context.Context, input <-chan In, outputs []chan<- Out, rs *runState, seq *resequencer[Out]) {
	worker, err := s.newWorker()
	if err != nil {
		rs.addInitErr(err)
		s.reportError(err)
		return
	}

	rs.initialised.Add(1)

	defer func() {
		if worker != nil {
			s.closeWorker(worker)
		}
	}()

	var zero Out

	done := ctx.Done()

	for {
		in, n, ok := receive(input, seq)
		if !ok {
			return
		}

		s.stats.received.Add(1)

		if cancelled(done) {
			cancelErr := fmt.Errorf("%w: stage %q: %w", ErrCancelled, s.name, context.Cause(ctx))

			for ok {
				s.drop(in, cancelErr)
				rs.cancelled.Add(1)

				if seq != nil {
					seq.done(n, zero, false)
				}

				if in, n, ok = receive(input, seq); ok {
					s.stats.received.Add(1)
				}
			}

			return
		}

		out, publish, panicked, dropped := s.handle(ctx, worker, in)

		if dropped {
			rs.cancelled.Add(1)
		}

		if seq != nil {
			seq.done(n, out, publish)
		} else if publish {
			s.publish(out, outputs)
		}

		if !panicked {
			continue
		}

		// A worker that panicked may be in any state: replace it.
		s.closeWorker(worker)

		worker, err = s.newWorker()
		if err != nil {
			rs.addInitErr(err)
			s.reportError(err)
			return
		}
	}
}

// receive takes the next value from input, numbered by seq in an Ordered stage.
func receive[In, Out any](input <-chan In, seq *resequencer[Out]) (In, uint64, bool) {
	if seq != nil {
		return receiveOrdered(seq, input)
	}

	in, ok := <-input
	return in, 0, ok
}

// cancelled reports whether done is closed. It is cheaper than ctx.Err,
// which takes a lock, and it runs once per value.
func cancelled(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// newWorker calls the factory, turning a panic into an error.
func (s *Stage[In, Out]) newWorker() (Worker[In, Out], error) {
	var worker Worker[In, Out]

	_, err := s.safely(func() error {
		var factoryErr error

		worker, factoryErr = s.factory()
		if factoryErr == nil && worker == nil {
			return errors.New("factory returned a nil worker")
		}

		return factoryErr
	})
	if err != nil {
		return nil, fmt.Errorf("%w: stage %q: %w", ErrInit, s.name, err)
	}

	return worker, nil
}

func (s *Stage[In, Out]) closeWorker(worker Worker[In, Out]) {
	closer, ok := worker.(io.Closer)
	if !ok {
		return
	}

	if _, err := s.safely(closer.Close); err != nil {
		s.reportError(fmt.Errorf("%w: stage %q: %w", ErrClose, s.name, err))
	}
}

// safely runs fn, turning a panic into an error that wraps ErrPanic.
func (s *Stage[In, Out]) safely(fn func() error) (panicked bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			s.stats.panics.Add(1)
			err = fmt.Errorf("%w: %v\n%s", ErrPanic, r, debug.Stack())
			panicked = true
		}
	}()

	return false, fn()
}

// handle runs one value through the worker, with retries, and counts and
// dead-letters the outcome. It returns the result and whether to publish it,
// whether the worker panicked, and whether the value was dropped because the
// run was cancelled while it waited for the rate limit.
func (s *Stage[In, Out]) handle(ctx context.Context, worker Worker[In, Out], in In) (out Out, publish, panicked, dropped bool) {
	var start time.Time
	if len(s.settings.onResult) > 0 {
		start = time.Now()
	}

	if limiter := s.settings.limiter; limiter != nil {
		if err := limiter.wait(ctx); err != nil {
			s.drop(in, fmt.Errorf("%w: stage %q: %w", ErrCancelled, s.name, err))
			return out, false, false, true
		}
	}

	// The worker owns its input and may modify it, so keep a []byte original
	// whenever it is needed again: for a retry, or for the dead-letter handler.
	keepOriginal := s.copyIn != nil && (s.settings.retries > 0 || s.deadLetterFn != nil)

	var (
		err      error
		attempts int
	)

	for {
		attempts++

		attempt := in
		if keepOriginal {
			attempt = s.copyIn(in)
		}

		panicked, err = s.safely(func() error {
			var actionErr error
			out, publish, actionErr = worker.Action(ctx, attempt)
			return actionErr
		})

		if err == nil || panicked || IsPermanent(err) || attempts > s.settings.retries || !s.wait(ctx, attempts) {
			break
		}

		s.stats.retries.Add(1)
	}

	if err != nil {
		err = fmt.Errorf("%w: stage %q: %w", ErrAction, s.name, err)
		publish = false
		s.stats.failed.Add(1)
		s.reportError(err)
		s.deadLetter(in, err)
	} else {
		s.stats.succeeded.Add(1)
	}

	if len(s.settings.onResult) > 0 {
		s.observe(Result{Stage: s.name, Duration: time.Since(start), Attempts: attempts, Err: err})
	}

	return out, publish, panicked, false
}

// wait sleeps for the backoff before the given retry, then for the rate
// limit. It returns false if the run was cancelled first, in which case the
// value is not retried.
func (s *Stage[In, Out]) wait(ctx context.Context, retry int) bool {
	if ctx.Err() != nil {
		return false
	}

	if s.settings.backoff != nil {
		if delay := s.settings.backoff(retry); delay > 0 {
			timer := time.NewTimer(delay)
			defer timer.Stop()

			select {
			case <-timer.C:
			case <-ctx.Done():
				return false
			}
		}
	}

	if limiter := s.settings.limiter; limiter != nil {
		return limiter.wait(ctx) == nil
	}

	return true
}

// publish sends out to every child. With a copy function, every child but
// the last gets its own copy. A child always reads its input until it is
// closed, so these sends cannot block forever.
func (s *Stage[In, Out]) publish(out Out, outputs []chan<- Out) {
	for i, output := range outputs {
		value := out
		if s.copyOut != nil && i < len(outputs)-1 {
			value = s.copyOut(out)
		}

		output <- value
	}
}

func (s *Stage[In, Out]) drop(in In, err error) {
	s.stats.dropped.Add(1)
	s.deadLetter(in, err)
}

// reportError calls the ErrorHandler. If the handler itself panics, the panic
// is counted in Stats.Panics: there is nowhere left to report it.
func (s *Stage[In, Out]) reportError(err error) {
	defer func() {
		if recover() != nil {
			s.stats.panics.Add(1)
		}
	}()

	s.settings.errorHandler(err)
}

func (s *Stage[In, Out]) deadLetter(in In, err error) {
	if s.deadLetterFn == nil {
		return
	}

	defer s.recoverHook("DeadLetter")
	s.deadLetterFn(in, err)
}

func (s *Stage[In, Out]) observe(result Result) {
	for _, hook := range s.settings.onResult {
		s.callHook(hook, result)
	}
}

func (s *Stage[In, Out]) callHook(hook func(Result), result Result) {
	defer s.recoverHook("OnResult")
	hook(result)
}

// recoverHook recovers a panic in a handler, counts it and reports it to the
// ErrorHandler. It must be deferred directly.
func (s *Stage[In, Out]) recoverHook(hook string) {
	if r := recover(); r != nil {
		s.stats.panics.Add(1)
		s.reportError(fmt.Errorf("%w: %s handler of stage %q: %v", ErrPanic, hook, s.name, r))
	}
}
