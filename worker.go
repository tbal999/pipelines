package pipelines

import "context"

// Worker turns values of type In into values of type Out.
//
// A stage creates one worker per goroutine with its factory, so a worker's
// state is never shared and needs no locking. If a worker also implements
// io.Closer, Close is called when the worker retires.
type Worker[In, Out any] interface {
	// Action processes one value. It returns the result, whether to publish
	// the result to the stage's children, and an error if processing failed.
	//
	// The context is the run's context: an Action doing I/O should stop when
	// it is cancelled. Action owns its input. The returned value is passed to
	// the children as it is, so Action must not use it after returning.
	Action(ctx context.Context, in In) (out Out, publish bool, err error)
}

// Factory creates a worker. A stage calls it once for each of its goroutines,
// and again to replace a worker that panicked.
type Factory[In, Out any] func() (Worker[In, Out], error)

// Func returns a factory for a stateless worker that calls fn.
func Func[In, Out any](fn func(ctx context.Context, in In) (out Out, publish bool, err error)) Factory[In, Out] {
	worker := funcWorker[In, Out](fn)

	return func() (Worker[In, Out], error) { return worker, nil }
}

// Map returns a factory for a stateless worker that calls fn and publishes
// every result.
func Map[In, Out any](fn func(ctx context.Context, in In) (Out, error)) Factory[In, Out] {
	return Func(func(ctx context.Context, in In) (Out, bool, error) {
		out, err := fn(ctx, in)
		return out, err == nil, err
	})
}

type funcWorker[In, Out any] func(ctx context.Context, in In) (Out, bool, error)

func (f funcWorker[In, Out]) Action(ctx context.Context, in In) (Out, bool, error) {
	return f(ctx, in)
}
