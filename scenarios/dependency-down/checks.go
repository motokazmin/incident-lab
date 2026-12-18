package dependencydown

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"incident-lab/platform/scenario"
)

const (
	baselineP95     = 150 * time.Millisecond
	outageP95       = 80 * time.Millisecond
	maxErrorRate    = 0.005
	minLoyaltyRatio = 0.95
	maxOutageRatio  = 0.15
	warmupRate      = 30
	outageRate      = 50
	fastOutageRate  = 40
	doTimeout       = 1500 * time.Millisecond
	healthyStreak   = 5
)

// Длительности фаз — var для ускорения в unit-тестах.
var (
	baselineTime     = 4 * time.Second
	slowWarmupTime   = 4 * time.Second
	slowMeasureTime  = 6 * time.Second
	fastWarmupTime   = 3 * time.Second
	fastMeasureTime  = 5 * time.Second
	recoveryLoadTime = 3 * time.Second
	durableTime      = 3 * time.Second
	healthyWaitMax   = 20 * time.Second
	recoveryWaitMax  = 20 * time.Second
	pollStep         = 150 * time.Millisecond
	drainWaitMax     = 3 * time.Second
)

type loyaltyStats struct {
	Requests  int64  `json:"requests"`
	Succeeded int64  `json:"succeeded"`
	Errors    int64  `json:"errors"`
	Canceled  int64  `json:"canceled"`
	InFlight  int64  `json:"in_flight"`
	Mode      string `json:"mode"`
	Rate      int    `json:"rate"`
	Version   int    `json:"version"`
}

type productPayload struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Price       int    `json:"price"`
	BonusPoints int    `json:"bonus_points"`
}

type orderPayload struct {
	OrderID     int64 `json:"order_id"`
	ProductID   int   `json:"product_id"`
	Qty         int   `json:"qty"`
	Total       int   `json:"total"`
	BonusPoints int   `json:"bonus_points"`
}

func productPrice(id int) int { return 800 + id*200 }

