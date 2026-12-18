// delivery — внешний сервис расчёта тарифов доставки (чужая система, вне /srv/app).
// Имитирует Processor Sharing с внутренним таймаутом обработки (serverTimeout=200ms):
// пока одновременно в работе k < 20 запросов (work=10ms, мощность ~100 RPS), все
// запросы успевают завершиться. При k >= 20 время обработки превышает 200ms и принятые
// задачи сгорают по таймауту с 503 (goodput collapse), что воспроизводит метастабильный
// шторм повторов после короткого сбоя.
package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	addr          = "127.0.0.1:9090"
	numZones      = 20
	maxInFlight   = 45
	workPerReq    = 10 * time.Millisecond
	serverTimeout = 200 * time.Millisecond
)

type tariff struct {
	BasePrice int
	PerKg     int
	Days      int
	Version   int
}

type quoteResp struct {
	Zone          int `json:"zone"`
	Weight        int `json:"weight"`
	Price         int `json:"price"`
	Days          int `json:"days"`
	TariffVersion int `json:"tariff_version"`
}

type workTask struct {
	rem  float64 // остаток работы в наносекундах
	done chan struct{}
}

// processor имитирует Processor Sharing для <= maxInFlight активных задач без CPU-нагрузки.
// При stalled == true (короткий сбой/подвисание) прогресс задач заморожен до окончания окна.
type processor struct {
	maxInFlight int
	work        time.Duration

	mu         sync.Mutex
	active     []*workTask
	last       time.Time
	timer      *time.Timer
	stallUntil time.Time
}

func newProcessor(maxConc int, work time.Duration) *processor {
	return &processor{maxInFlight: maxConc, work: work}
}

func (p *processor) setStall(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	p.advanceLocked(now)
	if d <= 0 {
		p.stallUntil = time.Time{}
	} else {
		p.stallUntil = now.Add(d)
	}
	p.rescheduleLocked(now)
}

func (p *processor) advanceLocked(now time.Time) {
	k := len(p.active)
	if k == 0 {
		p.last = now
		return
	}
	// Если сбой-подвисание перекрывает интервал [p.last, now], прогресс идёт только вне окна.
	effStart := p.last
	if !p.stallUntil.IsZero() && now.Before(p.stallUntil) {
		p.last = now
		return
	}
	if !p.stallUntil.IsZero() && effStart.Before(p.stallUntil) {
		effStart = p.stallUntil
	}
	dt := float64(now.Sub(effStart))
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

func (p *processor) rescheduleLocked(now time.Time) {
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	k := len(p.active)
	if k == 0 {
		return
	}
	var wait time.Duration
	if !p.stallUntil.IsZero() && now.Before(p.stallUntil) {
		wait = p.stallUntil.Sub(now)
	} else {
		minRem := p.active[0].rem
		for _, t := range p.active[1:] {
			if t.rem < minRem {
				minRem = t.rem
			}
		}
		wait = time.Duration(minRem * float64(k))
	}
	if wait < time.Millisecond {
		wait = time.Millisecond
	}
	p.timer = time.AfterFunc(wait, p.onTick)
}

func (p *processor) onTick() {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	p.advanceLocked(now)
	p.rescheduleLocked(now)
}

type runOutcome int

const (
	outcomeOK runOutcome = iota
	outcomeOverloaded
	outcomeTimeout
	outcomeCanceled
)

// run выполняет единицу работы в режиме Processor Sharing с внутренним таймаутом serverTimeout.
func (p *processor) run(ctx context.Context) (runOutcome, int) {
	now := time.Now()
	p.mu.Lock()
	p.advanceLocked(now)
	if len(p.active) >= p.maxInFlight {
		inF := len(p.active)
		p.rescheduleLocked(now)
		p.mu.Unlock()
		return outcomeOverloaded, inF
	}
	task := &workTask{
		rem:  float64(p.work),
		done: make(chan struct{}),
	}
	p.active = append(p.active, task)
	inF := len(p.active)
	p.rescheduleLocked(now)
	p.mu.Unlock()

	deadline := time.NewTimer(serverTimeout)
	defer deadline.Stop()

	select {
	case <-task.done:
		return outcomeOK, inF
	case <-deadline.C:
		p.remove(task)
		return outcomeTimeout, p.inFlight()
	case <-ctx.Done():
		p.remove(task)
		return outcomeCanceled, p.inFlight()
	}
}

func (p *processor) remove(task *workTask) {
	p.mu.Lock()
	now := time.Now()
	p.advanceLocked(now)
	for i, t := range p.active {
		if t == task {
			p.active = append(p.active[:i], p.active[i+1:]...)
			break
		}
	}
	p.rescheduleLocked(now)
	p.mu.Unlock()
}

func (p *processor) inFlight() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.active)
}

