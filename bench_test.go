package pipelines_test

import (
	"context"
	"testing"

	"github.com/tbal999/pipelines"
)

// BenchmarkPipeline measures the cost per value of a three-stage []byte
// pipeline with two workers per stage. One op is one value through every stage.
func BenchmarkPipeline(b *testing.B) {
	stages := make([]*pipelines.Stage[[]byte, []byte], 3)
	for i := range stages {
		s, err := pipelines.NewStage(string(rune('a'+i)), identity(), pipelines.Workers(2), pipelines.Buffer(4))
		if err != nil {
			b.Fatal(err)
		}
		stages[i] = s
	}

	pipelines.Connect(stages[0], stages[1])
	pipelines.Connect(stages[1], stages[2])

	msg := []byte(`{"event": 1}`)
	input := make(chan []byte, 64)

	b.ReportAllocs()
	b.ResetTimer()

	go func() {
		defer close(input)
		for i := 0; i < b.N; i++ {
			input <- msg
		}
	}()

	if _, err := stages[0].Run(context.Background(), input); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkTyped is the same pipeline with int values, which are never copied.
func BenchmarkTyped(b *testing.B) {
	inc := pipelines.Map(func(_ context.Context, n int) (int, error) { return n + 1, nil })

	first, _ := pipelines.NewStage("a", inc, pipelines.Workers(2))
	second, _ := pipelines.NewStage("b", inc, pipelines.Workers(2), pipelines.Buffer(4))
	third, _ := pipelines.NewStage("c", inc, pipelines.Workers(2), pipelines.Buffer(4))

	pipelines.Connect(first, second)
	pipelines.Connect(second, third)

	input := make(chan int, 64)

	b.ReportAllocs()
	b.ResetTimer()

	go func() {
		defer close(input)
		for i := 0; i < b.N; i++ {
			input <- i
		}
	}()

	if _, err := first.Run(context.Background(), input); err != nil {
		b.Fatal(err)
	}
}
