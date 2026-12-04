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
| `RateLimit(perSecond, burst)` | none | Cap actions started per second across all workers; retries count. |
| `Ordered()` | off | Publish results in input order, while workers still run concurrently. |

`DeadLetter` and `CopyWith` are checked against the stage's types when the stage is built: a mismatch is an error from `NewStage`. `OnResult` can be given more than once; every hook is called.

## Batching, sources and sinks

```go
batches, err := pipelines.NewBatch[Order]("batch", 500, time.Second) // Stage[Order, []Order]
insert, err := pipelines.NewStage("insert", pipelines.Sink(func(ctx context.Context, orders []Order) error {
	return db.InsertOrders(ctx, orders)
}), pipelines.Retry(3, backoff))

pipelines.Connect(enrich, batches)
pipelines.Connect(batches, insert)
```

A batch is published when it reaches the size, when `maxWait` has passed since its first value, or when the input closes, so nothing waits forever in a half-full batch. If the run is cancelled, values in unpublished batches go to `DeadLetter`. `FromSlice(values)` turns a slice into an input channel, and `Sink(fn)` turns a function into a final stage.

## Flow control

- **`RateLimit(perSecond, burst)`** caps the actions a stage starts, shared across its workers: for an external API with a quota. Retries take a token too.
- **`Ordered()`** publishes results in the order the stage received its input, even with `Workers(16)`. Failed and filtered values are skipped in place. A slow value holds back the results after it, within a bounded window, rather than letting them pile up.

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

## Observability

Two separate modules export metrics, so the core keeps no dependencies:

```go
import "github.com/tbal999/pipelines/pipelinesprom"

metrics := pipelinesprom.New(pipelinesprom.Namespace("myapp"))
decode, _ := pipelines.NewStage("decode", factory, metrics.Observe()) // latency histogram
_ = metrics.Watch(decode, enrich)                                     // counters from Stats
prometheus.MustRegister(metrics)
```

```go
import "github.com/tbal999/pipelines/pipelinesotel"

metrics, err := pipelinesotel.New(otel.Meter("myapp"))
decode, _ := pipelines.NewStage("decode", factory, metrics.Observe())
_ = metrics.Watch(decode, enrich)
defer metrics.Close()
```

Both export, per stage, received, succeeded, failed, dropped, retry and panic counters, and a duration histogram split by outcome.

## Performance

About 1.1 µs per value through a three-stage graph with two workers per stage (`go test -bench .`), roughly 900,000 values a second on a 12-thread desktop. The package allocates nothing per value, except a copy of a `[]byte` input when `Retry` or `DeadLetter` is set and one copy per extra child on fan-out.

## How it's tested

Beyond unit tests for every option and failure path:

- **A fuzz test** (`FuzzGraph`) builds random graphs (fan-out, fan-in, ordered stages, retries, failures, panics and filters at random points), runs values through, and checks every stage against a model of how many values it should see. CI fuzzes it on every change.
- **A soak test** (`PIPELINES_SOAK=2m go test -run TestSoak`) runs a graph using every feature hundreds of times, cancelling some runs part-way, and checks after each that every value is accounted for and that goroutines and memory return to where they started.
- **A leak check** fails the suite if any goroutine is still inside the package after the tests finish.

## Stability

v1 follows semantic versioning: no breaking API changes before v2. See the [changelog](CHANGELOG.md) for what changed from v0.
