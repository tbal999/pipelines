package pipelines_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/tbal999/pipelines"
)

// bytesReader hands out fuzz input a byte at a time, then zeros.
type bytesReader struct {
	data []byte
}

func (r *bytesReader) next(n int) int {
	if n <= 0 {
		return 0
	}
	if len(r.data) == 0 {
		return 0
	}

	b := r.data[0]
	r.data = r.data[1:]
	return int(b) % n
}

// fuzzStage describes one stage of a generated graph.
type fuzzStage struct {
	workers, buffer, retries int
	ordered                  bool
	failEvery                int // values divisible by this fail (0: never)
	panicEvery               int
	filterEvery              int
	parents                  []int
}

// outcome is what a stage does with value v: publish it or not.
func (s fuzzStage) publishes(v int) bool {
	switch {
	case s.panicEvery > 0 && v%s.panicEvery == 0:
		return false
	case s.failEvery > 0 && v%s.failEvery == 0:
		return false
	case s.filterEvery > 0 && v%s.filterEvery == 0:
		return false
	}
	return true
}

func (s fuzzStage) String() string {
	return fmt.Sprintf("{workers %d buffer %d retries %d ordered %v fail %d panic %d filter %d parents %v}",
		s.workers, s.buffer, s.retries, s.ordered, s.failEvery, s.panicEvery, s.filterEvery, s.parents)
}

// FuzzGraph builds a random DAG of stages with random failures, runs values
// through it and checks every stage accounted for exactly the values a model
// of the graph predicts, without deadlocking or leaking.
func FuzzGraph(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{3, 2, 1, 0, 0, 0, 0, 0, 1, 0, 40})
	f.Add([]byte{6, 3, 3, 1, 1, 5, 7, 2, 0, 2, 1, 2, 1, 1, 0, 3, 1, 4, 2, 0, 2, 1, 1, 50, 1})
	f.Add([]byte("a much longer seed that exercises more of the generator's choices"))

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &bytesReader{data: data}

		n := 1 + r.next(7)
		specs := make([]fuzzStage, n)

		for i := range specs {
			specs[i] = fuzzStage{
				workers:     1 + r.next(4),
				buffer:      r.next(4),
				retries:     r.next(3),
				ordered:     r.next(3) == 0,
				failEvery:   []int{0, 0, 3, 5, 7}[r.next(5)],
				panicEvery:  []int{0, 0, 0, 4, 9}[r.next(5)],
				filterEvery: []int{0, 0, 2, 6}[r.next(4)],
			}

			if i > 0 {
				// Every stage needs a parent before it, so the graph is a
				// DAG reachable from stage 0; sometimes add a second (fan-in).
				specs[i].parents = []int{r.next(i)}
				if extra := r.next(i); r.next(2) == 0 && extra != specs[i].parents[0] {
					specs[i].parents = append(specs[i].parents, extra)
				}
			}
		}

		values := r.next(60)

		stages := make([]*pipelines.Stage[int, int], n)
		for i, spec := range specs {
			opts := []pipelines.Option{pipelines.Workers(spec.workers), pipelines.Buffer(spec.buffer), pipelines.Retry(spec.retries, nil)}
			if spec.ordered {
				opts = append(opts, pipelines.Ordered())
			}

			s, err := pipelines.NewStage(fmt.Sprintf("s%d", i), pipelines.Func(func(_ context.Context, v int) (int, bool, error) {
				switch {
				case spec.panicEvery > 0 && v%spec.panicEvery == 0:
					panic("fuzz panic")
				case spec.failEvery > 0 && v%spec.failEvery == 0:
					return 0, false, errors.New("fuzz failure")
				}
				return v, spec.filterEvery == 0 || v%spec.filterEvery != 0, nil
			}), opts...)
			if err != nil {
				t.Fatal(err)
			}
			stages[i] = s
		}

		for i, spec := range specs {
			for _, p := range spec.parents {
				pipelines.Connect(stages[p], stages[i])
			}
		}

		// Model: how many times each stage receives each value.
		received := make([]map[int]int, n)
		for i := range received {
			received[i] = map[int]int{}
		}
		for v := 0; v < values; v++ {
			received[0][v]++
		}
		for i, spec := range specs { // parents always come before children
			for _, p := range spec.parents {
				for v, count := range received[p] {
					if specs[p].publishes(v) {
						received[i][v] += count
					}
				}
			}
		}

		var report pipelines.Report
		var err error

		done := make(chan struct{})
		go func() {
			defer close(done)
			report, err = stages[0].Run(context.Background(), pipelines.FromSlice(numbers(values)))
		}()

		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("deadlocked: %d values through %v", values, specs)
		}

		if err != nil {
			t.Fatalf("Run error %v for %v", err, specs)
		}

		for i, stats := range report.Stages {
			var idx int
			if _, err := fmt.Sscanf(stats.Stage, "s%d", &idx); err != nil {
				t.Fatalf("report has unexpected stage %q", stats.Stage)
			}

			want := 0
			wantSucceeded := 0
			for v, count := range received[idx] {
				want += count
				if !(specs[idx].panicEvery > 0 && v%specs[idx].panicEvery == 0) && !(specs[idx].failEvery > 0 && v%specs[idx].failEvery == 0) {
					wantSucceeded += count
				}
			}

			if stats.Received != uint64(want) || stats.Succeeded != uint64(wantSucceeded) || stats.Dropped != 0 {
				t.Errorf("stage %d (report %d) %v: %+v, want %d received and %d succeeded", idx, i, specs[idx], stats, want, wantSucceeded)
			}
			if stats.Received != stats.Succeeded+stats.Failed+stats.Dropped {
				t.Errorf("stage %d: %+v does not add up", idx, stats)
			}
		}
	})
}
