package main

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestProcessorSharing(t *testing.T) {
	p := newProcessor(5, 80*time.Millisecond)

	t.Run("один запрос идёт ~80ms", func(t *testing.T) {
		start := time.Now()
		ok, done := p.run(context.Background())
		d := time.Since(start)
		if !ok || !done {
			t.Fatalf("ожидали (true, true), получили (%v, %v)", ok, done)
		}
		if d < 65*time.Millisecond || d > 150*time.Millisecond {
			t.Fatalf("время %v вне ожидаемого диапазона ~80ms", d)
		}
	})

	t.Run("5 одновременных делят мощность (~400ms), 6-й получает отказ", func(t *testing.T) {
		var wg sync.WaitGroup
		accepted := make([]bool, 6)
		durations := make([]time.Duration, 6)
		start := time.Now()
		for i := range 5 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				t0 := time.Now()
				ok, _ := p.run(context.Background())
				accepted[idx] = ok
				durations[idx] = time.Since(t0)
			}(i)
		}
		// Даём 5 запросам занять слоты.
		time.Sleep(15 * time.Millisecond)
		accepted[5], _ = p.run(context.Background())
		wg.Wait()
		total := time.Since(start)

		for i := range 5 {
			if !accepted[i] {
				t.Fatalf("запрос %d не принят", i)
			}
			if durations[i] < 320*time.Millisecond {
				t.Fatalf("запрос %d завершился слишком быстро: %v", i, durations[i])
			}
		}
		if accepted[5] {
			t.Fatalf("6-й запрос должен быть отклонён при maxInFlight=5")
		}
		if total > 650*time.Millisecond {
			t.Fatalf("общее время %v слишком велико", total)
		}
	})
}
