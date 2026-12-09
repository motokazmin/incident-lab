package scenario

import "sync"

// Group запускает дочерние горутины проверки с перехватом паники: в Go recover
// действует только в своей горутине, и паника в обычном wg.Go уронила бы сервер
// со всеми стендами. Первая пойманная паника повторно поднимается в Wait, где
// её ловит verifier.
type Group struct {
	wg       sync.WaitGroup
	mu       sync.Mutex
	panicked bool
	val      any
}

// Go запускает fn в отдельной горутине, перехватывая панику.
func (g *Group) Go(fn func()) {
	g.wg.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				g.mu.Lock()
				if !g.panicked {
					g.panicked = true
					g.val = r
				}
				g.mu.Unlock()
			}
		}()
		fn()
	})
}

// Wait дожидается всех горутин и повторно поднимает первую пойманную панику.
func (g *Group) Wait() {
	g.wg.Wait()
	if g.panicked {
		panic(g.val)
	}
}
