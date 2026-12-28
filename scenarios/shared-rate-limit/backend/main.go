// shop — прикладной бэкенд витрины за Nginx (слушает 127.0.0.1:8081).
// Поиск (/search) использует аналитический Processor Sharing с мощностью ~100 req/s
// (work=10ms, maxInFlight=36, serverTimeout=400ms): спокойно держит честный трафик
// (30-55 req/s), но насыщается и отдаёт 503, если агрессивный клиент без ограничения
// заливает 150+ req/s.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	addr          = "127.0.0.1:8081"
	maxInFlight   = 36
	workPerReq    = 10 * time.Millisecond
	serverTimeout = 400 * time.Millisecond
	maxProducts   = 200
)

type workTask struct {
	rem  float64
	done chan struct{}
}

// processor имитирует Processor Sharing для <= maxInFlight активных задач без CPU-шума.
type processor struct {
	maxInFlight int
	work        time.Duration

	mu     sync.Mutex
	active []*workTask
	last   time.Time
	timer  *time.Timer
}

func newProcessor(maxConc int, work time.Duration) *processor {
	return &processor{maxInFlight: maxConc, work: work}
}

func (p *processor) advanceLocked(now time.Time) {
	k := len(p.active)
	if k == 0 {
		p.last = now
		return
	}
	dt := float64(now.Sub(p.last))
	p.last = now
	if dt <= 0 {
		return
	}
	share := dt / float64(k)
	dst := p.active[:0]
	for _, t := range p.active {
		t.rem -= share
		if t.rem <= 1e5 {
			close(t.done)
			continue
		}
		dst = append(dst, t)
	}
	p.active = dst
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

type outcome int

const (
	outcomeOK outcome = iota
	outcomeOverloaded
	outcomeTimeout
	outcomeCanceled
)

func (p *processor) run(ctx context.Context) outcome {
	now := time.Now()
	p.mu.Lock()
	p.advanceLocked(now)
	if len(p.active) >= p.maxInFlight {
		p.rescheduleLocked()
		p.mu.Unlock()
		return outcomeOverloaded
	}
	task := &workTask{rem: float64(p.work), done: make(chan struct{})}
	p.active = append(p.active, task)
	p.rescheduleLocked()
	p.mu.Unlock()

	deadline := time.NewTimer(serverTimeout)
	defer deadline.Stop()

	select {
	case <-task.done:
		return outcomeOK
	case <-deadline.C:
		p.remove(task)
		return outcomeTimeout
	case <-ctx.Done():
		p.remove(task)
		return outcomeCanceled
	}
}

func (p *processor) remove(task *workTask) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.advanceLocked(time.Now())
	for i, t := range p.active {
		if t == task {
			p.active = append(p.active[:i], p.active[i+1:]...)
			break
		}
	}
	p.rescheduleLocked()
}

type order struct {
	ID        int64  `json:"id"`
	ItemID    int    `json:"item_id"`
	Qty       int    `json:"qty"`
	Nonce     string `json:"nonce"`
	CreatedAt string `json:"created_at"`
}

type server struct {
	proc      *processor
	searchSeq atomic.Int64

	mu     sync.RWMutex
	nextID int64
	orders map[int64]order
}

func newServer() *server {
	return &server{
		proc:   newProcessor(maxInFlight, workPerReq),
		orders: make(map[int64]order),
	}
}

func (s *server) health(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

func (s *server) product(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id < 1 || id > maxProducts {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "product not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":    id,
		"name":  fmt.Sprintf("Товар #%d", id),
		"price": 500 + (id%50)*100,
		"stock": 10 + (id % 30),
	})
}

func (s *server) search(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty query"})
		return
	}
	switch s.proc.run(r.Context()) {
	case outcomeOverloaded:
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "search overloaded"})
		return
	case outcomeTimeout:
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "search timeout"})
		return
	case outcomeCanceled:
		return
	}
	seq := s.searchSeq.Add(1)
	writeJSON(w, http.StatusOK, map[string]any{
		"query": q,
		"seq":   seq,
		"items": []map[string]any{
			{"id": int(seq%maxProducts) + 1, "title": "Результат для " + q},
		},
	})
}

func (s *server) createOrder(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ItemID int    `json:"item_id"`
		Qty    int    `json:"qty"`
		Nonce  string `json:"nonce"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil || in.ItemID < 1 || in.Qty < 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid order"})
		return
	}
	s.mu.Lock()
	s.nextID++
	o := order{
		ID:        s.nextID,
		ItemID:    in.ItemID,
		Qty:       in.Qty,
		Nonce:     in.Nonce,
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	if len(s.orders) > 5000 {
		// Не даём памяти расти бесконечно при долгом сеансе.
		for k := range s.orders {
			if k < s.nextID-1000 {
				delete(s.orders, k)
			}
		}
	}
	s.orders[o.ID] = o
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, o)
}

func (s *server) getOrder(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	s.mu.RLock()
	o, ok := s.orders[id]
	s.mu.RUnlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "order not found"})
		return
	}
	writeJSON(w, http.StatusOK, o)
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		client := r.Header.Get("X-Real-IP")
		if client == "" {
			client = r.RemoteAddr
		}
		log.Printf("method=%s path=%s status=%d dur=%dms client=%s",
			r.Method, r.URL.Path, sw.status, time.Since(start).Milliseconds(), client)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func main() {
	s := newServer()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.health)
	mux.HandleFunc("GET /products/{id}", s.product)
	mux.HandleFunc("GET /search", s.search)
	mux.HandleFunc("POST /orders", s.createOrder)
	mux.HandleFunc("GET /orders/{id}", s.getOrder)

	srv := &http.Server{
		Addr:              addr,
		Handler:           withLogging(mux),
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("shop запущен на %s", addr)
	log.Fatal(srv.ListenAndServe())
}
