package pipelines

import (
	"sync/atomic"
	"time"
)

// Stats counts what a stage did with the values it received.
// Once a run has finished, Received = Succeeded + Failed + Dropped.
type Stats struct {
	// Stage is the stage's name.
	Stage string
	// Received counts values read from the stage's input.
	Received uint64
	// Succeeded counts values whose Action returned no error.
	Succeeded uint64
	// Failed counts values whose Action failed on its last attempt.
	Failed uint64
	// Dropped counts values never processed: the run was cancelled, or no
	// worker was running.
	Dropped uint64
	// Retries counts extra attempts made after a failed Action.
	Retries uint64
	// Panics counts recovered panics: in workers and in the stage's handlers.
	Panics uint64
}

// Report is the outcome of one Run.
type Report struct {
	// Stages holds each stage's stats for this run, in depth-first order from
	// the stage Run was called on: a stage comes before its children, and a
	// stage with several parents appears once.
	Stages []Stats
}

// Stage returns the stats of the stage with the given name.
func (r Report) Stage(name string) (Stats, bool) {
	for _, stats := range r.Stages {
		if stats.Stage == name {
			return stats, true
		}
	}

	return Stats{}, false
}

// Result describes one value a stage processed. See OnResult.
type Result struct {
	// Stage is the stage's name.
	Stage string
	// Duration is the time from the first attempt to the last, backoff included.
	Duration time.Duration
	// Attempts is how many times Action was called.
	Attempts int
	// Err is the error from the last attempt, or nil on success.
	Err error
}

type counters struct {
	received, succeeded, failed, dropped, retries, panics atomic.Uint64
}

func (c *counters) snapshot(name string) Stats {
	return Stats{
		Stage:     name,
		Received:  c.received.Load(),
		Succeeded: c.succeeded.Load(),
		Failed:    c.failed.Load(),
		Dropped:   c.dropped.Load(),
		Retries:   c.retries.Load(),
		Panics:    c.panics.Load(),
	}
}

func (s Stats) sub(before Stats) Stats {
	return Stats{
		Stage:     s.Stage,
		Received:  s.Received - before.Received,
		Succeeded: s.Succeeded - before.Succeeded,
		Failed:    s.Failed - before.Failed,
		Dropped:   s.Dropped - before.Dropped,
		Retries:   s.Retries - before.Retries,
		Panics:    s.Panics - before.Panics,
	}
}