func readLoyaltyStats(ctx context.Context, env scenario.Env) (loyaltyStats, error) {
	out, err := env.Action(ctx, "loyalty-stats")
	if err != nil {
		return loyaltyStats{}, err
	}
	var st loyaltyStats
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		return loyaltyStats{}, fmt.Errorf("ответ loyalty-stats: %w", err)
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

// waitDrain ждёт, пока loyalty освободится от хвостов предыдущей нагрузки.
func waitDrain(ctx context.Context, env scenario.Env) {
	deadline := time.Now().Add(drainWaitMax)
	for time.Now().Before(deadline) {
		st, err := readLoyaltyStats(ctx, env)
		if err == nil && st.InFlight == 0 {
			return
		}
		if pause(ctx, 150*time.Millisecond) != nil {
			return
		}
	}
}

// checkControlPair выполняет контрольные GET /products/{id} и POST /orders.
// Если expectedRate > 0, проверяет точное совпадение bonus_points с expectedRate%.
// Если expectedRate == 0 (режим деградации), проверяет корректность основных полей и bonus_points >= 0.
func checkControlPair(ctx context.Context, env scenario.Env, id, expectedRate int) (coreOK bool, bonusOK bool, detail string) {
	price := productPrice(id)
	qty := 2
	total := price * qty

	c1, cancel1 := context.WithTimeout(ctx, doTimeout)
	status1, body1, err1 := env.Do(c1, http.MethodGet, fmt.Sprintf("/products/%d", id), "")
	cancel1()
	if err1 != nil {
		return false, false, fmt.Sprintf("GET /products/%d: %v", id, err1)
	}
	if status1 != http.StatusOK {
		return false, false, fmt.Sprintf("GET /products/%d: HTTP %d", id, status1)
	}
	var p productPayload
	if err := json.Unmarshal(body1, &p); err != nil {
		return false, false, fmt.Sprintf("GET /products/%d: не JSON (%v)", id, err)
	}
	if p.ID != id || p.Price != price || p.BonusPoints < 0 {
		return false, false, fmt.Sprintf("GET /products/%d: неожиданный ответ id=%d price=%d bonus=%d", id, p.ID, p.Price, p.BonusPoints)
	}

	c2, cancel2 := context.WithTimeout(ctx, doTimeout)
	orderBody := fmt.Sprintf(`{"product_id":%d,"qty":%d}`, id, qty)
	status2, body2, err2 := env.Do(c2, http.MethodPost, "/orders", orderBody)
	cancel2()
	if err2 != nil {
		return false, false, fmt.Sprintf("POST /orders: %v", err2)
	}
	if status2 != http.StatusOK && status2 != http.StatusCreated {
		return false, false, fmt.Sprintf("POST /orders: HTTP %d", status2)
	}
	var o orderPayload
	if err := json.Unmarshal(body2, &o); err != nil {
		return false, false, fmt.Sprintf("POST /orders: не JSON (%v)", err)
	}
	if o.OrderID <= 0 || o.ProductID != id || o.Total != total || o.BonusPoints < 0 {
		return false, false, fmt.Sprintf("POST /orders: неожиданный ответ order_id=%d product_id=%d total=%d bonus=%d", o.OrderID, o.ProductID, o.Total, o.BonusPoints)
	}

	if expectedRate == 0 {
		return true, true, ""
	}
	wantP := price * expectedRate / 100
	wantO := total * expectedRate / 100
	if p.BonusPoints != wantP {
		return true, false, fmt.Sprintf("GET /products/%d: bonus_points=%d, ожидалось %d (%d%%)", id, p.BonusPoints, wantP, expectedRate)
	}
	if o.BonusPoints != wantO {
		return true, false, fmt.Sprintf("POST /orders: bonus_points=%d, ожидалось %d (%d%%)", o.BonusPoints, wantO, expectedRate)
	}
	return true, true, ""
}

// waitHealthyWithBonus ждёт healthyStreak подряд пар (GET + POST) с актуальными бонусами.
func waitHealthyWithBonus(ctx context.Context, env scenario.Env, id, expectedRate int, maxWait time.Duration) (ok, sawCoreOnly bool, lastDetail string) {
	deadline := time.Now().Add(maxWait)
	streak := 0
	for time.Now().Before(deadline) {
		coreOK, bonusOK, detail := checkControlPair(ctx, env, id, expectedRate)
		if coreOK && bonusOK {
			streak++
			if streak >= healthyStreak {
				return true, false, ""
			}
		} else {
			streak = 0
			lastDetail = detail
			if coreOK && !bonusOK {
				sawCoreOnly = true
			}
		}
		if pause(ctx, pollStep) != nil {
			break
		}
	}
	return false, sawCoreOnly, lastDetail
}

// checkBaseline — при здоровом loyalty обе ручки быстрые, без ошибок и ходят в loyalty.
func checkBaseline(ctx context.Context, env scenario.Env) scenario.Result {
	if _, err := env.Action(ctx, "loyalty-normal"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("loyalty-normal: %v", err)}
	}
	waitDrain(ctx, env)

	stPreWait, _ := readLoyaltyStats(ctx, env)
	ok, sawCoreOnly, lastDetail := waitHealthyWithBonus(ctx, env, 7, 5, healthyWaitMax)
	if !ok {
		hint := hintBaselineFail
		if sawCoreOnly {
			stPostWait, err := readLoyaltyStats(ctx, env)
			if err == nil && stPostWait.Canceled > stPreWait.Canceled {
				hint = hintTimeoutTooShort
			} else {
				hint = hintStub
			}
		}
		return scenario.Result{
			Detail: fmt.Sprintf("не дождались штатных ответов с бонусами 5%%: %s", lastDetail),
			Hint:   hint,
		}
	}

	// Проверяем, что ОБА контрольных эндпоинта реально доходят до loyalty.
	stBefore, err := readLoyaltyStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	coreOK, bonusOK, detail := checkControlPair(ctx, env, 7, 5)
	stAfter, err := readLoyaltyStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if !coreOK || !bonusOK {
		hint := hintBaselineFail
		if coreOK {
			if stAfter.Canceled > stBefore.Canceled {
				hint = hintTimeoutTooShort
			} else {
				hint = hintStub
			}
		}
		return scenario.Result{Detail: detail, Hint: hint}
	}
	if stAfter.Succeeded-stBefore.Succeeded < 2 {
		hint := hintStub
		if stAfter.Canceled > stBefore.Canceled {
			hint = hintTimeoutTooShort
		}
		return scenario.Result{
			Detail: fmt.Sprintf("на контрольной паре (GET+POST) в loyalty прошло %d успешных вызовов вместо 2", stAfter.Succeeded-stBefore.Succeeded),
			Hint:   hint,
		}
	}

	// Нагрузочный замер в штатном режиме.
	st0, err := readLoyaltyStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	st, err := env.RunLoad(ctx, trafficLoad(baseRate), baselineTime)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("нагрузка: %v", err), Hint: hintBaselineFail}
	}
	st1, err := readLoyaltyStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	if st.ErrorRate() > maxErrorRate || st.P95 > baselineP95 {
		return scenario.Result{
			Detail: fmt.Sprintf("ошибок %.1f%% (%d/%d), p95 %s при пороге %s",
				st.ErrorRate()*100, st.Failed, st.Sent, st.P95.Round(time.Millisecond), baselineP95),
			Hint: hintBaselineFail,
		}
	}

	dSucc := st1.Succeeded - st0.Succeeded
	dCanc := st1.Canceled - st0.Canceled
	dErr := st1.Errors - st0.Errors
	minSucc := int64(float64(st.OK) * minLoyaltyRatio)
	if dSucc < minSucc {
		if dCanc > 0 {
			return scenario.Result{
				Detail: fmt.Sprintf("до здорового loyalty успешно дошло %d из %d запросов (отменено по таймауту %d)",
					dSucc, st.OK, dCanc),
				Hint: hintTimeoutTooShort,
			}
		}
		if dErr > 0 {
			return scenario.Result{
				Detail: fmt.Sprintf("до здорового loyalty успешно дошло %d из %d запросов (ошибок %d)",
					dSucc, st.OK, dErr),
				Hint: hintBaselineFail,
			}
		}
		return scenario.Result{
			Detail: fmt.Sprintf("в штатном режиме до loyalty дошло только %d из %d запросов (минимум %.0f%%)",
				dSucc, st.OK, minLoyaltyRatio*100),
			Hint: hintStub,
		}
	}

	return scenario.Result{
		Pass: true,
		Detail: fmt.Sprintf("ошибок %.1f%% (%d/%d), p95 %s, в loyalty %d успешных",
			st.ErrorRate()*100, st.Failed, st.Sent, st.P95.Round(time.Millisecond), dSucc),
	}
}

