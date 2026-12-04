// Command dedupe reads JSON events, one per line, from stdin and logs each
// event the first time it is seen. Seen events are remembered as files in a
// folder, so duplicates are skipped across restarts.
//
//	printf '{"id":"a"}\n{"id":"b"}\n{"id":"a"}\n' | go run ./examples/dedupe -dir ./seen
//
// It shows a typed pipeline (bytes -> Event -> Event), a stateful worker that
// implements io.Closer, dead letters, and graceful shutdown on Ctrl+C.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/tbal999/pipelines"
)

type Event struct {
	ID   string          `json:"id"`
	Body json.RawMessage `json:"-"`
}

func main() {
	dir := flag.String("dir", "./seen", "folder that remembers seen events")
	workers := flag.Int("workers", 4, "workers per stage")
	flag.Parse()

	if err := os.MkdirAll(*dir, 0o755); err != nil {
		log.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logErr := pipelines.ErrorHandler(func(err error) { log.Println(err) })

	decode, err := pipelines.NewStage("decode", pipelines.Map(decodeEvent), pipelines.Workers(*workers),
		pipelines.DeadLetter(func(line []byte, err error) { log.Printf("skipping %q: %v", line, err) }))
	if err != nil {
		log.Fatal(err)
	}

	dedupe, err := pipelines.NewStage("dedupe", func() (pipelines.Worker[Event, Event], error) {
		return &deduper{dir: *dir}, nil
	}, pipelines.Workers(*workers), pipelines.Buffer(64), logErr,
		pipelines.Retry(3, pipelines.ExponentialBackoff(10*time.Millisecond, time.Second)))
	if err != nil {
		log.Fatal(err)
	}

	logNew, err := pipelines.NewStage("log", pipelines.Func(func(_ context.Context, e Event) (struct{}, bool, error) {
		log.Printf("new event %s", e.ID)
		return struct{}{}, false, nil
	}), logErr)
	if err != nil {
		log.Fatal(err)
	}

	pipelines.Connect(decode, dedupe)
	pipelines.Connect(dedupe, logNew)

	input := readLines(ctx, cancel)

	report, err := decode.Run(ctx, input)
	if err != nil {
		log.Println("run:", err)
	}

	for _, stats := range report.Stages {
		log.Printf("%-7s received %d, succeeded %d, failed %d, dropped %d",
			stats.Stage, stats.Received, stats.Succeeded, stats.Failed, stats.Dropped)
	}
}

func decodeEvent(_ context.Context, line []byte) (Event, error) {
	var e Event
	if err := json.Unmarshal(line, &e); err != nil {
		return e, pipelines.Permanent(err)
	}

	if e.ID == "" {
		return e, pipelines.Permanent(errors.New("event has no id"))
	}

	e.Body = line
	return e, nil
}

// deduper passes on events it hasn't seen before.
type deduper struct {
	dir string
}

func (d *deduper) Action(_ context.Context, e Event) (Event, bool, error) {
	sum := sha256.Sum256([]byte(e.ID))
	path := filepath.Join(d.dir, hex.EncodeToString(sum[:]))

	// O_EXCL makes check-and-create one step, so two workers can't both
	// treat the same event as new.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return e, false, nil
	}
	if err != nil {
		return e, false, err
	}

	_, err = file.Write(e.Body)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}

	return e, err == nil, err
}

func (d *deduper) Close() error {
	return nil // a real worker would release connections here
}

// readLines sends stdin's lines until it ends or Ctrl+C. On Ctrl+C it closes
// the channel at once, so the pipeline drains what it has; a second Ctrl+C,
// or ten seconds, cancels what is left.
func readLines(ctx context.Context, cancel context.CancelFunc) <-chan []byte {
	lines := make(chan []byte)
	raw := make(chan []byte)

	stop := make(chan os.Signal, 2)
	signal.Notify(stop, os.Interrupt)

	// The scanner may stay blocked on stdin after Ctrl+C. That's fine: the
	// pipeline only waits for lines to close, and the process exits after.
	go func() {
		defer close(raw)

		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			raw <- append([]byte(nil), scanner.Bytes()...) // Scan reuses its buffer
		}

		if err := scanner.Err(); err != nil {
			fmt.Fprintln(os.Stderr, "reading stdin:", err)
		}
	}()

	go func() {
		defer close(lines)

		for {
			select {
			case line, ok := <-raw:
				if !ok {
					return
				}
				lines <- line
			case <-stop:
				log.Println("stopping: draining the pipeline (Ctrl+C again to cancel)")

				go func() {
					select {
					case <-stop:
					case <-time.After(10 * time.Second):
					case <-ctx.Done():
						return
					}
					cancel()
				}()

				return
			}
		}
	}()

	return lines
}
