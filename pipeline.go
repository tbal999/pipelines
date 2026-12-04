package pipelines

import (
	"fmt"
	"sync"
)

// PoolTree structure is a tree of workerpools
// that feed downwards to form a pipeline.
//
// Each pool sends its results to every child. A *Pool may appear only once
// in a tree: Start panics if one appears twice.
type PoolTree struct {
	WorkerPool *Pool
	PublishTo  []PoolTree
}

func (workerPools *PoolTree) initialise() {
	if workerPools.WorkerPool == nil {
		return
	}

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

// checkUnique panics if a pool appears more than once in the tree: two nodes
// sharing a pool would share, and close twice, the same output channels.
func (workerPools *PoolTree) checkUnique(seen map[*Pool]bool) {
	if pool := workerPools.WorkerPool; pool != nil {
		if seen[pool] {
			panic(fmt.Sprintf("pipelines: pool %q appears more than once in the PoolTree", pool.Name()))
		}

		seen[pool] = true
	}

	for index := range workerPools.PublishTo {
		workerPools.PublishTo[index].checkUnique(seen)
	}
}

// Start runs every pool in the tree and returns once they have all finished.
// The tree shuts down when inputChan is closed. Cancelling the pools' context
// makes them discard what is left, but they still wait for inputChan to be
// closed, so the source must close it too.
func (workerPools *PoolTree) Start(inputChan <-chan []byte) {
	workerPools.checkUnique(map[*Pool]bool{})
	workerPools.initialise()
	workerPools.start(inputChan)
}

func (workerPools *PoolTree) start(inputChan <-chan []byte) {
	wg := &sync.WaitGroup{}

	if workerPools.WorkerPool != nil {
		channels := workerPools.WorkerPool.GetOutputChannels()

		wg.Add(1)

		go func() {
			defer wg.Done()
			workerPools.WorkerPool.run(inputChan, channels)
		}()

		for index := range workerPools.PublishTo {
			wg.Add(1)

			go func(i int) {
				defer wg.Done()
				workerPools.PublishTo[i].start(channels[i])
			}(index)
		}

		wg.Wait()
	}
}
