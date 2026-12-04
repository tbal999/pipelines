package pipelines

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
)

// graphMu guards every stage's parents and children. Wiring is rare and
// cheap, so one lock for all stages keeps it simple.
var graphMu sync.Mutex

// node is a stage with its types erased, so a graph of differently typed
// stages can be walked.
type node interface {
	id() uint64
	stageName() string
	parentNodes() []node
	childNodes() []node
	lock()
	unlock()
	// prepare sets the node up for a run with the given number of parents
	// taking part, snapshotting its children; it must be called with the node
	// locked and graphMu held.
	prepare(parents int, root bool)
	// execute runs the node's workers until its input is closed, then
	// signals its children. It must be called after prepare.
	execute(ctx context.Context) (Stats, error)
}

// inbox is a node that accepts values of type T from its parents.
type inbox[T any] interface {
	node
	queue() chan<- T
	parentDone()
}

// Connect makes to a child of from: every value from publishes is sent to to.
// A stage may have several children (fan-out) and several parents (fan-in);
// a child with several parents finishes once all of them have.
//
// Connect panics if either stage is nil, if they are the same stage, if they
// are already connected, or if the connection would make a cycle. Connecting
// while a run is in progress affects the next run.
func Connect[A, B, C any](from *Stage[A, B], to *Stage[B, C]) {
	if from == nil || to == nil {
		panic("pipelines: Connect needs two stages")
	}

	graphMu.Lock()
	defer graphMu.Unlock()

	if from.id() == to.id() {
		panic(fmt.Sprintf("pipelines: cannot connect stage %q to itself", from.name))
	}

	if slices.ContainsFunc(from.children, func(child inbox[B]) bool { return child.id() == to.id() }) {
		panic(fmt.Sprintf("pipelines: stage %q is already connected to %q", from.name, to.name))
	}

	if reaches(to, from) {
		panic(fmt.Sprintf("pipelines: connecting %q to %q would make a cycle", from.name, to.name))
	}

	from.children = append(from.children, to)
	to.parents = append(to.parents, from)
}

// reaches reports whether target can be reached from start by following
// children. It must be called with graphMu held.
func reaches(start, target node) bool {
	if start.id() == target.id() {
		return true
	}

	for _, child := range start.childNodes() {
		if reaches(child, target) {
			return true
		}
	}

	return false
}

// plan lists the stages a run covers, in depth-first order from root, and
// checks the run can complete. It must be called with graphMu held.
func plan(root node) ([]node, map[uint64]int, error) {
	var nodes []node

	seen := map[uint64]bool{}
	names := map[string]bool{}

	var visit func(n node) error
	visit = func(n node) error {
		if seen[n.id()] {
			return nil
		}

		if names[n.stageName()] {
			return fmt.Errorf("pipelines: two stages in the run are named %q", n.stageName())
		}

		seen[n.id()] = true
		names[n.stageName()] = true
		nodes = append(nodes, n)

		for _, child := range n.childNodes() {
			if err := visit(child); err != nil {
				return err
			}
		}

		return nil
	}

	if err := visit(root); err != nil {
		return nil, nil, err
	}

	// A parent outside the run would never close its child's input.
	parents := make(map[uint64]int, len(nodes))

	for _, n := range nodes {
		for _, parent := range n.parentNodes() {
			if !seen[parent.id()] {
				if n.id() == root.id() {
					return nil, nil, fmt.Errorf("pipelines: stage %q has a parent, %q: run the graph from its root", n.stageName(), parent.stageName())
				}

				return nil, nil, fmt.Errorf("pipelines: stage %q has a parent, %q, that is not part of this run", n.stageName(), parent.stageName())
			}

			parents[n.id()]++
		}
	}

	return nodes, parents, nil
}

// runGraph runs every stage reachable from root. start begins the root, which
// reads the caller's input; every other stage reads the queue its parents
// publish to.
func runGraph(ctx context.Context, root node, start func(ctx context.Context) (Stats, error)) (Report, error) {
	if ctx == nil {
		return Report{}, errors.New("pipelines: Run needs a context")
	}

	nodes, unlock, err := lockGraph(root)
	if err != nil {
		return Report{}, err
	}

	defer unlock()

	stats := make([]Stats, len(nodes))
	errs := make([]error, len(nodes))

	wg := &sync.WaitGroup{}

	for i, n := range nodes {
		wg.Add(1)

		go func(i int, n node) {
			defer wg.Done()

			if i == 0 {
				stats[i], errs[i] = start(ctx)
			} else {
				stats[i], errs[i] = n.execute(ctx)
			}
		}(i, n)
	}

	wg.Wait()

	return Report{Stages: stats}, errors.Join(errs...)
}

// lockGraph locks every stage of root's run and prepares it. Stages are
// locked in a fixed order, so overlapping runs wait for each other instead of
// deadlocking. The plan is made again once the stages are locked, so a
// Connect in between can't add a stage the run would not start.
func lockGraph(root node) ([]node, func(), error) {
	for {
		graphMu.Lock()
		nodes, _, err := plan(root)
		graphMu.Unlock()

		if err != nil {
			return nil, nil, err
		}

		locked := slices.Clone(nodes)
		slices.SortFunc(locked, func(a, b node) int { return cmp.Compare(a.id(), b.id()) })

		for _, n := range locked {
			n.lock()
		}

		unlock := func() {
			for _, n := range locked {
				n.unlock()
			}
		}

		graphMu.Lock()

		again, parents, err := plan(root)
		if err == nil && slices.Equal(ids(again), ids(nodes)) {
			for i, n := range again {
				n.prepare(parents[n.id()], i == 0)
			}
		}

		graphMu.Unlock()

		switch {
		case err != nil:
			unlock()
			return nil, nil, err
		case !slices.Equal(ids(again), ids(nodes)):
			unlock() // the graph changed while locking: try again
		default:
			return again, unlock, nil
		}
	}
}

func ids(nodes []node) []uint64 {
	out := make([]uint64, len(nodes))
	for i, n := range nodes {
		out[i] = n.id()
	}

	return out
}