// checkSlowOutage — при зависании loyalty магазин деградирует без ошибок, остаётся быстрым
// и снимает нагрузку с зависимости (circuit breaker разомкнут).
func checkSlowOutage(ctx context.Context, env scenario.Env) scenario.Result {
	if _, err := env.Action(ctx, "loyalty-hang"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("loyalty-hang: %v", err)}
	}

	warm, err := env.RunLoad(ctx, trafficLoad(warmupRate), slowWarmupTime)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("разогрев: %v", err), Hint: hintNoDegradation}
	}
	if warm.ErrorRate() > maxErrorRate {
		return scenario.Result{
			Detail: fmt.Sprintf("при зависании loyalty магазин вернул %.1f%% ошибок (%d/%d)",
				warm.ErrorRate()*100, warm.Failed, warm.Sent),
			Hint: hintNoDegradation,
		}
	}

	st1, err := readLoyaltyStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	st, err := env.RunLoad(ctx, trafficLoad(outageRate), slowMeasureTime)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("замер при зависании: %v", err), Hint: hintNoDegradation}
	}
	st2, err := readLoyaltyStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	if st.ErrorRate() > maxErrorRate {
		return scenario.Result{
			Detail: fmt.Sprintf("при зависании loyalty ошибок %.1f%% (%d/%d)",
				st.ErrorRate()*100, st.Failed, st.Sent),
			Hint: hintNoDegradation,
		}
	}
	if st.P95 > outageP95 {
		return scenario.Result{
			Detail: fmt.Sprintf("при зависании loyalty p95 %s (порог %s), в loyalty ушло %d/%d запросов",
				st.P95.Round(time.Millisecond), outageP95, st2.Requests-st1.Requests, st.Sent),
			Hint: hintNoBreakerSlow,
		}
	}

	dReqs := st2.Requests - st1.Requests
	ratio := float64(dReqs) / float64(max(st.Sent, 1))
	if ratio > maxOutageRatio {
		return scenario.Result{
			Detail: fmt.Sprintf("при зависании в loyalty продолжает уходить %.0f%% трафика (%d из %d, порог %.0f%%)",
				ratio*100, dReqs, st.Sent, maxOutageRatio*100),
			Hint: hintNoBreakerLoad,
		}
	}

	if coreOK, _, detail := checkControlPair(ctx, env, 7, 0); !coreOK {
		return scenario.Result{Detail: detail, Hint: hintDegradedBroken}
	}

	return scenario.Result{
		Pass: true,
		Detail: fmt.Sprintf("ошибок %.1f%%, p95 %s, в loyalty ушло %.1f%% (%d/%d)",
			st.ErrorRate()*100, st.P95.Round(time.Millisecond), ratio*100, dReqs, st.Sent),
	}
}

