package pipelines_test

import (
	"context"
	"errors"
	"math/rand/v2"
	"os"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tbal999/pipelines"
)

// TestSoak runs one graph that uses every feature over and over, for as long
// as PIPELINES_SOAK says (such as "2m"), checking after every run that each
// value is accounted for and that goroutines and memory return to where they
// started.
//
//	root (retries, failures, panics)
//	 ├── enrich (ordered, filters) ──┐
//	 └── audit (rate limited) ───────┴── merge ── batch ── sink
func TestSoak(t *testing.T) {
	setting := os.Getenv("PIPELINES_SOAK")
	if setting == "" {
		t.Skip("set PIPELINES_SOAK to a duration, such as 1m, to run")
	}

	duration, err := time.ParseDuration(setting)
	if err != nil {
		t.Fatalf("PIPELINES_SOAK: %v", err)
	}

	var sunk atomic.Int64

	root := stage(t, "root", pipelines.Func(func(_ context.Context, v int) (int, bool, error) {
		switch {
		case v%1009 == 0:
			panic("soak panic")
		case v%97 == 0:
			return 0, false, pipelines.Permanent(errors.New("soak failure"))
		}
		return v, true, nil
	}), pipelines.Workers(8), pipelines.Retry(2, nil))

	enrich := stage(t, "enrich", pipelines.Func(func(_ context.Context, v int) (int, bool, error) {
		return v, v%13 != 0, nil
	}), pipelines.Workers(4), pipelines.Ordered(), pipelines.Buffer(16))

	audit := stage(t, "audit", pipelines.Map(func(_ context.Context, v int) (int, error) { return v, nil }),
		pipelines.Workers(2), pipelines.RateLimit(1e6, 1000))

	merge := stage(t, "merge", pipelines.Map(func(_ context.Context, v int) (int, error) { return v, nil }),
		pipelines.Workers(3), pipelines.Buffer(32))

	batches := batchStage[int](t, "batch", 64, 2*time.Millisecond)

	sink := stage(t, "sink", pipelines.Sink(func(_ context.Context, b []int) error {
		sunk.Add(int64(len(b)))
		return nil
	}))

	pipelines.Connect(root, enrich)
	pipelines.Connect(root, audit)
	pipelines.Connect(enrich, merge)
	pipelines.Connect(audit, merge)
	pipelines.Connect(merge, batches)
	pipelines.Connect(batches, sink)

	expected := func(from, n int) int64 {
		var total int64
		for v := from; v < from+n; v++ {
			if v%1009 == 0 || v%97 == 0 {
				continue
			}
			total++ // through audit
			if v%13 != 0 {
				total++ // through enrich
			}
		}
		return total
	}

	baseline := runtime.NumGoroutine()

	var warmHeap uint64
	var runs, cancelledRuns, values int

	deadline := time.Now().Add(duration)
	for time.Now().Before(deadline) {
		n := 1 + rand.IntN(20000)
		from := rand.IntN(1 << 20)
		cancelThisRun := runs%5 == 4

		ctx, cancel := context.WithCancel(context.Background())
		if cancelThisRun {
			time.AfterFunc(time.Duration(rand.IntN(5000))*time.Microsecond, cancel)
		}

		input := make([]int, n)
		for i := range input {
			input[i] = from + i
		}

		sunk.Store(0)

		var report pipelines.Report
		var runErr error
		finishes(t, func() { report, runErr = root.Run(ctx, pipelines.FromSlice(input)) })
		cancel()

		for _, stats := range report.Stages {
			if stats.Received != stats.Succeeded+stats.Failed+stats.Dropped {
				t.Fatalf("run %d: stage %s: %+v does not add up", runs, stats.Stage, stats)
			}
		}

		if cancelThisRun {
			cancelledRuns++
			if runErr != nil && !errors.Is(runErr, pipelines.ErrCancelled) {
				t.Fatalf("run %d: unexpected error %v", runs, runErr)
			}
		} else {
			if runErr != nil {
				t.Fatalf("run %d: %v", runs, runErr)
			}
			if got, want := sunk.Load(), expected(from, n); got != want {
				t.Fatalf("run %d: sink got %d values, want %d", runs, got, want)
			}
		}

		// Every goroutine a run starts must be gone once it returns.
		settle := time.Now().Add(2 * time.Second)
		for runtime.NumGoroutine() > baseline && time.Now().Before(settle) {
			time.Sleep(time.Millisecond)
		}
		if g := runtime.NumGoroutine(); g > baseline {
			t.Fatalf("run %d: %d goroutines after the run, %d before", runs, g, baseline)
		}

		runs++
		values += n

		if runs == 20 {
			warmHeap = heapInUse()
		}
	}

	if warmHeap > 0 {
		if final := heapInUse(); final > 2*warmHeap+(8<<20) {
			t.Errorf("heap grew from %d to %d bytes over the soak", warmHeap, final)
		}
	}

	t.Logf("%d runs (%d cancelled), %d values, %.0f values/s", runs, cancelledRuns, values, float64(values)/duration.Seconds())
}

func heapInUse() uint64 {
	runtime.GC()

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapInuse
}
