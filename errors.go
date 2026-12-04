package pipelines

import "errors"

// ErrInit wraps a failure to create a worker: the factory returned an error
// or panicked.
var ErrInit = errors.New("pipelines: worker init error")

// ErrClose wraps a failure to close a worker.
var ErrClose = errors.New("pipelines: worker close error")

// ErrAction wraps a message whose Action failed on its last attempt.
var ErrAction = errors.New("pipelines: worker action error")

// ErrPanic wraps a recovered panic. It appears alongside ErrInit, ErrAction
// or ErrClose, depending on where the worker panicked, or on its own for a
// panic in a DeadLetter or OnResult handler.
var ErrPanic = errors.New("pipelines: panic")

// ErrCancelled wraps messages dropped because the run's context was cancelled.
var ErrCancelled = errors.New("pipelines: cancelled")