// checkRecovery — после возвращения loyalty с новой ставкой 10% размыкатель сам закрывается,
// и обе ручки возвращают обновлённые бонусы.
func checkRecovery(ctx context.Context, env scenario.Env) scenario.Result {
	if _, err := env.Action(ctx, "loyalty-promo-10"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("loyalty-promo-10: %v", err)}
	}
	waitDrain(ctx, env)

	start := time.Now()
	ok, _, lastDetail := waitHealthyWithBonus(ctx, env, 17, 10, recoveryWaitMax)
	if !ok {
		return scenario.Result{
			Detail: fmt.Sprintf("за %s после восстановления бонусы 10%% не вернулись: %s",
				recoveryWaitMax, lastDetail),
			Hint: hintNoRecovery,
		}
	}
	recoveredIn := time.Since(start).Round(100 * time.Millisecond)

	st0, err := readLoyaltyStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	st, err := env.RunLoad(ctx, trafficLoad(baseRate), recoveryLoadTime)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("нагрузка после восстановления: %v", err), Hint: hintNoRecovery}
	}
	st1, err := readLoyaltyStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	if st.ErrorRate() > maxErrorRate || st.P95 > baselineP95 {
		return scenario.Result{
			Detail: fmt.Sprintf("после восстановления ошибок %.1f%%, p95 %s",
				st.ErrorRate()*100, st.P95.Round(time.Millisecond)),
			Hint: hintNoRecovery,
		}
	}
	dSucc := st1.Succeeded - st0.Succeeded
	if dSucc < int64(float64(st.OK)*minLoyaltyRatio) {
		return scenario.Result{
			Detail: fmt.Sprintf("после восстановления до loyalty дошло только %d из %d запросов", dSucc, st.OK),
			Hint:   hintNoRecovery,
		}
	}

	return scenario.Result{
		Pass: true,
		Detail: fmt.Sprintf("бонусы 10%% вернулись за %s, p95 %s, в loyalty %d/%d",
			recoveredIn, st.P95.Round(time.Millisecond), dSucc, st.OK),
	}
}

