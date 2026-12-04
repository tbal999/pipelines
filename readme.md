# pipelines

Concurrent `[]byte` pipelines for Go: worker pools connected in a tree, where each pool's results feed the next.

```
go get github.com/tbal999/pipelines
```

Built for byte-oriented, config-driven stages (decode, map, dedupe, publish) where each stage needs its own concurrency and its own failure handling. Messages are `[]byte` so stages can be configured and combined freely; if your stages pass typed values, plain channels and `errgroup` will serve you better.

## Concepts

- **`Worker`**: your logic. `Action(input) → (output, publish?, error)`, plus `Initialise(config)`, `Close()` and `Clone()`. The pool clones the worker once per goroutine, so a worker's state is never shared and needs no locks.
- **`Pool`**: runs N clones of a worker over one input channel.
- **`PoolTree`**: connects pools. Each pool sends its results to every child, and each child gets its own copy.

## Example

```go
upper, err := pipelines.NewPool(ctx,
	pipelines.Name("upper"),
	pipelines.WorkerCount(4),
	pipelines.WithWorker(&Upper{}),
	pipelines.Retry(3, pipelines.ExponentialBackoff(10*time.Millisecond, time.Second)),
	pipelines.DeadLetter(func(msg []byte, err error) { dlq.Send(msg, err) }),
)
// ... build the other pools the same way

tree := pipelines.PoolTree{
	WorkerPool: upper,
	PublishTo: []pipelines.PoolTree{
		{WorkerPool: printer},
		{WorkerPool: archiver},
	},
}

report, err := tree.Run(input) // returns once input is closed and every pool has finished
```

[`example_test.go`](example_test.go) is a complete, runnable version, and [`tests/cmd`](tests/cmd) is a small service built on the package.

## Options

| Option | Default | |
|---|---|---|
| `WithWorker(w)` | required | The worker to clone. |
| `Name(s)` | `""` | Used in errors, stats and results. |
| `WorkerCount(n)` | 1 | Goroutines in the pool. |
| `BufferSize(n)` | 0 | Buffer of each channel to a child. |
| `WorkerConfigBytes(b)` | nil | Passed to each clone's `Initialise`. |
| `ErrorHandler(f)` | discard | Init, close and message errors. |
| `Retry(n, backoff)` | 0 | Retry a failed `Action` up to n times. |
| `DeadLetter(f)` | none | Every failed or dropped message, as received, with the reason. |
| `OnResult(f)` | none | Each processed message's outcome, attempts and duration. |
| `Final()` | off | Discard results even if the pool has children. |

## Guarantees

**Every message is accounted for.** Each message a pool receives is counted as succeeded, failed or dropped, and with a `DeadLetter` handler, every message that isn't a success reaches it as it was received:

| Reason | Error wraps |
|---|---|
| `Action` failed on its last attempt | `ErrAction` |
| `Action` panicked | `ErrAction` and `ErrPanic` |
| Context cancelled before processing | `ErrCancelled` and the context's cause |
| No worker running (all failed to initialise) | `ErrInit` |

**A panic doesn't take the process down.** Panics in `Clone`, `Initialise`, `Action` and `Close` are recovered. A worker that panicked in `Action` is closed and replaced with a fresh clone, because its state can't be trusted.

**A producer is never left blocked.** A pool reads its input until it is closed, even if all its workers failed to start, so a stuck stage can't deadlock the tree.

**Retries are safe to use.** Each attempt gets a fresh copy of the message, so workers may modify their input. Errors wrapped with `pipelines.Permanent(err)` and panics are not retried, and cancellation interrupts a backoff wait.

## Shutdown

The source owns shutdown: **close the input channel** and the tree drains and returns. Cancelling the context makes each pool drop the messages it hasn't started (to `DeadLetter`, with `ErrCancelled`), but pools still read their input until it is closed, so the source must close it too. A worker that implements `ContextWorker` gets the context with each message, so long-running I/O can stop early.

## Results and errors

`PoolTree.Run` returns a `Report` with each pool's `Stats` for that run (`Received`, `Succeeded`, `Failed`, `Dropped`, `Retries`, `Panics`), in tree order. Its error is non-nil when a pool couldn't do its job: no worker could start (`ErrInit`), or messages were dropped by cancellation (`ErrCancelled`). A single message failing is not a run error; it shows up in the stats and the dead letters. Use `errors.Is` to tell the cases apart.

For live metrics, `OnResult` reports each message's outcome and duration, and `Pool.Stats()` gives running totals across runs.

## Performance

Roughly 750,000 messages a second through a three-stage tree with two workers per stage (`go test -bench . ./tests`). The package adds no allocation per message, except one copy of each message in a pool with `Retry` or `DeadLetter` set (so the original survives the worker), and one per extra child when a pool fans out.

## Status

Pre-1.0: the API may still change. `Pool.Lock`, `Pool.Unlock` and the `Pool.Channels` field are deprecated and will be removed.
