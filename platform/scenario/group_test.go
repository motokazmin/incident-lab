package scenario

import (
	"sync/atomic"
	"testing"
)

func TestGroupRunsAll(t *testing.T) {
	var n atomic.Int32
	var g Group
	for range 8 {
		g.Go(func() { n.Add(1) })
	}
	g.Wait()
	if n.Load() != 8 {
		t.Fatalf("выполнено %d, ждали 8", n.Load())
	}
}

func TestGroupPropagatesPanic(t *testing.T) {
	var g Group
	for i := range 4 {
		g.Go(func() {
			if i == 2 {
				panic("сбой в дочерней горутине")
			}
		})
	}
	var got any
	func() {
		defer func() { got = recover() }()
		g.Wait()
	}()
	if got != "сбой в дочерней горутине" {
		t.Fatalf("поймано %v, ждали панику из горутины", got)
	}
}

func TestGroupConcurrentPanics(t *testing.T) {
	var g Group
	for range 16 {
		g.Go(func() { panic("бум") })
	}
	var got any
	func() {
		defer func() { got = recover() }()
		g.Wait()
	}()
	if got != "бум" {
		t.Fatalf("поймано %v", got)
	}
}
