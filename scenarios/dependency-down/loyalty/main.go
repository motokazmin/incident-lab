// loyalty — внешний сервис расчёта бонусных баллов чужой команды (:9090).
// Режимы работы (управляются через POST /internal/mode):
//   - normal: детерминированный ответ 30–50 мс (5% запросов 90 мс), 200 OK с bonus_points;
//   - hang: ждёт 1500 мс (уважая r.Context().Done()), затем 503;
//   - error503: отвечает 503 через 5 мс.
package main

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	hangDuration  = 1500 * time.Millisecond
	fastErrDelay  = 5 * time.Millisecond
	tailLatency   = 90 * time.Millisecond
	tailEveryN    = 20
	defaultRate   = 5
	defaultVer    = 1
)

type config struct {
	mu      sync.RWMutex
	mode    string
	rate    int
	version int
}

func (c *config) get() (mode string, rate, version int) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.mode, c.rate, c.version
}

func (c *config) set(mode string, rate, version int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if mode != "" {
		c.mode = mode
	}
	if rate > 0 {
		c.rate = rate
	}
	if version > 0 {
		c.version = version
	}
}

type loyaltyServer struct {
	cfg       config
	requests  atomic.Int64
	succeeded atomic.Int64
	errors    atomic.Int64
	canceled  atomic.Int64
	inFlight  atomic.Int64
}

func newLoyaltyServer() *loyaltyServer {
	return &loyaltyServer{
		cfg: config{
			mode:    "normal",
			rate:    defaultRate,
			version: defaultVer,
		},
	}
}

func (s *loyaltyServer) handleBonus(w http.ResponseWriter, r *http.Request) {
	seq := s.requests.Add(1)
	s.inFlight.Add(1)
	defer s.inFlight.Add(-1)

	amount, err := strconv.Atoi(r.URL.Query().Get("amount"))
	if err != nil || amount <= 0 {
		s.errors.Add(1)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid amount"})
		return
	}

	mode, rate, version := s.cfg.get()

	switch mode {
	case "hang":
		if !sleepCtx(r, hangDuration) {
			s.canceled.Add(1)
			return
		}
		s.errors.Add(1)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "loyalty timeout"})
		return

	case "error503":
		if !sleepCtx(r, fastErrDelay) {
			s.canceled.Add(1)
			return
		}
		s.errors.Add(1)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "loyalty backend unavailable"})
		return

	default: // normal
		delay := normalDelay(seq)
		if !sleepCtx(r, delay) {
			s.canceled.Add(1)
			return
		}
		s.succeeded.Add(1)
		writeJSON(w, http.StatusOK, map[string]int{
			"bonus_points":     amount * rate / 100,
			"campaign_version": version,
		})
	}
}

func normalDelay(seq int64) time.Duration {
	if seq%tailEveryN == 0 {
		return tailLatency
	}
	return 30*time.Millisecond + time.Duration(seq%5)*5*time.Millisecond
}

func sleepCtx(r *http.Request, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-r.Context().Done():
		return false
	}
}

func (s *loyaltyServer) handleMode(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	mode := q.Get("mode")
	if mode != "" && mode != "normal" && mode != "hang" && mode != "error503" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown mode"})
		return
	}
	rate, _ := strconv.Atoi(q.Get("rate"))
	version, _ := strconv.Atoi(q.Get("version"))
	s.cfg.set(mode, rate, version)

	curMode, curRate, curVer := s.cfg.get()
	log.Printf("mode=%s rate=%d version=%d", curMode, curRate, curVer)
	writeJSON(w, http.StatusOK, map[string]any{
		"mode":    curMode,
		"rate":    curRate,
		"version": curVer,
	})
}

func (s *loyaltyServer) handleStats(w http.ResponseWriter, _ *http.Request) {
	mode, rate, version := s.cfg.get()
	writeJSON(w, http.StatusOK, map[string]any{
		"requests":  s.requests.Load(),
		"succeeded": s.succeeded.Load(),
		"errors":    s.errors.Load(),
		"canceled":  s.canceled.Load(),
		"in_flight": s.inFlight.Load(),
		"mode":      mode,
		"rate":      rate,
		"version":   version,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func main() {
	s := newLoyaltyServer()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /bonus", s.handleBonus)
	mux.HandleFunc("POST /internal/mode", s.handleMode)
	mux.HandleFunc("GET /internal/stats", s.handleStats)

	log.Println("loyalty слушает :9090")
	log.Fatal(http.ListenAndServe("127.0.0.1:9090", mux))
}
