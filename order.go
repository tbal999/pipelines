package pipelines

import "sync"

// resequencer makes an Ordered stage publish in input order. Workers number
// values as they receive them, finish them in any order, and hand each result
// back with done; the resequencer publishes results in number order.
//
// A worker may only run window values ahead of the oldest unfinished one, so
// one slow value can't make the stage buffer without limit.
type resequencer[T any] struct {
	// recvMu makes receiving and numbering one step.
	recvMu sync.Mutex
	nextIn uint64 // guarded by recvMu

	mu      sync.Mutex
	cond    *sync.Cond
	next    uint64 // next number to publish
	window  uint64
	pending map[uint64]slot[T]
	publish func(T)
}

type slot[T any] struct {
	value   T
	publish bool
}

func newResequencer[T any](window int, publish func(T)) *resequencer[T] {
	r := &resequencer[T]{window: uint64(window), pending: map[uint64]slot[T]{}, publish: publish}
	r.cond = sync.NewCond(&r.mu)

	return r
}

// receiveOrdered receives the next value from input and numbers it. Every
// value it returns must be handed back to done, or the stage stops.
func receiveOrdered[In, Out any](r *resequencer[Out], input <-chan In) (In, uint64, bool) {
	r.recvMu.Lock()
	defer r.recvMu.Unlock()

	n := r.nextIn

	r.mu.Lock()
	for n-r.next >= r.window {
		r.cond.Wait()
	}
	r.mu.Unlock()

	in, ok := <-input
	if ok {
		r.nextIn++
	}

	return in, n, ok
}

// done hands back the result for value n. publish is false for a value that
// failed, was dropped or was filtered out: it only holds its place.
func (r *resequencer[T]) done(n uint64, value T, publish bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.pending[n] = slot[T]{value: value, publish: publish}

	for {
		s, ok := r.pending[r.next]
		if !ok {
			break
		}

		delete(r.pending, r.next)

		if s.publish {
			r.publish(s.value)
		}

		r.next++
	}

	r.cond.Broadcast()
}
