// pricing — внутренний сервис расчёта витрин категорий с актуальными ценами и скидками.
// Лежит вне /srv/app: чужая система, дежурный её не чинит.
// Имитирует реальную деградацию под конкурентной нагрузкой (Processor Sharing):
// один расчёт идёт 180 мс, k одновременных (до maxInFlight=5) делят мощность и идут
// в k раз дольше (~900 мс при k=5); запросы сверх maxInFlight сразу получают 503.
// Задержки реализованы без нагрузки на CPU.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	addr          = "127.0.0.1:9090"
	numCategories = 20
	itemsPerCat   = 5
	maxInFlight   = 5
	workPerReq    = 180 * time.Millisecond
)

type item struct {
	ID    int    `json:"id"`
	Name  string `json:"name"`
	Price int    `json:"price"`
}

type category struct {
	ID      int    `json:"id"`
	Name    string `json:"name"`
	Version int    `json:"version"`
	Items   []item `json:"items"`
}

type workTask struct {
	rem  float64 // остаток работы в наносекундах
	done chan struct{}
}

// processor имитирует Processor Sharing для <= maxInFlight активных задач без CPU-нагрузки.
type processor struct {
	maxInFlight int
	work        time.Duration

	mu     sync.Mutex
	active []*workTask
	last   time.Time
	timer  *time.Timer
}

func newProcessor(maxConc int, work time.Duration) *processor {
	p := &processor{
		maxInFlight: maxConc,
		work:        work,
	}
	return p
}

// advanceLocked продвигает все активные задачи на долю dt/k и закрывает завершённые.
func (p *processor) advanceLocked(now time.Time) {
	k := len(p.active)
	if k == 0 {
		p.last = now
		return
	}
	dt := float64(now.Sub(p.last))
	p.last = now
	if dt > 0 {
		share := dt / float64(k)
		dst := p.active[:0]
		for _, t := range p.active {
			t.rem -= share
			if t.rem <= 1e5 { // <= 0.1 ms считаем завершённой
				close(t.done)
				continue
			}
			dst = append(dst, t)
		}
		p.active = dst
	}
}

func (p *processor) rescheduleLocked() {
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	k := len(p.active)
	if k == 0 {
		return
	}
	minRem := p.active[0].rem
	for _, t := range p.active[1:] {
		if t.rem < minRem {
			minRem = t.rem
		}
	}
	wait := time.Duration(minRem * float64(k))
	if wait < time.Millisecond {
		wait = time.Millisecond
	}
	p.timer = time.AfterFunc(wait, p.onTick)
}

func (p *processor) onTick() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.advanceLocked(time.Now())
	p.rescheduleLocked()
}

// run выполняет единицу работы в режиме Processor Sharing.
// Возвращает (accepted, completed): !accepted значит перегрузка (503).
func (p *processor) run(ctx context.Context) (accepted, completed bool) {
	now := time.Now()
	p.mu.Lock()
	p.advanceLocked(now)
	if len(p.active) >= p.maxInFlight {
		p.rescheduleLocked()
		p.mu.Unlock()
		return false, false
	}
	task := &workTask{
		rem:  float64(p.work),
		done: make(chan struct{}),
	}
	p.active = append(p.active, task)
	p.rescheduleLocked()
	p.mu.Unlock()

	select {
	case <-task.done:
		return true, true
	case <-ctx.Done():
		p.mu.Lock()
		p.advanceLocked(time.Now())
		for i, t := range p.active {
			if t == task {
				p.active = append(p.active[:i], p.active[i+1:]...)
				break
			}
		}
		p.rescheduleLocked()
		p.mu.Unlock()
		return true, false
	}
}

func (p *processor) inFlight() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.active)
}

type service struct {
	proc *processor

	mu         sync.Mutex
	categories map[int]*category
	calls      map[string]int64
	overloads  int64
}

func newService() *service {
	s := &service{
		proc:       newProcessor(maxInFlight, workPerReq),
		categories: make(map[int]*category, numCategories),
		calls:      make(map[string]int64, numCategories),
	}
	for c := 1; c <= numCategories; c++ {
		items := make([]item, 0, itemsPerCat)
		for i := 1; i <= itemsPerCat; i++ {
			id := c*100 + i
			items = append(items, item{
				ID:    id,
				Name:  fmt.Sprintf("Товар %d", id),
				Price: 500 + c*100 + i*50,
			})
		}
		s.categories[c] = &category{
			ID:      c,
			Name:    fmt.Sprintf("Категория %d", c),
			Version: 1,
			Items:   items,
		}
	}
	return s
}

func (s *service) getCategory(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id < 1 || id > numCategories {
		writeError(w, http.StatusBadRequest, "bad category id")
		return
	}

	accepted, completed := s.proc.run(r.Context())
	if !accepted {
		s.mu.Lock()
		s.overloads++
		ov := s.overloads
		s.mu.Unlock()
		log.Printf("rejected GET /categories/%d: max concurrent requests (%d) reached (overloads=%d)", id, maxInFlight, ov)
		writeError(w, http.StatusServiceUnavailable, "pricing overloaded")
		return
	}
	// Считаем принятый запрос в calls даже при отмене по контексту: работа на бэкенд ушла.
	s.mu.Lock()
	s.calls[strconv.Itoa(id)]++
	cat := *s.categories[id]
	cat.Items = append([]item(nil), s.categories[id].Items...)
	s.mu.Unlock()

	if !completed {
		return
	}
	writeJSON(w, http.StatusOK, cat)
}

func (s *service) internalStats(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	callsCopy := make(map[string]int64, len(s.calls))
	for k, v := range s.calls {
		callsCopy[k] = v
	}
	resp := struct {
		Overloads int64            `json:"overloads"`
		InFlight  int              `json:"in_flight"`
		Calls     map[string]int64 `json:"calls"`
	}{
		Overloads: s.overloads,
		InFlight:  s.proc.inFlight(),
		Calls:     callsCopy,
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, resp)
}

// bumpCategory меняет версию и цены категории напрямую в pricing (в обход shop):
// имитирует плановое обновление цен прайсинг-командой.
func (s *service) bumpCategory(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.URL.Query().Get("category"))
	if err != nil || id < 1 || id > numCategories {
		writeError(w, http.StatusBadRequest, "bad category")
		return
	}
	s.mu.Lock()
	cat := s.categories[id]
	cat.Version++
	for i := range cat.Items {
		cat.Items[i].Price += 100
	}
	cp := *cat
	cp.Items = append([]item(nil), cat.Items...)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, cp)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func main() {
	s := newService()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /categories/{id}", s.getCategory)
	mux.HandleFunc("GET /internal/stats", s.internalStats)
	mux.HandleFunc("POST /internal/bump", s.bumpCategory)

	log.Printf("pricing слушает %s (maxInFlight=%d, work=%s)", addr, maxInFlight, workPerReq)
	log.Fatal(http.ListenAndServe(addr, mux))
}
