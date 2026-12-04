package pipelines

import (
	"errors"
	"fmt"
	"sync"
)

// PoolTree structure is a tree of workerpools
// that feed downwards to form a pipeline.
//
// Each pool sends its results to every child. Every node needs a
// WorkerPool, and a *Pool may appear only once in a tree.
type PoolTree struct {
	WorkerPool *Pool
	PublishTo  []PoolTree
}

// validate checks the tree's shape and returns its pools in pre-order.
func (workerPools *PoolTree) validate(pools []*Pool, seen map[*Pool]bool) ([]*Pool, error) {
	pool := workerPools.WorkerPool
	if pool == nil {
		return nil, errors.New("pipelines: every PoolTree node needs a WorkerPool")
	}

	if seen[pool] {
		return nil, fmt.Errorf("pipelines: pool %q appears more than once in the PoolTree", pool.Name())
	}

	seen[pool] = true
	pools = append(pools, pool)

	for index := range workerPools.PublishTo {
		var err error
		if pools, err = workerPools.PublishTo[index].validate(pools, seen); err != nil {
			return nil, err
		}
	}

	return pools, nil
}

func (workerPools *PoolTree) initialise() {
	workerPools.WorkerPool.Lock()
	defer workerPools.WorkerPool.Unlock()

	numChannels := len(workerPools.PublishTo)

	workerPools.WorkerPool.Channels = make([]chan []byte, numChannels)

	for i := range workerPools.WorkerPool.Channels {
		if workerPools.WorkerPool.BufferSize() == 0 {
			workerPools.WorkerPool.Channels[i] = make(chan []byte)
		} else {
			workerPools.WorkerPool.Channels[i] = make(chan []byte, workerPools.WorkerPool.BufferSize())
		}
	}

	for index := range workerPools.PublishTo {
		workerPools.PublishTo[index].initialise()
	}
}

// Start runs the tree and discards the outcome. See Run. It panics if the
// tree is invalid: a node without a WorkerPool, or a pool used twice.
func (workerPools *PoolTree) Start(inputChan <-chan []byte) {
	if _, err := workerPools.validate(nil, map[*Pool]bool{}); err != nil {
		panic(err.Error())
	}

	_, _ = workerPools.Run(inputChan)
}

// Run runs every pool in the tree and returns once they have all finished,
// with each pool's stats for this run and the pools' errors joined (see
// Pool.Run).
//
// The tree shuts down when inputChan is closed. Cancelling the pools' context
// makes them drop what is left, but they still read inputChan until it is
// closed, so the source must close it too.
//
// If the tree is invalid, Run returns an error at once without reading
// inputChan.
func (workerPools *PoolTree) Run(inputChan <-chan []byte) (Report, error) {
	pools, err := workerPools.validate(nil, map[*Pool]bool{})
	if err != nil {
		return Report{}, err
	}

	index := make(map[*Pool]int, len(pools))
	for i, pool := range pools {
		index[pool] = i
	}

	stats := make([]Stats, len(pools))
	errs := make([]error, len(pools))

	workerPools.initialise()
	workerPools.start(inputChan, index, stats, errs)

	return Report{Pools: stats}, errors.Join(errs...)
}

func (workerPools *PoolTree) start(inputChan <-chan []byte, index map[*Pool]int, stats []Stats, errs []error) {
	pool := workerPools.WorkerPool
	channels := pool.GetOutputChannels()

	wg := &sync.WaitGroup{}

	wg.Add(1)

	go func() {
		defer wg.Done()

		i := index[pool]
		stats[i], errs[i] = pool.run(inputChan, channels)
	}()

	for i := range workerPools.PublishTo {
		wg.Add(1)

		go func(i int) {
			defer wg.Done()
			workerPools.PublishTo[i].start(channels[i], index, stats, errs)
		}(i)
	}

	wg.Wait()
}
