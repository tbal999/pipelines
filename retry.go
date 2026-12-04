package pipelines

import (
	"errors"
	"math/rand/v2"
	"time"
)

// Backoff returns how long to wait before retry number attempt, counting from 1.
type Backoff func(attempt int) time.Duration

// ConstantBackoff waits d before every retry.
func ConstantBackoff(d time.Duration) Backoff {
	return func(int) time.Duration { return d }
}

// ExponentialBackoff waits a random time between 0 and base*2^(attempt-1),
// capped at maxWait ("full jitter"), so retrying workers spread out.
func ExponentialBackoff(base, maxWait time.Duration) Backoff {
	return func(attempt int) time.Duration {
		if base <= 0 {
			return 0
		}

		ceiling := maxWait
		if attempt >= 1 && attempt < 63 {
			if d := base << (attempt - 1); d > 0 && d < maxWait {
				ceiling = d
			}
		}

		if ceiling <= 0 {
			return 0
		}

		return time.Duration(rand.Int64N(int64(ceiling) + 1))
	}
}

// Permanent marks err as not worth retrying: Retry gives up on it at once.
// Permanent(nil) is nil.
func Permanent(err error) error {
	if err == nil {
		return nil
	}

	return &permanentError{err: err}
}

// IsPermanent reports whether err, or an error it wraps, was marked with Permanent.
func IsPermanent(err error) bool {
	var permanent *permanentError
	return errors.As(err, &permanent)
}

type permanentError struct {
	err error
}

func (e *permanentError) Error() string { return e.err.Error() }

func (e *permanentError) Unwrap() error { return e.err }