type service struct {
	proc *processor

	mu          sync.Mutex
	tariffs     map[int]*tariff
	calls       map[string]int64
	requests    int64
	succeeded   int64
	timeouts    int64
	overloads   int64
	rejectUntil time.Time
	flakyEvery  int64
	flakySeq    int64
}

func newService() *service {
	s := &service{
		proc:    newProcessor(maxInFlight, workPerReq),
		tariffs: make(map[int]*tariff, numZones),
		calls:   make(map[string]int64, numZones),
	}
	for z := 1; z <= numZones; z++ {
		s.tariffs[z] = &tariff{
			BasePrice: 200 + z*40,
			PerKg:     50 + (z%5)*15,
			Days:      1 + (z % 6),
			Version:   1,
		}
	}
	return s
}

func (s *service) quote(w http.ResponseWriter, r *http.Request) {
	zone, err := strconv.Atoi(r.URL.Query().Get("zone"))
	if err != nil || zone < 1 || zone > numZones {
		writeError(w, http.StatusBadRequest, "bad zone")
		return
	}
	weight, err := strconv.Atoi(r.URL.Query().Get("weight"))
	if err != nil || weight < 1 || weight > 100 {
		writeError(w, http.StatusBadRequest, "bad weight")
		return
	}

	now := time.Now()
	s.mu.Lock()
	s.requests++
	rejecting := !s.rejectUntil.IsZero() && now.Before(s.rejectUntil)
	flakyHit := false
	if !rejecting && s.flakyEvery > 0 {
		s.flakySeq++
		if s.flakySeq%s.flakyEvery == 0 {
			flakyHit = true
		}
	}
	s.mu.Unlock()

	if rejecting {
		writeError(w, http.StatusServiceUnavailable, "delivery temporarily unavailable")
		return
	}
	if flakyHit {
		log.Printf("transient error GET /quote?zone=%d&weight=%d", zone, weight)
		writeError(w, http.StatusServiceUnavailable, "temporary backend error")
		return
	}

	outcome, inF := s.proc.run(r.Context())
	switch outcome {
	case outcomeOverloaded:
		s.mu.Lock()
		s.overloads++
		ov := s.overloads
		s.mu.Unlock()
		log.Printf("rejected GET /quote zone=%d: max concurrent requests (%d) reached (overloads=%d)", zone, maxInFlight, ov)
		writeError(w, http.StatusServiceUnavailable, "delivery overloaded")
		return
	case outcomeTimeout:
		s.mu.Lock()
		s.timeouts++
		to := s.timeouts
		s.mu.Unlock()
		log.Printf("timeout GET /quote zone=%d after %s (in_flight=%d timeouts=%d)", zone, serverTimeout, inF, to)
		writeError(w, http.StatusServiceUnavailable, "delivery processing timeout")
		return
	case outcomeCanceled:
		return
	}

	s.mu.Lock()
	s.succeeded++
	s.calls[strconv.Itoa(zone)]++
	t := *s.tariffs[zone]
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, quoteResp{
		Zone:          zone,
		Weight:        weight,
		Price:         t.BasePrice + t.PerKg*weight,
		Days:          t.Days,
		TariffVersion: t.Version,
	})
}

