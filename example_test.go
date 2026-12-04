package pipelines_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tbal999/pipelines"
)

type Order struct {
	ID    int     `json:"id"`
	Total float64 `json:"total"`
}

// A typed pipeline: decode JSON into orders, then print the large ones.
// Connect only compiles if the stages' types line up.
func Example() {
	ctx := context.Background()

	decode, err := pipelines.NewStage("decode",
		pipelines.Map(func(_ context.Context, raw []byte) (Order, error) {
			var o Order
			if err := json.Unmarshal(raw, &o); err != nil {
				return o, pipelines.Permanent(err) // retrying won't fix bad JSON
			}
			return o, nil
		}),
		pipelines.Workers(4),
		pipelines.DeadLetter(func(raw []byte, err error) {
			fmt.Printf("dead letter %s: %v\n", raw, errors.Is(err, pipelines.ErrAction))
		}),
	)
	if err != nil {
		log.Fatal(err)
	}

	large, err := pipelines.NewStage("large",
		pipelines.Func(func(_ context.Context, o Order) (string, bool, error) {
			return fmt.Sprintf("order %d: %.2f", o.ID, o.Total), o.Total >= 100, nil
		}),
	)
	if err != nil {
		log.Fatal(err)
	}

	printer, err := pipelines.NewStage("print",
		pipelines.Func(func(_ context.Context, line string) (struct{}, bool, error) {
			fmt.Println(line)
			return struct{}{}, false, nil
		}),
	)
	if err != nil {
		log.Fatal(err)
	}

	pipelines.Connect(decode, large)
	pipelines.Connect(large, printer)

	input := make(chan []byte)
	go func() {
		defer close(input) // closing the input is what ends the run
		input <- []byte(`{"id": 1, "total": 250}`)
		input <- []byte(`not json`)
	}()

	report, err := decode.Run(ctx, input)
	if err != nil {
		log.Fatal(err)
	}

	stats, _ := report.Stage("decode")
	fmt.Printf("decode: %d succeeded, %d failed\n", stats.Succeeded, stats.Failed)

	// Unordered output:
	// order 1: 250.00
	// dead letter not json: true
	// decode: 1 succeeded, 1 failed
}

// Fan-out and fan-in: both branches feed the same stage, which finishes once
// both have.
func Example_fanIn() {
	split, _ := pipelines.NewStage("split", pipelines.Map(func(_ context.Context, s string) (string, error) { return s, nil }))
	upper, _ := pipelines.NewStage("upper", pipelines.Map(func(_ context.Context, s string) (string, error) { return strings.ToUpper(s), nil }))
	lower, _ := pipelines.NewStage("lower", pipelines.Map(func(_ context.Context, s string) (string, error) { return strings.ToLower(s), nil }))

	var count atomic.Int32
	join, _ := pipelines.NewStage("join", pipelines.Func(func(_ context.Context, s string) (struct{}, bool, error) {
		count.Add(1)
		return struct{}{}, false, nil
	}))

	pipelines.Connect(split, upper)
	pipelines.Connect(split, lower)
	pipelines.Connect(upper, join)
	pipelines.Connect(lower, join)

	input := make(chan string)
	go func() {
		defer close(input)
		input <- "Hello"
		input <- "World"
	}()

	if _, err := split.Run(context.Background(), input); err != nil {
		log.Fatal(err)
	}

	fmt.Println("join received", count.Load())
	// Output: join received 4
}

// Graceful shutdown: on a stop signal, stop reading the source and close the
// input, so the pipeline drains what it has. Cancel only if draining takes
// too long; cancelled values go to DeadLetter.
func Example_gracefulShutdown() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	work, err := pipelines.NewStage("work", pipelines.Map(func(_ context.Context, job int) (int, error) {
		return job * 2, nil
	}), pipelines.Workers(4))
	if err != nil {
		log.Fatal(err)
	}

	stop := make(chan struct{}) // closed on SIGTERM in a real service

	input := make(chan int)
	go func() {
		defer close(input) // 1. stop reading the source and close the input
		for job := 0; ; job++ {
			select {
			case <-stop:
				return
			case input <- job:
			}
		}
	}()

	// 2. give in-flight work a deadline, then cancel to drop the rest
	go func() {
		<-stop
		select {
		case <-time.After(10 * time.Second):
			cancel()
		case <-ctx.Done(): // the run finished first
		}
	}()

	time.AfterFunc(10*time.Millisecond, func() { close(stop) })

	report, err := work.Run(ctx, input)

	stats, _ := report.Stage("work")
	fmt.Println("error:", err)
	fmt.Println("everything received was processed:", stats.Received > 0 && stats.Received == stats.Succeeded)
	// Output:
	// error: <nil>
	// everything received was processed: true
}
