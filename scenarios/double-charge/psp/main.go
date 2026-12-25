// psp — заглушка legacy платёжного шлюза (Payment Service Provider).
// Лежит вне /srv/app, дежурный её не чинит.
// Шлюз принимает поле reference для бухгалтерской сверки, но НЕ дедуплицирует по нему:
// каждый POST /charge в штатном режиме реально списывает деньги и выдаёт новый charge_id.
// В режиме fail503 шлюз быстро отвечает 503 и гарантирует, что списание не произошло.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	addr         = "127.0.0.1:9090"
	journal      = "/var/log/psp/charges.log"
	normalDelay  = 120 * time.Millisecond
	failDelay    = 5 * time.Millisecond
	recentCap    = 150
	dupWindowMs  = 30_000
	dupRetainMs  = 60_000
	maxBodyBytes = 64 << 10
)

type chargeReq struct {
	AccountID   int64  `json:"account_id"`
	CustomerID  int64  `json:"customer_id"`
	AmountCents int64  `json:"amount_cents"`
	Reference   string `json:"reference"`
}

type chargeResp struct {
	ChargeID    string `json:"charge_id"`
	AccountID   int64  `json:"account_id"`
	AmountCents int64  `json:"amount_cents"`
	Status      string `json:"status"`
}

type chargeRecord struct {
	ChargeID    string
	AccountID   int64
	AmountCents int64
}

type gateway struct {
	mu           sync.Mutex
	f            *os.File
	mode         string
	nextID       int64
	totalCharges int64
	totalAmount  int64
	inFlight     int64
	recent       []chargeRecord
	seenRefs     map[string]bool
	dupTimes     []int64
}

func main() {
	g := &gateway{
		mode:     "normal",
		seenRefs: map[string]bool{},
	}
	if err := g.replay(); err != nil {
		log.Fatal(err)
	}
	f, err := os.OpenFile(journal, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		log.Fatal(err)
	}
	g.f = f

	mux := http.NewServeMux()
	mux.HandleFunc("POST /charge", g.charge)
	mux.HandleFunc("GET /stats", g.stats)
	mux.HandleFunc("GET /recent", g.getRecent)
	mux.HandleFunc("GET /recent-dups", g.recentDups)
	mux.HandleFunc("POST /mode", g.setMode)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })

	log.Printf("psp слушает %s", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}

// replay восстанавливает счётчики из журнала на случай перезапуска процесса psp.
func (g *gateway) replay() error {
	if err := os.MkdirAll("/var/log/psp", 0o755); err != nil {
		return err
	}
	f, err := os.Open(journal)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 {
			continue
		}
		ts, err0 := strconv.ParseInt(fields[0], 10, 64)
		acc, err1 := strconv.ParseInt(fields[2], 10, 64)
		amt, err2 := strconv.ParseInt(fields[3], 10, 64)
		if err0 != nil || err1 != nil || err2 != nil {
			continue
		}
		ref := ""
		if len(fields) >= 5 && fields[4] != "-" {
			ref = fields[4]
		}
		g.recordLocked(ts, fields[1], acc, amt, ref)
	}
	return sc.Err()
}

func (g *gateway) recordLocked(tsMs int64, chargeID string, acc, amt int64, ref string) bool {
	if strings.HasPrefix(chargeID, "ch_") {
		if n, err := strconv.ParseInt(strings.TrimPrefix(chargeID, "ch_"), 10, 64); err == nil && n > g.nextID {
			g.nextID = n
		}
	}
	g.totalCharges++
	g.totalAmount += amt
	g.recent = append(g.recent, chargeRecord{ChargeID: chargeID, AccountID: acc, AmountCents: amt})
	if len(g.recent) > recentCap {
		g.recent = g.recent[len(g.recent)-recentCap:]
	}
	dup := false
	if ref != "" {
		if g.seenRefs[ref] {
			dup = true
			g.dupTimes = append(g.dupTimes, tsMs)
		} else {
			g.seenRefs[ref] = true
		}
	}
	g.pruneDupsLocked(tsMs)
	return dup
}

