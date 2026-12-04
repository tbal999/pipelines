package pipelines

import (
	"sync/atomic"
	"time"
)

// Stats counts what a pool did with the messages it received.
// Once a run has finished, Received = Succeeded + Failed + Dropped.
type Stats struct {
	// Name is the pool's name.
	Name string
	// Received counts messages read from the pool's input.
	Received uint64
	// Succeeded counts messages whose Action returned no error.
	Succeeded uint64
	// Failed counts messages whose Action failed on its last attempt.
	Failed uint64
	// Dropped counts messages never processed: the context was cancelled,
	// or no worker was running.
	Dropped uint64
	// Retries counts extra attempts made after a failed Action.
	Retries uint64
	// Panics counts panics recovered from the pool's workers.
	Panics uint64
}

// Report is the outcome of one PoolTree.Run.
type Report struct {
	// Pools holds each pool's stats for this run, in tree pre-order:
	// a pool comes before its children.
	Pools []Stats
}

// Pool returns the stats of the pool with the given name.
func (r Report) Pool(name string) (Stats, bool) {
	for _, stats := range r.Pools {
		if stats.Name == name {
			return stats, true
		}
	}

	return Stats{}, false
}

// Result describes one message a pool processed. See OnResult.
type Result struct {
	// Pool is the pool's name.
	Pool string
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
		Name:      name,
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
		Name:      s.Name,
		Received:  s.Received - before.Received,
		Succeeded: s.Succeeded - before.Succeeded,
		Failed:    s.Failed - before.Failed,
		Dropped:   s.Dropped - before.Dropped,
		Retries:   s.Retries - before.Retries,
		Panics:    s.Panics - before.Panics,
	}
}
