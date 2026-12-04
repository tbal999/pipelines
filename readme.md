# pipelines

Typed, concurrent pipelines for Go: stages connected into a graph, each with its own workers, retries and failure handling. No dependencies.

```
go get github.com/tbal999/pipelines
```

## Example

```go
decode, err := pipelines.NewStage("decode",
	pipelines.Map(func(ctx context.Context, raw []byte) (Order, error) {
		var o Order
		if err := json.Unmarshal(raw, &o); err != nil {
			return o, pipelines.Permanent(err) // retrying won't fix bad JSON
		}
		return o, nil
	}),
	pipelines.Workers(4),
	pipelines.DeadLetter(func(raw []byte, err error) { dlq.Send(raw, err) }),
)

enrich, err := pipelines.NewStage("enrich", newEnricher, // func() (pipelines.Worker[Order, Order], error)
	pipelines.Workers(8),
	pipelines.Retry(3, pipelines.ExponentialBackoff(50*time.Millisecond, 5*time.Second)),
)

pipelines.Connect(decode, enrich) // compiles only if decode's output is enrich's input
pipelines.Connect(enrich, archive)
pipelines.Connect(enrich, notify) // fan-out

report, err := decode.Run(ctx, input) // returns once input is closed and every stage has finished
```

[`example_test.go`](example_test.go) has runnable versions, including fan-in and graceful shutdown, and [`examples/dedupe`](examples/dedupe) is a small command built on the package.

## Concepts

- **`Worker[In, Out]`**: your logic, `Action(ctx, in) (out, publish, err)`. Return `publish == false` to filter a value out. If the worker implements `io.Closer`, it is closed when it retires.
- **`Factory[In, Out]`**: creates a worker. A stage calls it once per goroutine, so a worker's state is never shared and needs no locks. `Map` and `Func` turn a plain function into a factory.
- **`Stage[In, Out]`**: runs N workers over its input and publishes results to its children.
- **`Connect(from, to)`**: wires a child. Stages form a graph: a stage can have several children (fan-out) and several parents (fan-in); a child with several parents finishes once all of them have. `Connect` panics on wiring mistakes: a cycle, a self-connection or a duplicate edge.
- **`Run(ctx, input)`**: called on the root, runs every stage below it.

## Options

| Option | Default | |
|---|---|---|
| `Workers(n)` | 1 | Goroutines in the stage. |
| `Buffer(n)` | 0 | Capacity of the stage's input queue. |
| `Retry(n, backoff)` | 0 | Retry a failed `Action` up to n times. |
| `ErrorHandler(f)` | discard | Worker start, close and action errors. |
| `DeadLetter(f)` | none | Every failed or dropped value, with the reason. `f` takes the stage's input type. |
| `OnResult(f)` | none | Each processed value's outcome, attempts and duration. |
| `CopyWith(f)` | none | Copy a result for each extra child on fan-out. `f` takes the stage's output type. |

`DeadLetter` and `CopyWith` are checked against the stage's types when the stage is built: a mismatch is an error from `NewStage`.

## Guarantees

**Every value is accounted for.** Each value a stage receives is counted as succeeded, failed or dropped, and with a `DeadLetter` handler, every value that isn't a success reaches it:

| Reason | Error wraps |
|---|---|
| `Action` failed on its last attempt | `ErrAction` |
| `Action` panicked | `ErrAction` and `ErrPanic` |
| Run cancelled before the value was processed | `ErrCancelled` and the context's cause |
| No worker running (the factory failed or panicked) | `ErrInit` |

**A panic doesn't take the process down.** Panics in factories, `Action`, `Close` and your handlers are recovered. A worker that panicked in `Action` is closed and replaced with a fresh one from the factory, because its state can't be trusted.

**A producer is never left blocked.** A stage reads its input until it is closed, even if all its workers failed to start, so one broken stage can't deadlock the graph.

**Retries are safe to use.** Errors wrapped with `pipelines.Permanent(err)` and panics are not retried, and cancelling the run interrupts a backoff wait.

## Sharing values

A result published to several children is **shared** unless the stage has `CopyWith`, so children must not modify a shared value. `[]byte` is the exception: it is copied automatically for each extra child, and for each attempt when `Retry` or `DeadLetter` is set, so a worker may modify a `[]byte` it receives.

Values are processed concurrently and can arrive out of order.

## Shutdown

The source owns shutdown: **close the input channel** and the graph drains and returns. For a graceful stop, stop reading the source and close the input on SIGTERM, then cancel the context only if draining takes too long. Cancelled values go to `DeadLetter` with `ErrCancelled`. Pass the context to your I/O inside `Action`, so in-flight work stops on cancellation too. See the `GracefulShutdown` example.

## Results and errors

`Run` returns a `Report` with each stage's `Stats` for that run (`Received`, `Succeeded`, `Failed`, `Dropped`, `Retries`, `Panics`), in depth-first order from the root. Its error is non-nil when the graph can't run (called on a stage that has a parent, or two stages share a name) or when a stage couldn't do its job: no worker could start (`ErrInit`), or values were dropped by cancellation (`ErrCancelled`). A single value failing is not a run error; it shows up in the stats and the dead letters. Use `errors.Is` to tell the cases apart.

For live metrics, use `OnResult`; `Stage.Stats()` gives running totals across runs.

## Performance

About 1.1 µs per value through a three-stage graph with two workers per stage (`go test -bench .`), roughly 900,000 values a second on a 12-thread desktop. The package allocates nothing per value, except a copy of a `[]byte` input when `Retry` or `DeadLetter` is set and one copy per extra child on fan-out.

## Stability

v1 follows semantic versioning: no breaking API changes before v2. See the [changelog](CHANGELOG.md) for what changed from v0.