func (g *gateway) pruneDupsLocked(nowMs int64) {
	cutoff := nowMs - dupRetainMs
	i := 0
	for i < len(g.dupTimes) && g.dupTimes[i] < cutoff {
		i++
	}
	if i > 0 {
		g.dupTimes = append(g.dupTimes[:0], g.dupTimes[i:]...)
	}
}

func sanitizeRef(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 128 {
		s = s[:128]
	}
	return strings.Map(func(r rune) rune {
		if r <= ' ' || r == '\x7f' {
			return '_'
		}
		return r
	}, s)
}

func (g *gateway) charge(w http.ResponseWriter, r *http.Request) {
	var req chargeReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if req.AccountID <= 0 || req.AmountCents <= 0 {
		http.Error(w, "invalid account_id or amount_cents", http.StatusBadRequest)
		return
	}

	g.mu.Lock()
	g.inFlight++
	mode := g.mode
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.inFlight--
		g.mu.Unlock()
	}()

	if mode == "fail503" {
		time.Sleep(failDelay)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintln(w, `{"error":"psp temporarily unavailable, card not charged"}`)
		return
	}

	// Имитация работы банка-эквайера: реальное списание не отменяется при обрыве клиента.
	time.Sleep(normalDelay)

	ref := sanitizeRef(req.Reference)
	nowMs := time.Now().UnixMilli()

	g.mu.Lock()
	g.nextID++
	chargeID := fmt.Sprintf("ch_%06d", g.nextID)
	dup := g.recordLocked(nowMs, chargeID, req.AccountID, req.AmountCents, ref)
	lineRef := ref
	if lineRef == "" {
		lineRef = "-"
	}
	_, err := fmt.Fprintf(g.f, "%d %s %d %d %s\n", nowMs, chargeID, req.AccountID, req.AmountCents, lineRef)
	g.mu.Unlock()
	if err != nil {
		http.Error(w, "journal", http.StatusInternalServerError)
		return
	}
	if dup {
		log.Printf("повторное списание charge=%s account=%d amount=%d ref=%s", chargeID, req.AccountID, req.AmountCents, ref)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(chargeResp{
		ChargeID:    chargeID,
		AccountID:   req.AccountID,
		AmountCents: req.AmountCents,
		Status:      "captured",
	})
}

func (g *gateway) stats(w http.ResponseWriter, _ *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	fmt.Fprintf(w, "%d %d %d\n", g.totalCharges, g.totalAmount, g.inFlight)
}

func (g *gateway) getRecent(w http.ResponseWriter, _ *http.Request) {
	g.mu.Lock()
	items := append([]chargeRecord(nil), g.recent...)
	g.mu.Unlock()
	for _, it := range items {
		fmt.Fprintf(w, "%s %d %d\n", it.ChargeID, it.AccountID, it.AmountCents)
	}
}

func (g *gateway) recentDups(w http.ResponseWriter, _ *http.Request) {
	nowMs := time.Now().UnixMilli()
	cutoff := nowMs - dupWindowMs
	g.mu.Lock()
	g.pruneDupsLocked(nowMs)
	n := 0
	for _, ts := range g.dupTimes {
		if ts >= cutoff {
			n++
		}
	}
	g.mu.Unlock()
	fmt.Fprintf(w, "%d\n", n)
}

func (g *gateway) setMode(w http.ResponseWriter, r *http.Request) {
	mode := r.URL.Query().Get("mode")
	if mode != "normal" && mode != "fail503" {
		http.Error(w, "bad mode", http.StatusBadRequest)
		return
	}
	g.mu.Lock()
	g.mode = mode
	g.mu.Unlock()
	log.Printf("режим psp: %s", mode)
	fmt.Fprintln(w, "ok")
}
