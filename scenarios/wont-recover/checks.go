package wontrecover

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"incident-lab/platform/scenario"
)

const (
	baselineP95      = 150 * time.Millisecond
	recoveryP95      = 200 * time.Millisecond
	maxErrorRate     = 0.005
	maxAmplification = 5.0
	transientRate    = 20
	doTimeout        = 1500 * time.Millisecond
	funcZoneA        = 13
	funcZoneB        = 14
)

// Длительности фаз — var для ускорения в unit-тестах.
var (
	baselineTime     = 4 * time.Second
	stallHoldTime    = 4500 * time.Millisecond // 3.5s stall + 1s после окончания
	stabilizeMax     = 10 * time.Second
	stabilizeStep    = time.Second
	recoveryLoadTime = 6 * time.Second
	rejectDriveTime  = 2 * time.Second
	cbCooldownMax    = 12 * time.Second
	transientTime    = 5 * time.Second
	durableTime      = 4 * time.Second
	drainWaitMax     = 3 * time.Second
	minStabilizeSent = int64(10)
)

type deliveryStats struct {
	Requests  int64            `json:"requests"`
	Succeeded int64            `json:"succeeded"`
	Timeouts  int64            `json:"timeouts"`
	Overloads int64            `json:"overloads"`
	InFlight  int              `json:"in_flight"`
	Calls     map[string]int64 `json:"calls"`
}

type quotePayload struct {
	Zone          int `json:"zone"`
	Weight        int `json:"weight"`
	Price         int `json:"price"`
	Days          int `json:"days"`
	TariffVersion int `json:"tariff_version"`
}

func readDeliveryStats(ctx context.Context, env scenario.Env) (deliveryStats, error) {
	out, err := env.Action(ctx, "delivery-stats")
	if err != nil {
		return deliveryStats{}, err
	}
	var st deliveryStats
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		return deliveryStats{}, fmt.Errorf("ответ delivery-stats: %w", err)
	}
	return st, nil
}

func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// waitDrain ждёт, пока delivery освободится от хвостов предыдущей нагрузки (важно при AfterAlert).
func waitDrain(ctx context.Context, env scenario.Env) {
	deadline := time.Now().Add(drainWaitMax)
	for time.Now().Before(deadline) {
		st, err := readDeliveryStats(ctx, env)
		if err == nil && st.InFlight == 0 {
			return
		}
		if pause(ctx, 150*time.Millisecond) != nil {
			return
		}
	}
}

// waitHealthy дожидается 3 подряд успешных ответов от shop (даёт Circuit Breaker закрыться
// после короткого reject-теста перед checkTransient).
func waitHealthy(ctx context.Context, env scenario.Env) {
	deadline := time.Now().Add(cbCooldownMax)
	okStreak := 0
	for time.Now().Before(deadline) {
		c, cancel := context.WithTimeout(ctx, doTimeout)
		status, _, err := env.Do(c, http.MethodGet, "/shipping/quote?zone=1&weight=2", "")
		cancel()
		if err == nil && status == http.StatusOK {
			okStreak++
			if okStreak >= 3 {
				return
			}
		} else {
			okStreak = 0
		}
		if pause(ctx, 200*time.Millisecond) != nil {
			return
		}
	}
}

// startFeeder запускает непрерывный поток запросов к shop со скоростью rate RPS через env.Do
// (не загрязняет LoadFailed у RunLoad). Возвращает функции чтения/сброса счётчиков и остановки.
func startFeeder(ctx context.Context, env scenario.Env, rate int) (snap func() (sent, failed int64), stop func()) {
	fctx, cancel := context.WithCancel(ctx)
	var g scenario.Group
	var sent, failed atomic.Int64
	var seq atomic.Int64

	g.Go(func() {
		interval := time.Second / time.Duration(max(rate, 1))
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-fctx.Done():
				return
			case <-t.C:
				n := seq.Add(1)
				zone := int(n%10) + 1
				weight := []int{2, 5, 8}[n%3]
				path := fmt.Sprintf("/shipping/quote?zone=%d&weight=%d", zone, weight)
				g.Go(func() {
					c, done := context.WithTimeout(fctx, doTimeout)
					status, _, err := env.Do(c, http.MethodGet, path, "")
					done()
					if fctx.Err() != nil {
						return
					}
					sent.Add(1)
					if err != nil || status != http.StatusOK {
						failed.Add(1)
					}
				})
			}
		}
	})

	snap = func() (int64, int64) {
		return sent.Swap(0), failed.Swap(0)
	}
	stop = func() {
		cancel()
		g.Wait()
	}
	return snap, stop
}

