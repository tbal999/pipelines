// Package pipelines runs []byte messages through a tree of concurrent worker
// pools.
//
// A Pool runs a number of goroutines, each with its own clone of a Worker, so
// a worker's state is never shared and needs no locking. A PoolTree connects
// pools: each pool sends its results to every child, and each child gets its
// own copy of the message.
//
// # Running
//
// PoolTree.Run reads from an input channel until it is closed, then returns a
// Report with each pool's Stats for the run and an error if a pool could not
// do its job. The source owns shutdown: close the input channel to finish.
// Cancelling the pools' context makes them drop the messages they have not
// started, but they still read the input until it is closed, so a producer is
// never left blocked.
//
// # Failures
//
// Every message a pool receives ends up succeeded, failed or dropped:
//
//   - A worker that panics is recovered and replaced; its message fails with
//     ErrPanic.
//   - Retry retries a failed Action with a Backoff; Permanent errors are not
//     retried.
//   - DeadLetter receives every failed or dropped message as it was received,
//     with the reason, so nothing leaves the pipeline silently.
//   - OnResult reports each processed message's outcome and duration, for
//     metrics and tracing.
//
// A Worker that also implements ContextWorker gets the pool's context with
// each message, so long-running I/O can stop when the pipeline is cancelled.
package pipelines
