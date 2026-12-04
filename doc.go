// Package pipelines runs values through a graph of concurrent, typed stages.
//
// A Stage[In, Out] runs a number of workers that turn In values into Out
// values. Connect joins a stage to a child whose input type matches its
// output type, so a wiring mistake is a compile error. A stage can publish to
// several children (fan-out) and receive from several parents (fan-in).
//
//	decode, _ := pipelines.NewStage("decode", pipelines.Map(decodeOrder), pipelines.Workers(4))
//	enrich, _ := pipelines.NewStage("enrich", newEnricher)
//	pipelines.Connect(decode, enrich) // Stage[[]byte, Order] -> Stage[Order, Order]
//	report, err := decode.Run(ctx, input)
//
// # Workers
//
// A stage creates its workers with a Factory, one per goroutine, so a
// worker's state is never shared and needs no locking. Map and Func turn a
// plain function into a factory. A worker that implements io.Closer is
// closed when it retires.
//
// # Running
//
// Run reads the input channel until it is closed, then returns a Report with
// each stage's Stats for the run, and an error if a stage could not do its
// job. The source owns shutdown: close the input to finish. Cancelling the
// context makes the stages drop the values they have not started, but they
// still read until their input is closed, so a producer is never left
// blocked. The GracefulShutdown example shows a clean stop.
//
// Values are processed concurrently: with more than one worker, or more than
// one path through the graph, they can arrive in a different order than they
// were sent.
//
// # Batching, sources and sinks
//
// NewBatch builds a Stage[T, []T] that groups values into batches by size
// and by time, for databases and APIs that take many values at once.
// FromSlice turns a slice into an input channel, and Sink turns a function
// into a stage that ends a pipeline.
//
// # Flow control
//
// RateLimit caps how many actions a stage starts per second across all its
// workers. Ordered makes a stage publish results in the order it received
// its input, while its workers still run concurrently.
//
// # Failures
//
// Every value a stage receives ends up succeeded, failed or dropped:
//
//   - A worker that panics is recovered and replaced; its value fails with ErrPanic.
//   - Retry retries a failed Action with a Backoff; Permanent errors are not retried.
//   - DeadLetter receives every failed or dropped value, with the reason, so
//     nothing leaves the pipeline silently.
//   - OnResult reports each processed value's outcome and duration, for
//     metrics and tracing. The pipelinesprom and pipelinesotel modules use it
//     to export Prometheus and OpenTelemetry metrics.
//   - A panic in ErrorHandler, DeadLetter or OnResult is recovered and counted.
//
// # Sharing values
//
// A result published to several children is shared by them unless the stage
// has a copy function (CopyWith), so children must not modify a shared value.
// []byte values are copied automatically, on fan-out and, when Retry or
// DeadLetter is set, on input, so a worker may modify a []byte it receives.
package pipelines
