package pipelines_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tbal999/pipelines"
)

func panics(t *testing.T, want string, fn func()) {
	t.Helper()

	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("expected a panic mentioning %q", want)
		}
		if msg, _ := r.(string); !strings.Contains(msg, want) {
			t.Fatalf("panic %v should mention %q", r, want)
		}
	}()

	fn()
}

func TestConnectRejectsBadWiring(t *testing.T) {
	a := stage(t, "a", identity())
	b := stage(t, "b", identity())
	c := stage(t, "c", identity())

	panics(t, "two stages", func() { pipelines.Connect((*pipelines.Stage[[]byte, []byte])(nil), a) })
	panics(t, "itself", func() { pipelines.Connect(a, a) })

	pipelines.Connect(a, b)
	pipelines.Connect(b, c)

	panics(t, "already connected", func() { pipelines.Connect(a, b) })
	panics(t, "cycle", func() { pipelines.Connect(c, a) })
}

func TestRunRejectsGraphsThatCannotFinish(t *testing.T) {
	t.Run("run from a stage with a parent", func(t *testing.T) {
		parent := stage(t, "parent", identity())
		child := stage(t, "child", identity())
		pipelines.Connect(parent, child)

		if _, err := child.Run(context.Background(), events(0)); err == nil || !strings.Contains(err.Error(), "root") {
			t.Errorf("error %v should say to run from the root", err)
		}
	})

	t.Run("fan-in from outside the run", func(t *testing.T) {
		root := stage(t, "root", identity())
		other := stage(t, "other", identity())
		shared := stage(t, "shared", identity())
		pipelines.Connect(root, shared)
		pipelines.Connect(other, shared)

		if _, err := root.Run(context.Background(), events(0)); err == nil || !strings.Contains(err.Error(), "not part of this run") {
			t.Errorf("error %v should name the parent outside the run", err)
		}
	})

	t.Run("duplicate names", func(t *testing.T) {
		root := stage(t, "same", identity())
		pipelines.Connect(root, stage(t, "same", identity()))

		if _, err := root.Run(context.Background(), events(0)); err == nil || !strings.Contains(err.Error(), "named") {
			t.Errorf("error %v should report the duplicate name", err)
		}
	})

	t.Run("nil context", func(t *testing.T) {
		//nolint:staticcheck // passing nil on purpose
		if _, err := stage(t, "s", identity()).Run(nil, events(0)); err == nil {
			t.Error("expected an error")
		}
	})
}

func TestFanOutReachesEveryChild(t *testing.T) {
	root := stage(t, "root", identity())
	left, right := &collector[[]byte]{}, &collector[[]byte]{}
	pipelines.Connect(root, stage(t, "left", left.factory()))
	pipelines.Connect(root, stage(t, "right", right.factory()))

	if _, err := run(t, root, events(50)); err != nil {
		t.Fatal(err)
	}
	if len(left.got) != 50 || len(right.got) != 50 {
		t.Errorf("left got %d, right got %d, want 50 each", len(left.got), len(right.got))
	}
}

func TestFanInDiamond(t *testing.T) {
	// a -> b -> d
	// a -> c -> d
	a := stage(t, "a", identity())
	b := stage(t, "b", identity(), pipelines.Workers(2))
	c := stage(t, "c", identity(), pipelines.Workers(2))
	sink := &collector[[]byte]{}
	d := stage(t, "d", sink.factory(), pipelines.Workers(3), pipelines.Buffer(8))

	pipelines.Connect(a, b)
	pipelines.Connect(a, c)
	pipelines.Connect(b, d)
	pipelines.Connect(c, d)

	report, err := run(t, a, events(100))
	if err != nil {
		t.Fatal(err)
	}

	if len(sink.got) != 200 {
		t.Errorf("d got %d values, want 200: 100 through each branch", len(sink.got))
	}

	var names []string
	for _, stats := range report.Stages {
		names = append(names, stats.Stage)
	}
	if strings.Join(names, ",") != "a,b,d,c" {
		t.Errorf("report order %v, want depth-first a,b,d,c with d once", names)
	}
}