func (s *service) internalStats(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	callsCopy := make(map[string]int64, len(s.calls))
	for k, v := range s.calls {
		callsCopy[k] = v
	}
	resp := struct {
		Requests  int64            `json:"requests"`
		Succeeded int64            `json:"succeeded"`
		Timeouts  int64            `json:"timeouts"`
		Overloads int64            `json:"overloads"`
		InFlight  int              `json:"in_flight"`
		Calls     map[string]int64 `json:"calls"`
	}{
		Requests:  s.requests,
		Succeeded: s.succeeded,
		Timeouts:  s.timeouts,
		Overloads: s.overloads,
		InFlight:  s.proc.inFlight(),
		Calls:     callsCopy,
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, resp)
}

// internalFault управляет режимом сбоя:
//   - mode=normal — штатный режим (снимает stall, reject и flaky)
//   - mode=stall&ms=3500 — замораживает обработку на ms (имитирует краткое подвисание)
//   - mode=reject&ms=2000 — мгновенные 503 на ms (для замера усиления ретраев)
//   - mode=flaky&every=50 — детерминированный 503 на каждый N-й запрос (единичные сбои)
func (s *service) internalFault(w http.ResponseWriter, r *http.Request) {
	mode := r.URL.Query().Get("mode")
	ms, _ := strconv.Atoi(r.URL.Query().Get("ms"))
	every, _ := strconv.Atoi(r.URL.Query().Get("every"))

	switch mode {
	case "normal":
		s.proc.setStall(0)
		s.mu.Lock()
		s.rejectUntil = time.Time{}
		s.flakyEvery = 0
		s.flakySeq = 0
		s.mu.Unlock()
		log.Printf("fault mode=normal")
	case "stall":
		if ms <= 0 {
			ms = 3500
		}
		d := time.Duration(ms) * time.Millisecond
		s.mu.Lock()
		s.rejectUntil = time.Time{}
		s.flakyEvery = 0
		s.mu.Unlock()
		s.proc.setStall(d)
		log.Printf("brief stall started for %s (database failover simulation)", d)
		time.AfterFunc(d, func() {
			log.Printf("brief stall ended, service back to normal capacity")
		})
	case "reject":
		if ms <= 0 {
			ms = 2000
		}
		d := time.Duration(ms) * time.Millisecond
		s.proc.setStall(0)
		s.mu.Lock()
		s.rejectUntil = time.Now().Add(d)
		s.flakyEvery = 0
		s.mu.Unlock()
		log.Printf("fault mode=reject for %s", d)
	case "flaky":
		if every <= 0 {
			every = 50
		}
		s.proc.setStall(0)
		s.mu.Lock()
		s.rejectUntil = time.Time{}
		s.flakyEvery = int64(every)
		s.flakySeq = 0
		s.mu.Unlock()
		log.Printf("fault mode=flaky every=%d", every)
	default:
		writeError(w, http.StatusBadRequest, "unknown mode")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"mode": mode})
}

// bumpTariff меняет версию и цену зоны напрямую в delivery (в обход shop).
func (s *service) bumpTariff(w http.ResponseWriter, r *http.Request) {
	zone, err := strconv.Atoi(r.URL.Query().Get("zone"))
	if err != nil || zone < 1 || zone > numZones {
		writeError(w, http.StatusBadRequest, "bad zone")
		return
	}
	s.mu.Lock()
	t := s.tariffs[zone]
	t.Version++
	t.BasePrice += 150
	cp := *t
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
	mux.HandleFunc("GET /quote", s.quote)
	mux.HandleFunc("GET /internal/stats", s.internalStats)
	mux.HandleFunc("POST /internal/fault", s.internalFault)
	mux.HandleFunc("POST /internal/bump", s.bumpTariff)

	log.Printf("delivery слушает %s (maxInFlight=%d, work=%s, timeout=%s)", addr, maxInFlight, workPerReq, serverTimeout)
	log.Fatal(http.ListenAndServe(addr, mux))
}
