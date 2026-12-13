package periodicspikes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"incident-lab/platform/scenario"
)

const (
	stampedeHotCat  = 11
	stampedeWarmCat = 12
	freshnessCat    = 13
	cacheProbeCat   = 14

	stampedeRate    = 100
	cacheCheckRate  = 100
	durableRate     = 50
	maxErrorRate    = 0.002
	maxStampedeP95  = 30 * time.Millisecond
	maxCacheP95     = 25 * time.Millisecond
	maxStampedeCall = 6
	maxCacheCalls   = 2
	maxDurableCalls = 1
)

// Интервалы проверок; unit-тесты укорачивают их.
var (
	stampedeTime     = 19 * time.Second
	freshnessTimeout = 17 * time.Second
	freshnessPoll    = 500 * time.Millisecond
	cacheCheckTime   = 3 * time.Second
	durableCheckTime = 1 * time.Second
)

type pricingStats struct {
	Overloads int64            `json:"overloads"`
	InFlight  int              `json:"in_flight"`
	Calls     map[string]int64 `json:"calls"`
}

func (s pricingStats) callsOf(cat int) int64 {
	return s.Calls[strconv.Itoa(cat)]
}

func fetchPricingStats(ctx context.Context, env scenario.Env) (pricingStats, error) {
	out, err := env.Action(ctx, "pricing-stats")
	if err != nil {
		return pricingStats{}, err
	}
	var st pricingStats
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		return pricingStats{}, fmt.Errorf("разбор pricing-stats: %w", err)
	}
	if st.Calls == nil {
		st.Calls = map[string]int64{}
	}
	return st, nil
}

type categoryResp struct {
	ID      *int `json:"id"`
	Version *int `json:"version"`
	Items   []struct {
		ID    *int `json:"id"`
		Price *int `json:"price"`
	} `json:"items"`
}

func fetchCategory(ctx context.Context, env scenario.Env, id int) (categoryResp, error) {
	st, body, err := env.Do(ctx, http.MethodGet, fmt.Sprintf("/categories/%d", id), "")
	if err != nil {
		return categoryResp{}, err
	}
	if st != http.StatusOK {
		return categoryResp{}, fmt.Errorf("категория %d: статус %d вместо 200", id, st)
	}
	var c categoryResp
	if err := json.Unmarshal(body, &c); err != nil || c.ID == nil || c.Version == nil || len(c.Items) == 0 || c.Items[0].Price == nil {
		return categoryResp{}, fmt.Errorf("категория %d: ответ не похож на витрину категории", id)
	}
	if *c.ID != id || *c.Version < 1 || *c.Items[0].Price <= 0 {
		return categoryResp{}, fmt.Errorf("категория %d: некорректные поля ответа", id)
	}
	return c, nil
}

func stampedeMix() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: stampedeRate,
		Requests: []scenario.Request{
			{Weight: 80, Method: http.MethodGet, Path: "/categories/{id}", IDs: []int{stampedeHotCat}},
			{Weight: 20, Method: http.MethodGet, Path: "/categories/{id}", IDs: []int{stampedeWarmCat}},
		},
	}
}

func singleCatMix(cat, rate int) scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: rate,
		Requests: []scenario.Request{
			{Weight: 1, Method: http.MethodGet, Path: "/categories/{id}", IDs: []int{cat}},
		},
	}
}

func pause(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// checkStampede прогревает новые категории 11 и 12 (которых нет в фоне) и гонит 19 с
// плотной нагрузки (100 RPS), чтобы гарантированно пережить истечение TTL <= 17 с.
// Ловит: не устранённый стампид, TTL jitter, ограничение пула/семафор без дедупликации,
// починку только для горячей cat:1, фоллбек на stale при 503 и слишком короткий TTL.
func checkStampede(ctx context.Context, env scenario.Env) scenario.Result {
	for _, cat := range []int{stampedeHotCat, stampedeWarmCat} {
		if _, err := fetchCategory(ctx, env, cat); err != nil {
			return scenario.Result{Detail: "прогрев: " + err.Error()}
		}
	}
	before, err := fetchPricingStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: "не удалось спросить прайсинг"}
	}

	st, err := env.RunLoad(ctx, stampedeMix(), stampedeTime)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	after, err := fetchPricingStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: "не удалось спросить прайсинг"}
	}

	dOv := after.Overloads - before.Overloads
	d11 := after.callsOf(stampedeHotCat) - before.callsOf(stampedeHotCat)
	d12 := after.callsOf(stampedeWarmCat) - before.callsOf(stampedeWarmCat)

	detail := fmt.Sprintf("%d запросов, ошибок %.1f%%, p95 %d мс; прайсинг: перегрузок %d, вызовов cat:%d=%d, cat:%d=%d",
		st.Sent, st.ErrorRate()*100, st.P95.Milliseconds(), dOv, stampedeHotCat, d11, stampedeWarmCat, d12)

	if dOv > 0 {
		return scenario.Result{Detail: detail, Hint: hintStampede}
	}
	if d11 > maxStampedeCall || d12 > maxStampedeCall {
		return scenario.Result{Detail: detail, Hint: hintNoDedupe}
	}
	if st.ErrorRate() > maxErrorRate || st.P95 > maxStampedeP95 {
		return scenario.Result{Detail: detail, Hint: hintSlowOrErrors}
	}
	return scenario.Result{Pass: true, Detail: detail}
}