func TestFanOutCopiesBytes(t *testing.T) {
	// The last child gets the original and the others get copies, so try
	// the mutating child in both positions.
	for _, mutatorFirst := range []bool{true, false} {
		root := stage(t, "root", identity())
		mutator := stage(t, "mutator", pipelines.Map(func(_ context.Context, b []byte) ([]byte, error) {
			copy(b, "XXXX")
			return b, nil
		}))

		var mu sync.Mutex
		var seen []string
		reader := stage(t, "reader", pipelines.Func(func(_ context.Context, b []byte) (struct{}, bool, error) {
			time.Sleep(time.Millisecond) // give the mutator time to write first
			mu.Lock()
			seen = append(seen, string(b))
			mu.Unlock()
			return struct{}{}, false, nil
		}))

		if mutatorFirst {
			pipelines.Connect(root, mutator)
			pipelines.Connect(root, reader)
		} else {
			pipelines.Connect(root, reader)
			pipelines.Connect(root, mutator)
		}

		if _, err := run(t, root, events(20)); err != nil {
			t.Fatal(err)
		}
		if len(seen) != 20 {
			t.Fatalf("reader saw %d values, want 20", len(seen))
		}
		for _, v := range seen {
			if v[0] == 'X' {
				t.Fatalf("reader saw %q: a sibling's mutation leaked into its input", v)
			}
		}
	}
}

type order struct {
	ID     int
	Status string
}

func TestCopyWithIsolatesSharedPointers(t *testing.T) {
	root := stage(t, "root", pipelines.Map(func(_ context.Context, id int) (*order, error) {
		return &order{ID: id, Status: "new"}, nil
	}), pipelines.CopyWith(func(o *order) *order { c := *o; return &c }))

	var mu sync.Mutex
	var statuses []string

	mutator := stage(t, "mutator", pipelines.Map(func(_ context.Context, o *order) (*order, error) {
		o.Status = "shipped"
		return o, nil
	}))
	reader := stage(t, "reader", pipelines.Func(func(_ context.Context, o *order) (struct{}, bool, error) {
		time.Sleep(time.Millisecond)
		mu.Lock()
		statuses = append(statuses, o.Status)
		mu.Unlock()
		return struct{}{}, false, nil
	}))

	pipelines.Connect(root, mutator)
	pipelines.Connect(root, reader)

	if _, err := run(t, root, values(1, 2, 3, 4, 5)); err != nil {
		t.Fatal(err)
	}
	for _, s := range statuses {
		if s != "new" {
			t.Fatalf("reader saw status %q: the copy wasn't used", s)
		}
	}
}

func TestConcurrentRunsOfOneGraphTakeTurns(t *testing.T) {
	root := stage(t, "root", identity(), pipelines.Workers(2))
	pipelines.Connect(root, stage(t, "leaf", identity()))

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = root.Run(context.Background(), events(25))
		}()
	}

	finishes(t, wg.Wait)

	if root.Stats().Succeeded != 100 {
		t.Errorf("root succeeded %d, want 100 across 4 runs", root.Stats().Succeeded)
	}
}

func TestConnectDuringARunAffectsTheNextRun(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once

	root := stage(t, "root", pipelines.Map(func(_ context.Context, b []byte) ([]byte, error) {
		once.Do(func() { close(entered) })
		<-release
		return b, nil
	}))

	var first pipelines.Report
	done := make(chan struct{})
	go func() {
		defer close(done)
		first, _ = root.Run(context.Background(), events(1))
	}()

	<-entered
	late := &collector[[]byte]{}
	finishes(t, func() { pipelines.Connect(root, stage(t, "late", late.factory())) })
	close(release)
	finishes(t, func() { <-done })

	if len(first.Stages) != 1 || late.seen.Load() != 0 {
		t.Errorf("first run covered %d stages and fed the late child %d values, want 1 and 0", len(first.Stages), late.seen.Load())
	}

	second, _ := run(t, root, events(3))
	if len(second.Stages) != 2 || late.seen.Load() != 3 {
		t.Errorf("second run covered %d stages and fed the late child %d values, want 2 and 3", len(second.Stages), late.seen.Load())
	}
}
