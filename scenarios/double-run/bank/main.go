// Внешний банковский шлюз выплат продавцам (чужая система вне /srv/app).
// Выполняет каждый валидный POST /transfers без дедупликации, ведёт достоверный
// журнал переводов и отдаёт статистику проверок через админский Unix-сокет.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const (
	publicAddr = "0.0.0.0:9090"
	adminSock  = "/run/bank/admin.sock"
	dupWindow  = 30 * time.Second
)

type transferReq struct {
	InstanceID  string  `json:"instance_id"`
	SellerID    int     `json:"seller_id"`
	OrderIDs    []int64 `json:"order_ids"`
	AmountCents int64   `json:"amount_cents"`
}

type transferResp struct {
	TransferID int64  `json:"transfer_id"`
	Status     string `json:"status"`
}

type statsResp struct {
	InFlight    int64           `json:"in_flight"`
	Transfers   int             `json:"transfers"`
	TotalCents  int64           `json:"total_cents"`
	BySeller    map[int]int64   `json:"by_seller"`
	OrderCounts map[int64]int   `json:"order_counts"`
	DupOrders   int             `json:"dup_orders"`
	Mode        string          `json:"mode"`
}

type bank struct {
	serialMu sync.Mutex // сериализует переводы, чтобы параллельные горутины не ускоряли медленный цикл
	inFlight atomic.Int64

	mu            sync.Mutex
	mode          string
	delay         time.Duration
	nextID        int64
	allSeenOrders map[int64]bool
	dupTimes      []time.Time

	// Статистика текущей эпохи проверки (сбрасывается POST /reset).
	transfers   int
	totalCents  int64
	bySeller    map[int]int64
	orderCounts map[int64]int
}

func newBank() *bank {
	return &bank{
		mode:          "normal",
		delay:         80 * time.Millisecond,
		allSeenOrders: make(map[int64]bool),
		bySeller:      make(map[int]int64),
		orderCounts:   make(map[int64]int),
	}
}

func (b *bank) setMode(name string) bool {
	var d time.Duration
	switch name {
	case "normal":
		d = 80 * time.Millisecond
	case "pool":
		d = 250 * time.Millisecond
	case "slow":
		d = 750 * time.Millisecond
	case "abortable":
		d = 3000 * time.Millisecond
	default:
		return false
	}
	b.mu.Lock()
	b.mode = name
	b.delay = d
	b.mu.Unlock()
	log.Printf("bank mode=%s delay=%s", name, d)
	return true
}

func (b *bank) currentDelay() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.delay
}

func (b *bank) resetEpoch() {
	b.mu.Lock()
	b.transfers = 0
	b.totalCents = 0
	b.bySeller = make(map[int]int64)
	b.orderCounts = make(map[int64]int)
	b.mu.Unlock()
}

func (b *bank) handleTransfer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Читаем тело полностью до любых пауз: только после EOF net/http включает
	// фоновый детектор обрыва соединения и отменяет r.Context() при SIGKILL клиента.
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	var req transferReq
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if req.SellerID <= 0 || req.AmountCents <= 0 || len(req.OrderIDs) == 0 {
		http.Error(w, "invalid transfer fields", http.StatusBadRequest)
		return
	}

	b.serialMu.Lock()
	defer b.serialMu.Unlock()

	delay := b.currentDelay()
	b.inFlight.Add(1)
	defer b.inFlight.Add(-1)

	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-r.Context().Done():
			timer.Stop()
			log.Printf("transfer aborted seller=%d instance=%s orders=%v", req.SellerID, req.InstanceID, req.OrderIDs)
			return
		}
	}

	now := time.Now()
	b.mu.Lock()
	b.nextID++
	tid := b.nextID

	dupsHere := 0
	for _, oid := range req.OrderIDs {
		if b.allSeenOrders[oid] {
			b.dupTimes = append(b.dupTimes, now)
			dupsHere++
		} else {
			b.allSeenOrders[oid] = true
		}
		b.orderCounts[oid]++
	}
	b.transfers++
	b.totalCents += req.AmountCents
	b.bySeller[req.SellerID] += req.AmountCents
	b.mu.Unlock()

	log.Printf("transfer_id=%d instance=%s seller_id=%d orders=%d amount_cents=%d dups=%d",
		tid, req.InstanceID, req.SellerID, len(req.OrderIDs), req.AmountCents, dupsHere)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(transferResp{TransferID: tid, Status: "completed"})
}

func (b *bank) handleDups(w http.ResponseWriter, r *http.Request) {
	cutoff := time.Now().Add(-dupWindow)
	b.mu.Lock()
	kept := b.dupTimes[:0]
	for _, ts := range b.dupTimes {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	b.dupTimes = kept
	n := len(b.dupTimes)
	b.mu.Unlock()
	fmt.Fprintf(w, "%d\n", n)
}

func (b *bank) handleStats(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	bySeller := make(map[int]int64, len(b.bySeller))
	for k, v := range b.bySeller {
		bySeller[k] = v
	}
	orderCounts := make(map[int64]int, len(b.orderCounts))
	dupOrders := 0
	for k, v := range b.orderCounts {
		orderCounts[k] = v
		if v > 1 {
			dupOrders += v - 1
		}
	}
	resp := statsResp{
		InFlight:    b.inFlight.Load(),
		Transfers:   b.transfers,
		TotalCents:  b.totalCents,
		BySeller:    bySeller,
		OrderCounts: orderCounts,
		DupOrders:   dupOrders,
		Mode:        b.mode,
	}
	b.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func main() {
	b := newBank()

	if err := os.MkdirAll(filepath.Dir(adminSock), 0o755); err != nil {
		log.Fatalf("mkdir admin dir: %v", err)
	}
	_ = os.Remove(adminSock)
	adminLn, err := net.Listen("unix", adminSock)
	if err != nil {
		log.Fatalf("listen admin sock: %v", err)
	}
	if err := os.Chmod(adminSock, 0o600); err != nil {
		log.Fatalf("chmod admin sock: %v", err)
	}

	adminMux := http.NewServeMux()
	adminMux.HandleFunc("/dups", b.handleDups)
	adminMux.HandleFunc("/stats", b.handleStats)
	adminMux.HandleFunc("/reset", func(w http.ResponseWriter, r *http.Request) {
		b.resetEpoch()
		w.WriteHeader(http.StatusOK)
	})
	adminMux.HandleFunc("/mode", func(w http.ResponseWriter, r *http.Request) {
		if !b.setMode(r.URL.Query().Get("name")) {
			http.Error(w, "unknown mode", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	go func() {
		srv := &http.Server{Handler: adminMux, ReadHeaderTimeout: 5 * time.Second}
		if err := srv.Serve(adminLn); err != nil {
			log.Fatalf("admin serve: %v", err)
		}
	}()

	pubMux := http.NewServeMux()
	pubMux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	pubMux.HandleFunc("/transfers", b.handleTransfer)

	pubSrv := &http.Server{
		Addr:              publicAddr,
		Handler:           pubMux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("bank started public=%s admin=%s", publicAddr, adminSock)
	if err := pubSrv.ListenAndServe(); err != nil {
		log.Fatalf("public serve: %v", err)
	}
}