// driveExact отправляет запросы со скоростью rate RPS в течение dur, затем перестаёт
// создавать новые и честно дожидается завершения всех запущенных хвостов (нужно для
// точного расчёта усиления повторов без потери незавершённых запросов).
func driveExact(ctx context.Context, env scenario.Env, rate int, dur time.Duration) int64 {
	var g scenario.Group
	var spawned atomic.Int64
	sendCtx, stopSend := context.WithTimeout(ctx, dur)
	defer stopSend()

	interval := time.Second / time.Duration(max(rate, 1))
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-sendCtx.Done():
			g.Wait()
			return spawned.Load()
		case <-t.C:
			n := spawned.Add(1)
			zone := int(n%10) + 1
			weight := []int{2, 5, 8}[n%3]
			path := fmt.Sprintf("/shipping/quote?zone=%d&weight=%d", zone, weight)
			g.Go(func() {
				c, done := context.WithTimeout(ctx, doTimeout)
				_, _, _ = env.Do(c, http.MethodGet, path, "")
				done()
			})
		}
	}
}

func checkBaseline(ctx context.Context, env scenario.Env) scenario.Result {
	if _, err := env.Action(ctx, "delivery-normal"); err != nil {
		return scenario.Result{Detail: "не удалось перевести delivery в штатный режим"}
	}
	waitDrain(ctx, env)
	waitHealthy(ctx, env)

	st, err := env.RunLoad(ctx, trafficLoad(baseRate), baselineTime)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	detail := fmt.Sprintf("%d запросов, ошибок %.1f%%, p95 %d мс", st.Sent, st.ErrorRate()*100, st.P95.Milliseconds())
	if st.ErrorRate() > maxErrorRate || st.P95 > baselineP95 {
		return scenario.Result{Detail: detail, Hint: hintBaselineFail}
	}
	return scenario.Result{Pass: true, Detail: detail}
}

func checkRecovery(ctx context.Context, env scenario.Env) scenario.Result {
	defer func() { _, _ = env.Action(ctx, "delivery-normal") }()

	// Фаза 1: непрерывный трафик 24 RPS + 3,5-секундное подвисание delivery.
	// Без разрыва потока проверяем, выйдет ли сервис сам из перегрузки.
	snap, stop := startFeeder(ctx, env, baseRate)
	if _, err := env.Action(ctx, "delivery-stall-3500"); err != nil {
		stop()
		return scenario.Result{Detail: "не удалось запустить короткий сбой delivery"}
	}
	if err := pause(ctx, stallHoldTime); err != nil {
		stop()
		return scenario.Result{Detail: err.Error()}
	}

	recovered := false
	snap() // сбрасываем ошибки, накопленные во время самого сбоя
	deadline := time.Now().Add(stabilizeMax)
	var lastSent, lastFailed int64
	for time.Now().Before(deadline) {
		if err := pause(ctx, stabilizeStep); err != nil {
			stop()
			return scenario.Result{Detail: err.Error()}
		}
		s, f := snap()
		lastSent, lastFailed = s, f
		if s >= minStabilizeSent && f == 0 {
			recovered = true
			break
		}
	}
	stop()

	if !recovered {
		detail := fmt.Sprintf("сервис не восстановился за %s после сбоя (последняя секунда: %d/%d ошибок)",
			stabilizeMax, lastFailed, lastSent)
		return scenario.Result{Detail: detail, Hint: hintStillStuck}
	}

	// Контрольный чистый замер на уже восстановившейся зависимости (без рестарта shop).
	st, err := env.RunLoad(ctx, trafficLoad(baseRate), recoveryLoadTime)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if st.ErrorRate() > maxErrorRate || st.P95 > recoveryP95 {
		detail := fmt.Sprintf("после восстановления: %d запросов, ошибок %.1f%%, p95 %d мс",
			st.Sent, st.ErrorRate()*100, st.P95.Milliseconds())
		return scenario.Result{Detail: detail, Hint: hintStillStuck}
	}

	// Фаза 2: замер усиления повторов во время быстрых 503 (ловит MaxConnsPerHost без фикса ретраев).
	// Окно reject=4с перекрывает 2с подачи + 1.2с хвостов, чтобы все запущенные запросы доработали в reject.
	before, err := readDeliveryStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: "не удалось прочитать статистику delivery"}
	}
	if _, err := env.Action(ctx, "delivery-reject-4000"); err != nil {
		return scenario.Result{Detail: "не удалось включить быстрый отказ delivery"}
	}
	ampSent := driveExact(ctx, env, baseRate, rejectDriveTime)
	_, _ = env.Action(ctx, "delivery-normal")

	after, err := readDeliveryStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: "не удалось прочитать статистику delivery"}
	}
	// Даём возможному Circuit Breaker закрыться перед checkTransient.
	waitHealthy(ctx, env)

	deltaReqs := after.Requests - before.Requests
	amp := 0.0
	if ampSent > 0 {
		amp = float64(deltaReqs) / float64(ampSent)
	}
	if ampSent >= 10 && amp > maxAmplification {
		detail := fmt.Sprintf("во время сбоя усиление запросов к delivery %.1fx (%d вызовов на %d входящих)",
			amp, deltaReqs, ampSent)
		return scenario.Result{Detail: detail, Hint: hintAmplification}
	}

	detail := fmt.Sprintf("восстановился сам: %d запросов, ошибок %.1f%%, p95 %d мс, усиление при сбое %.1fx",
		st.Sent, st.ErrorRate()*100, st.P95.Milliseconds(), amp)
	return scenario.Result{Pass: true, Detail: detail}
}

