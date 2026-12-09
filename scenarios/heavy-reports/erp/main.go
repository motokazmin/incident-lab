// erp — внутреннее ядро интернет-магазина (товары, заказы, отчёты по продажам).
// Лежит вне /srv/app: чужая система, дежурный её не чинит.
// Держит до maxInFlight одновременных запросов, при превышении отвечает 503.
// Задержки — ожидание с отменой по контексту, без нагрузки на CPU.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	addr          = "127.0.0.1:9090"
	maxInFlight   = 16
	numProducts   = 200
	numCategories = 20
	initOrders    = 1000

	productDelay = 10 * time.Millisecond
	orderDelay   = 20 * time.Millisecond
	reportDelay  = 600 * time.Millisecond
)

type product struct {
	ID       int    `json:"id"`
	Name     string `json:"name"`
	Category int    `json:"category"`
	Price    int    `json:"price"`
	Stock    int    `json:"stock"`
}

type order struct {
	ID        int64 `json:"order_id"`
	ProductID int   `json:"product_id"`
	Category  int   `json:"category"`
	Qty       int   `json:"qty"`
	Total     int   `json:"total"`
}

type catSummary struct {
	Category    int   `json:"category"`
	OrdersCount int   `json:"orders_count"`
	Qty         int   `json:"qty"`
	Revenue     int64 `json:"revenue"`
}

type erp struct {
	sem       chan struct{}
	overloads atomic.Int64

	mu       sync.Mutex
	products map[int]*product
	orders   map[int64]order
	nextID   int64
	summary  map[int]*catSummary
}

func newERP() *erp {
	e := &erp{
		sem:      make(chan struct{}, maxInFlight),
		products: make(map[int]*product, numProducts),
		orders:   make(map[int64]order, initOrders+1000),
		summary:  make(map[int]*catSummary, numCategories),
	}
	for c := 1; c <= numCategories; c++ {
		e.summary[c] = &catSummary{Category: c}
	}
	for id := 1; id <= numProducts; id++ {
		e.products[id] = &product{
			ID:       id,
			Name:     fmt.Sprintf("Товар %d", id),
			Category: (id-1)%numCategories + 1,
			Price:    500 + (id%10)*100,
			Stock:    100000,
		}
	}
	for i := 1; i <= initOrders; i++ {
		pid := (i-1)%numProducts + 1
		qty := 1 + i%3
		_, _ = e.placeLocked(pid, qty)
	}
	return e
}

func (e *erp) placeLocked(productID, qty int) (order, int) {
	p, ok := e.products[productID]
	if !ok {
		return order{}, http.StatusNotFound
	}
	if qty <= 0 {
		return order{}, http.StatusBadRequest
	}
	if p.Stock < qty {
		return order{}, http.StatusConflict
	}
	p.Stock -= qty
	e.nextID++
	o := order{
		ID:        e.nextID,
		ProductID: p.ID,
		Category:  p.Category,
		Qty:       qty,
		Total:     p.Price * qty,
	}
	e.orders[o.ID] = o
	cs := e.summary[p.Category]
	cs.OrdersCount++
	cs.Qty += qty
	cs.Revenue += int64(o.Total)
	return o, http.StatusCreated
}

func (e *erp) limit(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case e.sem <- struct{}{}:
			defer func() { <-e.sem }()
		default:
			e.overloads.Add(1)
			log.Printf("rejected %s %s: max concurrent requests (%d) reached", r.Method, r.URL.RequestURI(), maxInFlight)
			writeError(w, http.StatusServiceUnavailable, "erp overloaded")
			return
		}
		next(w, r)
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (e *erp) getProduct(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id < 1 {
		writeError(w, http.StatusBadRequest, "bad id")
		return
	}
	if !sleepCtx(r.Context(), productDelay) {
		return
	}
	e.mu.Lock()
	p, ok := e.products[id]
	var cp product
	if ok {
		cp = *p
	}
	e.mu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, "no such product")
		return
	}
	writeJSON(w, http.StatusOK, cp)
}

func (e *erp) createOrder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProductID int `json:"product_id"`
		Qty       int `json:"qty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ProductID < 1 || req.Qty <= 0 {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	if !sleepCtx(r.Context(), orderDelay) {
		return
	}
	e.mu.Lock()
	o, st := e.placeLocked(req.ProductID, req.Qty)
	e.mu.Unlock()
	if st != http.StatusCreated {
		writeError(w, st, "cannot place order")
		return
	}
	writeJSON(w, http.StatusCreated, o)
}

func (e *erp) getOrder(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeError(w, http.StatusBadRequest, "bad id")
		return
	}
	if !sleepCtx(r.Context(), productDelay) {
		return
	}
	e.mu.Lock()
	o, ok := e.orders[id]
	e.mu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, "no such order")
		return
	}
	writeJSON(w, http.StatusOK, o)
}

func (e *erp) salesReport(w http.ResponseWriter, r *http.Request) {
	cat, err := strconv.Atoi(r.URL.Query().Get("category"))
	if err != nil || cat < 1 || cat > numCategories {
		writeError(w, http.StatusBadRequest, "bad category")
		return
	}
	if !sleepCtx(r.Context(), reportDelay) {
		return
	}
	e.mu.Lock()
	cs := *e.summary[cat]
	e.mu.Unlock()
	writeJSON(w, http.StatusOK, cs)
}

// internalStats печатает число отказов по перегрузке (для подсказок проверки).
func (e *erp) internalStats(w http.ResponseWriter, _ *http.Request) {
	fmt.Fprintf(w, "%d\n", e.overloads.Load())
}

// directOrder оформляет заказ напрямую в ERP (в обход витрины shop): как мобильное
// приложение или склад. Нужен проверке, чтобы ловить кеш со сбросом только в createOrder.
func (e *erp) directOrder(w http.ResponseWriter, r *http.Request) {
	pid, err1 := strconv.Atoi(r.URL.Query().Get("product"))
	qty, err2 := strconv.Atoi(r.URL.Query().Get("qty"))
	if err1 != nil || err2 != nil || pid < 1 || qty <= 0 {
		writeError(w, http.StatusBadRequest, "bad params")
		return
	}
	e.mu.Lock()
	o, st := e.placeLocked(pid, qty)
	e.mu.Unlock()
	if st != http.StatusCreated {
		writeError(w, st, "cannot place order")
		return
	}
	writeJSON(w, http.StatusCreated, o)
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
	e := newERP()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /products/{id}", e.limit(e.getProduct))
	mux.HandleFunc("POST /orders", e.limit(e.createOrder))
	mux.HandleFunc("GET /orders/{id}", e.limit(e.getOrder))
	mux.HandleFunc("GET /reports/sales", e.limit(e.salesReport))
	mux.HandleFunc("GET /internal/stats", e.internalStats)
	mux.HandleFunc("POST /internal/direct-order", e.directOrder)

	log.Printf("erp слушает %s (maxInFlight=%d)", addr, maxInFlight)
	log.Fatal(http.ListenAndServe(addr, mux))
}
