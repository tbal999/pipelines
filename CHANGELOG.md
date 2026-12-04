# Changelog

## v1.1.0

### Added

- **Batching:** `NewBatch[T](name, size, maxWait)` builds a `Stage[T, []T]` that publishes a batch when it is full, when `maxWait` has passed since its first value, or when the input closes. If the run is cancelled, pending values go to `DeadLetter`.
- **`FromSlice`** turns a slice into an input channel, and **`Sink`** turns a function into a final stage.
- **`RateLimit(perSecond, burst)`** caps the actions a stage starts per second across all its workers; retries count.
- **`Ordered()`** publishes a stage's results in input order while its workers run concurrently, within a bounded window.
- **`OnResult` can be given more than once:** every hook is called, and a panic in one doesn't stop the others.
- **Metrics modules:** `github.com/tbal999/pipelines/pipelinesprom` (Prometheus) and `github.com/tbal999/pipelines/pipelinesotel` (OpenTelemetry) export per-stage counters and a duration histogram. They are separate modules, so the core keeps no dependencies.
- **Hardening:** a fuzz test over random graphs, a soak test, and a goroutine-leak check on the test suite, all run in CI.

## v1.0.0

A redesign around typed stages. The guarantees from v0.1.0 (panic recovery, retries, dead letters, per-run reports, no blocked producers) carry over; the API is new.

### Added

- **Typed stages.** `Stage[In, Out]` replaces `Pool`, and `Connect(from, to)` replaces the `PoolTree` literal. Connecting stages whose types don't line up is a compile error.
- **Fan-in.** A stage can have several parents and finishes once all of them have. Graphs replace trees.
- **`Map` and `Func`** turn a plain function into a worker factory.
- **`CopyWith`** sets how a result is copied for each extra child on fan-out. `[]byte` results are still copied automatically.
- **Protected handlers.** A panic in `ErrorHandler`, `DeadLetter` or `OnResult` is recovered and counted in `Stats.Panics`.
- **Graph checks.** `Connect` panics on cycles, self-connections and duplicate edges. `Run` returns an error when called on a stage that has a parent, when a parent is outside the run, or when two stages share a name.
- Examples: fan-in, graceful shutdown, and an `examples/dedupe` command.

### Changed

- **Workers.** `Worker` has one method, `Action(ctx, in) (out, publish, err)`. A `Factory` creates each worker, replacing `Clone` + `Initialise(configBytes)`. Close is optional, through `io.Closer`.
- **Context.** `Run(ctx, input)` takes the context per run, and `Action` receives it. `NewPool(ctx, ...)` stored it, and `ContextWorker` is gone.
- **Names.** `NewStage(name, factory, opts...)` takes the name directly; it is required and must be unique within a run.
- **Options.** `WorkerCount` is now `Workers`, and `BufferSize` is now `Buffer`. `Buffer` sizes the stage's own input queue rather than its parent's output.
- **Reports.** `Report.Pools` is now `Report.Stages`, `Report.Pool(name)` is now `Report.Stage(name)`, and `Stats.Name` / `Result.Pool` are now `Stats.Stage` / `Result.Stage`.
- **Errors** start with "pipelines:" instead of "workerpool:".
- **Shared values.** Values other than `[]byte` are shared between children on fan-out unless the stage has `CopyWith`.

### Removed

- `Pool`, `PoolTree`, `NewPool`, `PoolOption`, `WorkerConfigBytes` and `ContextWorker`.
- `Final()`: a stage with no children discards its results, and `Func` can filter.
- `Pool.Lock`, `Pool.Unlock`, `Pool.Channels`, `GetOutputChannels`, `BufferSize()`, `TotalSuccess`, `TotalFail` and `Total`. Use `Stats()`.
- `ErrPkg`.
- The `go.uber.org/mock` and `gopkg.in/yaml.v2` dependencies. The module has none.

### Migrating from v0.1.0

```go
// v0.1.0
pool, err := pipelines.NewPool(ctx,
	pipelines.Name("decode"),
	pipelines.WorkerCount(4),
	pipelines.WithWorker(&Decoder{}),           // Clone + Initialise(config) + Action + Close
	pipelines.WorkerConfigBytes(cfg),
)
tree := pipelines.PoolTree{WorkerPool: pool, PublishTo: []pipelines.PoolTree{{WorkerPool: next}}}
report, err := tree.Run(input)

// v1.0.0
decode, err := pipelines.NewStage("decode",
	func() (pipelines.Worker[[]byte, []byte], error) { return NewDecoder(cfg) }, // Action(ctx, in) + optional Close
	pipelines.Workers(4),
)
pipelines.Connect(decode, next)
report, err := decode.Run(ctx, input)
```

A v0 byte worker becomes a `Worker[[]byte, []byte]`. Move what `Initialise` did into the factory, and add a `ctx` parameter to `Action`.

## v0.1.0

First tagged release: worker pools over `[]byte` in a tree, with panic recovery, retries, dead letters and per-run reports.