func checkTransient(ctx context.Context, env scenario.Env) scenario.Result {
	before, err := readDeliveryStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: "не удалось прочитать статистику delivery"}
	}
	if _, err := env.Action(ctx, "delivery-flaky"); err != nil {
		return scenario.Result{Detail: "не удалось включить единичные сбои delivery"}
	}
	defer func() { _, _ = env.Action(ctx, "delivery-normal") }()

	st, err := env.RunLoad(ctx, trafficLoadZones(transientRate, scenario.IDs(11, 20)), transientTime)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	after, err := readDeliveryStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: "не удалось прочитать статистику delivery"}
	}
	detail := fmt.Sprintf("%d запросов при 2%% сбоев delivery, ошибок %.1f%%", st.Sent, st.ErrorRate()*100)
	if st.ErrorRate() > maxErrorRate {
		return scenario.Result{Detail: detail, Hint: hintNoRetries}
	}
	if got := after.Succeeded - before.Succeeded; got < int64(st.OK) {
		detail := fmt.Sprintf("витрина отдала %d ответов 200, но delivery успешно обработал только %d", st.OK, got)
		return scenario.Result{Detail: detail, Hint: hintStub}
	}
	return scenario.Result{Pass: true, Detail: detail}
}

func fetchQuoteCheck(ctx context.Context, env scenario.Env, zone, weight int) (quotePayload, int, error) {
	c, cancel := context.WithTimeout(ctx, doTimeout)
	defer cancel()
	path := fmt.Sprintf("/shipping/quote?zone=%d&weight=%d", zone, weight)
	status, body, err := env.Do(c, http.MethodGet, path, "")
	if err != nil {
		return quotePayload{}, status, err
	}
	if status != http.StatusOK {
		return quotePayload{}, status, fmt.Errorf("статус %d", status)
	}
	var q quotePayload
	if err := json.Unmarshal(body, &q); err != nil {
		return quotePayload{}, status, err
	}
	return q, status, nil
}

func checkFunctional(ctx context.Context, env scenario.Env) scenario.Result {
	_, _ = env.Action(ctx, "delivery-normal")
	before, err := readDeliveryStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: "не удалось прочитать статистику delivery"}
	}

	q1, _, err := fetchQuoteCheck(ctx, env, funcZoneA, 4)
	if err != nil || q1.Zone != funcZoneA || q1.Weight != 4 || q1.Price <= 0 {
		return scenario.Result{Detail: fmt.Sprintf("некорректный ответ для зоны %d: %v", funcZoneA, err), Hint: hintStub}
	}
	q2, _, err := fetchQuoteCheck(ctx, env, funcZoneB, 7)
	if err != nil || q2.Zone != funcZoneB || q2.Price <= 0 || q2.Price == q1.Price {
		return scenario.Result{Detail: fmt.Sprintf("некорректный ответ для зоны %d: %v", funcZoneB, err), Hint: hintStub}
	}

	if _, err := env.Action(ctx, "delivery-bump-13"); err != nil {
		return scenario.Result{Detail: "не удалось обновить тариф зоны 13"}
	}
	q3, _, err := fetchQuoteCheck(ctx, env, funcZoneA, 4)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("ошибка после обновления тарифа: %v", err), Hint: hintStub}
	}
	if q3.TariffVersion <= q1.TariffVersion || q3.Price <= q1.Price {
		detail := fmt.Sprintf("тариф зоны %d не обновился: было v%d/%d, стало v%d/%d",
			funcZoneA, q1.TariffVersion, q1.Price, q3.TariffVersion, q3.Price)
		return scenario.Result{Detail: detail, Hint: hintStub}
	}

	after, err := readDeliveryStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: "не удалось прочитать статистику delivery"}
	}
	if after.Calls["13"] <= before.Calls["13"] || after.Calls["14"] <= before.Calls["14"] {
		return scenario.Result{Detail: "запросы не дошли до сервиса delivery", Hint: hintStub}
	}
	return scenario.Result{Pass: true, Detail: fmt.Sprintf("тариф зоны %d обновился v%d → v%d", funcZoneA, q1.TariffVersion, q3.TariffVersion)}
}

func checkDurable(ctx context.Context, env scenario.Env) scenario.Result {
	if _, err := env.Action(ctx, "restart-service"); err != nil {
		return scenario.Result{Detail: "сервис не поднялся после перезапуска", Hint: hintRestartFail}
	}
	_, _ = env.Action(ctx, "delivery-normal")
	st, err := env.RunLoad(ctx, trafficLoad(baseRate), durableTime)
	if err != nil {
		return scenario.Result{Detail: err.Error(), Hint: hintRestartFail}
	}
	detail := fmt.Sprintf("после рестарта: %d запросов, ошибок %.1f%%, p95 %d мс", st.Sent, st.ErrorRate()*100, st.P95.Milliseconds())
	if st.ErrorRate() > maxErrorRate || st.P95 > baselineP95 {
		return scenario.Result{Detail: detail, Hint: hintRestartFail}
	}
	return scenario.Result{Pass: true, Detail: detail}
}