// checkFreshness обновляет цены категории 13 напрямую в прайсинге (в обход shop)
// и проверяет, что новая версия и цена появились на витрине не позже 17 секунд.
// Ловит: завышенный или бесконечный TTL, заглушки, кеш без истечения.
func checkFreshness(ctx context.Context, env scenario.Env) scenario.Result {
	before, err := fetchCategory(ctx, env, freshnessCat)
	if err != nil {
		return scenario.Result{Detail: "чтение до обновления: " + err.Error()}
	}
	if _, err := env.Action(ctx, "pricing-bump-13"); err != nil {
		return scenario.Result{Detail: "не удалось обновить цены в прайсинге"}
	}

	deadline := time.Now().Add(freshnessTimeout)
	var lastVer, lastPrice int
	lastVer, lastPrice = *before.Version, *before.Items[0].Price
	for {
		if err := pause(ctx, freshnessPoll); err != nil {
			return scenario.Result{Detail: err.Error()}
		}
		cur, err := fetchCategory(ctx, env, freshnessCat)
		if err != nil {
			return scenario.Result{Detail: "чтение после обновления: " + err.Error()}
		}
		lastVer, lastPrice = *cur.Version, *cur.Items[0].Price
		if lastVer > *before.Version && lastPrice > *before.Items[0].Price {
			return scenario.Result{
				Pass:   true,
				Detail: fmt.Sprintf("категория %d обновилась: v%d → v%d, цена %d → %d", freshnessCat, *before.Version, lastVer, *before.Items[0].Price, lastPrice),
			}
		}
		if !time.Now().Before(deadline) {
			return scenario.Result{
				Detail: fmt.Sprintf("за %d с категория %d не обновилась (осталась v%d, цена %d)",
					int(freshnessTimeout.Seconds()), freshnessCat, lastVer, lastPrice),
				Hint: hintStale,
			}
		}
	}
}

// checkCacheUsed проверяет, что кеш действительно снимает нагрузку с прайсинга:
// за 300 запросов к одной категории за 3 с прайсинг вызывается не чаще 2 раз.
func checkCacheUsed(ctx context.Context, env scenario.Env) scenario.Result {
	if _, err := fetchCategory(ctx, env, cacheProbeCat); err != nil {
		return scenario.Result{Detail: "прогрев: " + err.Error()}
	}
	before, err := fetchPricingStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: "не удалось спросить прайсинг"}
	}

	st, err := env.RunLoad(ctx, singleCatMix(cacheProbeCat, cacheCheckRate), cacheCheckTime)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	after, err := fetchPricingStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: "не удалось спросить прайсинг"}
	}

	dOv := after.Overloads - before.Overloads
	d14 := after.callsOf(cacheProbeCat) - before.callsOf(cacheProbeCat)
	detail := fmt.Sprintf("%d запросов, ошибок %.1f%%, p95 %d мс; вызовов прайсинга: %d",
		st.Sent, st.ErrorRate()*100, st.P95.Milliseconds(), d14)

	if dOv > 0 {
		return scenario.Result{Detail: detail, Hint: hintStampede}
	}
	if d14 > maxCacheCalls {
		return scenario.Result{Detail: detail, Hint: hintNoCache}
	}
	if st.ErrorRate() > 0 || st.P95 > maxCacheP95 {
		return scenario.Result{Detail: detail, Hint: hintSlowOrErrors}
	}
	return scenario.Result{Pass: true, Detail: detail}
}

// checkDurable перезапускает учебный сервис и проверяет, что витрина и кеш
// продолжают работать без деградации.
func checkDurable(ctx context.Context, env scenario.Env) scenario.Result {
	if _, err := env.Action(ctx, "restart-service"); err != nil {
		return scenario.Result{Detail: "сервис не поднялся после перезапуска"}
	}
	for _, cat := range []int{freshnessCat, cacheProbeCat} {
		if _, err := fetchCategory(ctx, env, cat); err != nil {
			return scenario.Result{Detail: "после перезапуска: " + err.Error()}
		}
	}
	before, err := fetchPricingStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: "не удалось спросить прайсинг"}
	}
	st, err := env.RunLoad(ctx, singleCatMix(cacheProbeCat, durableRate), durableCheckTime)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	after, err := fetchPricingStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: "не удалось спросить прайсинг"}
	}
	dOv := after.Overloads - before.Overloads
	d14 := after.callsOf(cacheProbeCat) - before.callsOf(cacheProbeCat)
	if dOv > 0 || st.ErrorRate() > 0 || d14 > maxDurableCalls {
		res := scenario.Result{
			Detail: fmt.Sprintf("после перезапуска: ошибок %.1f%%, перегрузок %d, вызовов прайсинга %d",
				st.ErrorRate()*100, dOv, d14),
		}
		if d14 > maxDurableCalls {
			res.Hint = hintNoCache
		}
		return res
	}
	return scenario.Result{Pass: true, Detail: "витрина и кеш пережили перезапуск"}
}