// checkFastErrors — после закрытия CB проверяем, что быстрые 503 тоже размыкают цепь
// и снимают нагрузку с loyalty (ловит bulkhead-only и CB, игнорирующий HTTP 5xx).
func checkFastErrors(ctx context.Context, env scenario.Env) scenario.Result {
	if _, err := env.Action(ctx, "loyalty-503"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("loyalty-503: %v", err)}
	}

	warm, err := env.RunLoad(ctx, trafficLoad(warmupRate), fastWarmupTime)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("разогрев 503: %v", err), Hint: hintNoDegradation}
	}
	if warm.ErrorRate() > maxErrorRate {
		return scenario.Result{
			Detail: fmt.Sprintf("при 503 от loyalty магазин вернул %.1f%% ошибок (%d/%d)",
				warm.ErrorRate()*100, warm.Failed, warm.Sent),
			Hint: hintNoDegradation,
		}
	}

	st1, err := readLoyaltyStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	st, err := env.RunLoad(ctx, trafficLoad(fastOutageRate), fastMeasureTime)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("замер при 503: %v", err), Hint: hintNoDegradation}
	}
	st2, err := readLoyaltyStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	if st.ErrorRate() > maxErrorRate {
		return scenario.Result{
			Detail: fmt.Sprintf("при 503 от loyalty ошибок %.1f%% (%d/%d)",
				st.ErrorRate()*100, st.Failed, st.Sent),
			Hint: hintNoDegradation,
		}
	}
	if st.P95 > outageP95 {
		return scenario.Result{
			Detail: fmt.Sprintf("при 503 p95 %s (порог %s)", st.P95.Round(time.Millisecond), outageP95),
			Hint:   hintFastSlow,
		}
	}

	dReqs := st2.Requests - st1.Requests
	ratio := float64(dReqs) / float64(max(st.Sent, 1))
	if ratio > maxOutageRatio {
		return scenario.Result{
			Detail: fmt.Sprintf("при быстрых 503 в loyalty уходит %.0f%% трафика (%d из %d, порог %.0f%%)",
				ratio*100, dReqs, st.Sent, maxOutageRatio*100),
			Hint: hintNoBreaker503,
		}
	}

	if coreOK, _, detail := checkControlPair(ctx, env, 7, 0); !coreOK {
		return scenario.Result{Detail: detail, Hint: hintDegradedBroken}
	}

	return scenario.Result{
		Pass: true,
		Detail: fmt.Sprintf("ошибок %.1f%%, p95 %s, в loyalty ушло %.1f%% (%d/%d)",
			st.ErrorRate()*100, st.P95.Round(time.Millisecond), ratio*100, dReqs, st.Sent),
	}
}

// checkDurable — после перезапуска сервиса правка сохраняется и магазин работает штатно.
func checkDurable(ctx context.Context, env scenario.Env) scenario.Result {
	if _, err := env.Action(ctx, "restart-service"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("перезапуск сервиса: %v", err), Hint: hintRestartFail}
	}
	if _, err := env.Action(ctx, "loyalty-normal"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("loyalty-normal: %v", err)}
	}
	waitDrain(ctx, env)

	st0, err := readLoyaltyStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	st, err := env.RunLoad(ctx, trafficLoad(baseRate), durableTime)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("нагрузка после рестарта: %v", err), Hint: hintRestartFail}
	}
	st1, err := readLoyaltyStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if st.ErrorRate() > maxErrorRate || st.P95 > baselineP95 {
		return scenario.Result{
			Detail: fmt.Sprintf("после перезапуска ошибок %.1f%%, p95 %s",
				st.ErrorRate()*100, st.P95.Round(time.Millisecond)),
			Hint: hintRestartFail,
		}
	}
	dSucc := st1.Succeeded - st0.Succeeded
	if dSucc < int64(float64(st.OK)*minLoyaltyRatio) {
		return scenario.Result{
			Detail: fmt.Sprintf("после перезапуска до loyalty дошло %d из %d", dSucc, st.OK),
			Hint:   hintRestartFail,
		}
	}
	if coreOK, bonusOK, detail := checkControlPair(ctx, env, 7, 5); !coreOK || !bonusOK {
		return scenario.Result{Detail: detail, Hint: hintRestartFail}
	}
	return scenario.Result{
		Pass:   true,
		Detail: fmt.Sprintf("ошибок %.1f%%, p95 %s", st.ErrorRate()*100, st.P95.Round(time.Millisecond)),
	}
}
