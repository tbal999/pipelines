package pipelines_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/tbal999/pipelines"
)

// upper upper-cases each message and rejects empty ones.
type upper struct{}

func (upper) Initialise([]byte) error   { return nil }
func (upper) Close() error              { return nil }
func (u upper) Clone() pipelines.Worker { return u }

func (upper) Action(input []byte) ([]byte, bool, error) {
	if len(input) == 0 {
		return nil, false, pipelines.Permanent(errors.New("empty message"))
	}

	return bytes.ToUpper(input), true, nil
}

// printer prints each message and publishes nothing.
type printer struct{}

func (printer) Initialise([]byte) error   { return nil }
func (printer) Close() error              { return nil }
func (p printer) Clone() pipelines.Worker { return p }

func (printer) Action(input []byte) ([]byte, bool, error) {
	fmt.Println(string(input))
	return nil, false, nil
}

func Example() {
	ctx := context.Background()

	// Dead letters arrive from worker goroutines; a buffered channel collects them.
	deadLetters := make(chan error, 10)

	upperPool, err := pipelines.NewPool(ctx,
		pipelines.Name("upper"),
		pipelines.WorkerCount(4),
		pipelines.WithWorker(upper{}),
		pipelines.Retry(3, pipelines.ExponentialBackoff(10*time.Millisecond, time.Second)),
		pipelines.DeadLetter(func(msg []byte, err error) {
			deadLetters <- fmt.Errorf("dead letter %q: %w", msg, err)
		}),
	)
	if err != nil {
		log.Fatal(err)
	}

	printPool, err := pipelines.NewPool(ctx, pipelines.Name("print"), pipelines.WithWorker(printer{}))
	if err != nil {
		log.Fatal(err)
	}

	tree := pipelines.PoolTree{
		WorkerPool: upperPool,
		PublishTo:  []pipelines.PoolTree{{WorkerPool: printPool}},
	}

	input := make(chan []byte)
	go func() {
		defer close(input) // closing the input is what ends the run
		input <- []byte("hello")
		input <- []byte("")
	}()

	report, err := tree.Run(input)
	if err != nil {
		log.Fatal(err)
	}

	stats, _ := report.Pool("upper")
	fmt.Printf("upper: %d succeeded, %d failed, %d retries\n", stats.Succeeded, stats.Failed, stats.Retries)

	close(deadLetters)
	for err := range deadLetters {
		fmt.Println(err)
		fmt.Println("action error:", errors.Is(err, pipelines.ErrAction), "permanent:", pipelines.IsPermanent(err))
	}

	// Output:
	// HELLO
	// upper: 1 succeeded, 1 failed, 0 retries
	// dead letter "": workerpool: worker action error: worker name: upper -> empty message
	// action error: true permanent: true
}
