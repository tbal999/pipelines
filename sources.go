package pipelines

import "context"

// FromSlice returns a channel that receives values in order and is then
// closed: an input for Run when the values are already in memory.
func FromSlice[T any](values []T) <-chan T {
	ch := make(chan T)

	go func() {
		defer close(ch)

		for _, v := range values {
			ch <- v
		}
	}()

	return ch
}

// Sink returns a factory for a stateless worker that consumes values with fn
// and publishes nothing: the end of a pipeline, such as a database write.
// An error from fn fails the value, so Retry and DeadLetter apply to it.
func Sink[T any](fn func(ctx context.Context, in T) error) Factory[T, struct{}] {
	return Func(func(ctx context.Context, in T) (struct{}, bool, error) {
		return struct{}{}, false, fn(ctx, in)
	})
}
