// warehouse — внешний сервис отгрузки заказов на склад.
// Лежит вне /srv/app, дежурный его не чинит.
// Идемпотентен по order_id: повторная доставка того же заказа возвращает 200 OK
// без создания дубля. Поддерживает режимы normal, error503, flaky-once и slow.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	addr         = "127.0.0.1:9090"
	journalPath  = "/var/log/warehouse/shipments.log"
	normalDelay  = 25 * time.Millisecond
	errorDelay   = 40 * time.Millisecond
	slowDelay    = 1500 * time.Millisecond
	maxBodyBytes = 64 << 10
	maxPrefixOut = 1000
)

type shipReq struct {
	OrderID    string `json:"order_id"`
	CustomerID int    `json:"customer_id"`
	ItemID     int    `json:"item_id"`
	Amount     int    `json:"amount"`
}

type shipResp struct {
	OrderID string `json:"order_id"`
	Status  string `json:"status"`
}

type statsResp struct {
	Accepted   int    `json:"accepted"`
	Duplicates int64  `json:"duplicates"`
	Errors503  int64  `json:"errors_503"`
	InFlight   int64  `json:"in_flight"`
	Mode       string `json:"mode"`
}

type warehouse struct {
	mu            sync.Mutex
	f             *os.File
	mode          string
	modeGen       uint64
	accepted      map[string]int64
	flakyIdx      int
	flakyAssigned map[string]bool // true => первая попытка этого order_id отдаёт 503
	flakyFailed   map[string]bool // true => первая попытка уже получила 503
	duplicates    int64
	errors503     int64
	inFlight      int64
}

func main() {
	if err := os.MkdirAll("/var/log/warehouse", 0o755); err != nil {
		log.Fatal(err)
	}
	f, err := os.OpenFile(journalPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		log.Fatal(err)
	}
	w := &warehouse{
		f:             f,
		mode:          "normal",
		accepted:      make(map[string]int64),
		flakyAssigned: make(map[string]bool),
		flakyFailed:   make(map[string]bool),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /ship", w.ship)
	mux.HandleFunc("GET /stats", w.stats)
	mux.HandleFunc("GET /accepted", w.listAccepted)
	mux.HandleFunc("POST /mode", w.setMode)
	mux.HandleFunc("GET /health", func(rw http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(rw, "ok")
	})

	log.Printf("warehouse слушает %s", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}

func (wh *warehouse) ship(w http.ResponseWriter, r *http.Request) {
	var req shipReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	req.OrderID = strings.TrimSpace(req.OrderID)
	if req.OrderID == "" {
		http.Error(w, "missing order_id", http.StatusBadRequest)
		return
	}

	wh.mu.Lock()
	wh.inFlight++
	mode := wh.mode
	shouldFlakyFail := false
	if mode == "flaky-once" {
		if _, exists := wh.accepted[req.OrderID]; !exists {
			failFirst, seen := wh.flakyAssigned[req.OrderID]
			if !seen {
				wh.flakyIdx++
				failFirst = wh.flakyIdx%2 == 1
				wh.flakyAssigned[req.OrderID] = failFirst
			}
			if failFirst && !wh.flakyFailed[req.OrderID] {
				wh.flakyFailed[req.OrderID] = true
				shouldFlakyFail = true
			}
		}
	}
	wh.mu.Unlock()

	defer func() {
		wh.mu.Lock()
		wh.inFlight--
		wh.mu.Unlock()
	}()

	if mode == "error503" || shouldFlakyFail {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(errorDelay):
		}
		wh.mu.Lock()
		wh.errors503++
		wh.mu.Unlock()
		log.Printf("order=%s status=503 mode=%s", req.OrderID, mode)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintln(w, `{"error":"warehouse temporarily unavailable"}`)
		return
	}

	delay := normalDelay
	if mode == "slow" {
		delay = slowDelay
	}
	select {
	case <-r.Context().Done():
		// При SIGKILL воркера TCP-соединение рвётся до фиксации заказа.
		return
	case <-time.After(delay):
	}

	nowMs := time.Now().UnixMilli()
	wh.mu.Lock()
	if _, dup := wh.accepted[req.OrderID]; dup {
		wh.duplicates++
		wh.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(shipResp{OrderID: req.OrderID, Status: "already_accepted"})
		return
	}
	wh.accepted[req.OrderID] = nowMs
	_, err := fmt.Fprintf(wh.f, "%d %s %d %d %d\n", nowMs, req.OrderID, req.CustomerID, req.ItemID, req.Amount)
	wh.mu.Unlock()
	if err != nil {
		http.Error(w, "journal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(shipResp{OrderID: req.OrderID, Status: "accepted"})
}

func (wh *warehouse) stats(w http.ResponseWriter, _ *http.Request) {
	wh.mu.Lock()
	resp := statsResp{
		Accepted:   len(wh.accepted),
		Duplicates: wh.duplicates,
		Errors503:  wh.errors503,
		InFlight:   wh.inFlight,
		Mode:       wh.mode,
	}
	wh.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (wh *warehouse) listAccepted(w http.ResponseWriter, r *http.Request) {
	prefix := r.URL.Query().Get("prefix")
	type item struct {
		id string
		ts int64
	}
	wh.mu.Lock()
	items := make([]item, 0, len(wh.accepted))
	for id, ts := range wh.accepted {
		if prefix == "" || strings.HasPrefix(id, prefix) {
			items = append(items, item{id: id, ts: ts})
		}
	}
	wh.mu.Unlock()
	if prefix != "" && len(items) > maxPrefixOut {
		sort.Slice(items, func(i, j int) bool { return items[i].ts > items[j].ts })
		items = items[:maxPrefixOut]
	}
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.id
	}
	sort.Strings(ids)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	for _, id := range ids {
		fmt.Fprintln(w, id)
	}
}

func (wh *warehouse) setMode(w http.ResponseWriter, r *http.Request) {
	mode := r.URL.Query().Get("mode")
	switch mode {
	case "normal", "error503", "flaky-once", "slow":
	default:
		http.Error(w, "bad mode", http.StatusBadRequest)
		return
	}
	var dur time.Duration
	if raw := r.URL.Query().Get("dur"); raw != "" {
		ms, err := strconv.Atoi(raw)
		if err != nil || ms <= 0 || ms > 60_000 {
			http.Error(w, "bad dur", http.StatusBadRequest)
			return
		}
		dur = time.Duration(ms) * time.Millisecond
	}

	wh.mu.Lock()
	wh.mode = mode
	wh.modeGen++
	gen := wh.modeGen
	if mode == "flaky-once" {
		wh.flakyIdx = 0
		wh.flakyAssigned = make(map[string]bool)
		wh.flakyFailed = make(map[string]bool)
	}
	wh.mu.Unlock()

	if dur > 0 {
		time.AfterFunc(dur, func() {
			wh.mu.Lock()
			if wh.modeGen == gen {
				wh.mode = "normal"
				log.Printf("режим warehouse возвращён в normal после %s", dur)
			}
			wh.mu.Unlock()
		})
	}
	log.Printf("режим warehouse: %s (dur=%s)", mode, dur)
	fmt.Fprintln(w, "ok")
}
