package main

import (
	"context"
	"log"
	"testing"
	"time"

	pipelines "github.com/tbal999/pipelines"
	"github.com/tbal999/pipelines/mocks"
	"github.com/tbal999/pipelines/tests/readers"
	"github.com/tbal999/pipelines/tests/workers"

	"go.uber.org/mock/gomock"
)

func TestRun(t *testing.T) {
	t.Run("full pipeline with 5 second context timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		mappingWorkerPool, err := pipelines.NewPool(ctx,
			pipelines.Name("logger workerpool 1"),
			pipelines.WorkerCount(2),
			pipelines.BufferSize(4),
			pipelines.WithWorker(&workers.Logger{Log: true}),
			pipelines.WorkerConfigBytes([]byte(``)),
			pipelines.ErrorHandler(func(err error) {
				log.Println(err.Error())
			}),
		)
		if err != nil {
			t.Fatal(err)
		}

		mappingWorkerPool2, err := pipelines.NewPool(ctx,
			pipelines.Name("logger workerpool 2"),
			pipelines.WorkerCount(2),
			pipelines.BufferSize(4),
			pipelines.WithWorker(&workers.Logger{Log: true}),
			pipelines.WorkerConfigBytes([]byte(``)),
			pipelines.ErrorHandler(func(err error) {
				log.Println(err.Error())
			}),
		)
		if err != nil {
			t.Fatal(err)
		}

		mappingWorkerPool3, err := pipelines.NewPool(ctx,
			pipelines.Name("logger workerpool 3"),
			pipelines.WorkerCount(2),
			pipelines.BufferSize(4),
			pipelines.Final(),
			pipelines.WithWorker(&workers.Logger{Log: true}),
			pipelines.WorkerConfigBytes([]byte(``)),
			pipelines.ErrorHandler(func(err error) {
				log.Println(err.Error())
			}),
		)
		if err != nil {
			t.Fatal(err)
		}

		// a tree of worker pools that form a pipeline
		// 1 sends to 2
		// 2 sends to 3
		workerPipeline := pipelines.PoolTree{
			// Converts the input from Reader into JSON
			WorkerPool: mappingWorkerPool,
			PublishTo: []pipelines.PoolTree{
				{
					// Maps the JSON data using JSONATA
					WorkerPool: mappingWorkerPool2,
					PublishTo: []pipelines.PoolTree{
						{
							// Publishes the mapped data to an egress
							WorkerPool: mappingWorkerPool3,
						},
					},
				},
			},
		}

		// Reader is here
		// cancelling context here cancels everything else
		// through a cascade of closing channels
		inputBytes := readers.SendEvents(ctx, 20)

		workerPipeline.Start(inputBytes)

		for _, pool := range []*pipelines.Pool{mappingWorkerPool, mappingWorkerPool2, mappingWorkerPool3} {
			if pool.TotalSuccess() != 20 {
				t.Errorf("pool %q: success=%d, want 20", pool.Name(), pool.TotalSuccess())
			}
		}
	})

	t.Run("pipeline with mock worker to assert worker behaviour", func(t *testing.T) {
		ctrl := gomock.NewController(t)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		mockWorker := mocks.NewMockWorker(ctrl)

		mockworkerPool, err := pipelines.NewPool(ctx,
			pipelines.Name("mock worker"),
			pipelines.WorkerCount(2),
			pipelines.BufferSize(4),
			pipelines.Final(),
			pipelines.WithWorker(mockWorker),
			pipelines.WorkerConfigBytes([]byte(``)),
			pipelines.ErrorHandler(func(err error) {
				log.Println(err.Error())
			}),
		)
		if err != nil {
			t.Fatal(err)
		}

		// a tree of worker pools that form a pipeline
		workerPipeline := pipelines.PoolTree{
			WorkerPool: mockworkerPool,
		}

		mockWorker.EXPECT().Close().Return(nil).Times(2)
		mockWorker.EXPECT().Action(gomock.Any()).Return(nil, true, nil).Times(20)
		mockWorker.EXPECT().Initialise(gomock.Any()).Return(nil).Times(2)
		mockWorker.EXPECT().Clone().Return(mockWorker).Times(2)

		// Reader is here
		// cancelling context here cancels everything else
		// through a cascade of closing channels
		inputBytes := readers.SendEvents(ctx, 20)

		workerPipeline.Start(inputBytes)

		if mockworkerPool.TotalSuccess() != 20 {
			t.Errorf("success=%d, want 20", mockworkerPool.TotalSuccess())
		}
	})
}
