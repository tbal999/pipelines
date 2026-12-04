package pipelines_test

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestMain fails the run if any goroutine is still inside the package once
// every test has finished: a stage, a run or a helper that never returned.
func TestMain(m *testing.M) {
	code := m.Run()

	if code == 0 {
		if leaked := leakedGoroutines(5 * time.Second); leaked != "" {
			fmt.Fprintf(os.Stderr, "FAIL: goroutines leaked from package pipelines:\n\n%s\n", leaked)
			code = 1
		}
	}

	os.Exit(code)
}

// leakedGoroutines waits up to timeout for goroutines running package code
// to exit, and returns the stacks of those that don't.
func leakedGoroutines(timeout time.Duration) string {
	deadline := time.Now().Add(timeout)

	for {
		buf := make([]byte, 4<<20)
		buf = buf[:runtime.Stack(buf, true)]

		var leaked []string
		for _, stack := range strings.Split(string(buf), "\n\n") {
			// Package frames read "github.com/tbal999/pipelines.", tests'
			// "github.com/tbal999/pipelines_test.".
			if strings.Contains(stack, "github.com/tbal999/pipelines.") {
				leaked = append(leaked, stack)
			}
		}

		if len(leaked) == 0 {
			return ""
		}

		if time.Now().After(deadline) {
			return strings.Join(leaked, "\n\n")
		}

		time.Sleep(50 * time.Millisecond)
	}
}
