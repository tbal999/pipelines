package pipelines

import "context"

//go:generate mockgen --build_flags=--mod=mod -destination=./mocks/worker.go -package=mocks github.com/tbal999/pipelines Worker

// Worker processes messages in a Pool. The pool calls Clone once per
// goroutine and Initialise on each clone, so a clone's state is never shared
// and needs no locking.
type Worker interface {
	// Action processes one message. It returns the result, whether to
	// publish it to the pool's children, and an error if processing failed.
	Action(input []byte) ([]byte, bool, error)
	// Initialise prepares a clone, from the pool's WorkerConfigBytes.
	Initialise(configBytes []byte) error
	// Close releases what Initialise acquired.
	Close() error
	// Clone returns a fresh copy of the worker.
	Clone() Worker
}

// ContextWorker is a Worker whose Action can observe cancellation. When the
// pool's worker implements it, the pool calls ActionContext with the pool's
// context instead of Action, so long-running I/O can stop early.
type ContextWorker interface {
	Worker
	ActionContext(ctx context.Context, input []byte) ([]byte, bool, error)
}
