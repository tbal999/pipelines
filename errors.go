package pipelines

import (
	"errors"
	"fmt"
)

// ErrPkg generic package error.
var ErrPkg = errors.New("workerpool")

// ErrInit error: a worker failed to clone or initialise.
var ErrInit = fmt.Errorf("%w: worker init error", ErrPkg)

// ErrClose error: a worker failed to close.
var ErrClose = fmt.Errorf("%w: worker close error", ErrPkg)

// ErrAction error: a worker failed to process a message.
var ErrAction = fmt.Errorf("%w: worker action error", ErrPkg)

// ErrPanic error: a worker panicked. It is wrapped alongside ErrInit,
// ErrAction or ErrClose, depending on where the panic happened.
var ErrPanic = fmt.Errorf("%w: worker panic", ErrPkg)

// ErrCancelled error: a message was dropped because the context was cancelled.
var ErrCancelled = fmt.Errorf("%w: cancelled", ErrPkg)
