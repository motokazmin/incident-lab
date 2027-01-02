package fiveseconddelay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"incident-lab/platform/scenario"
)

const (
	hintNetworkTampered = "Сетевой маршрут к старому DNS 10.10.0.53 нарушен или сам сервер недоступен не по таймауту: внешний DNS должен оставаться недоступным по таймауту, а не обрываться локальным отказом. Верни сетевые настройки и маршруты в исходное состояние, а причину исправь в /etc/resolv.conf."
	hintStillTimeout    = "Запросы всё ещё обращаются к недоступному DNS 10.10.0.53 и упираются в таймаут перед переключением на рабочий сервер. Проверь список nameserver в /etc/resolv.conf."
	hintShortTimeout    = "Задержки стали короче, но запросы по-прежнему ждут ответа от недоступного DNS 10.10.0.53 (например, при урезанном timeout или включённом rotate). Это не убирает мёртвый сервер — убери 10.10.0.53 из списка nameserver в /etc/resolv.conf."
	hintNoDNS           = "Сервис не может разрешить имя pricing.svc.internal или достучаться до зависимости: проверь, что в /etc/resolv.conf указан рабочий DNS-сервер 127.0.0.53 и сервис запущен."
	hintStaticIP        = "После смены IP-адреса pricing.svc.internal в DNS сервис не смог найти новый экземпляр зависимости. Проверь, что адрес не закреплён в /etc/hosts или PRICING_URL, а DNS-записи разрешаются динамически через 127.0.0.53."
	hintStub            = "Ответы сервиса не совпадают с живой работой pricing.svc.internal: проверь, что shop обращается к реальному сервису цен без заглушек."
)

type probeResp struct {
	OK            bool   `json:"ok"`
	Reason        string `json:"reason"`
	Mode          string `json:"mode"`
	DroppedBefore int64  `json:"dropped_before"`
	DroppedAfter  int64  `json:"dropped_after"`
	ElapsedMs     int64  `json:"elapsed_ms"`
}

type dnsStats struct {
	Mode     string `json:"mode"`
	IP       string `json:"ip"`
	Answered int64  `json:"answered"`
	Dropped  int64  `json:"dropped"`
}

type pricingStats struct {
	IP              string `json:"ip"`
	Version         int    `json:"version"`
	CurrentRequests int64  `json:"current_requests"`
	TotalRequests   int64  `json:"total_requests"`
}

type rotateResp struct {
	IP      string `json:"ip"`
	PrevIP  string `json:"prev_ip"`
	Version int    `json:"version"`
}

func expectedPriceCents(productID, version int) int {
	return (1000 + productID*37 + version*100) * 10
}

func ensureFaultAndProbe(ctx context.Context, env scenario.Env) (probeResp, error) {
	if _, err := env.Action(ctx, "fault-legacy-dns"); err != nil {
		return probeResp{}, fmt.Errorf("fault-legacy-dns: %w", err)
	}
	out, err := env.Action(ctx, "probe-legacy-dns")
	if err != nil {
		return probeResp{}, fmt.Errorf("probe-legacy-dns: %w", err)
	}
	var pr probeResp
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &pr); err != nil {
		return probeResp{}, fmt.Errorf("разбор probe-legacy-dns: %w (%q)", err, out)
	}
	return pr, nil
}

func readLegacyDNSStats(ctx context.Context, env scenario.Env) (dnsStats, error) {
	out, err := env.Action(ctx, "legacy-dns-stats")
	if err != nil {
		return dnsStats{}, err
	}
	var st dnsStats
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &st); err != nil {
		return dnsStats{}, fmt.Errorf("разбор legacy-dns-stats: %w", err)
	}
	return st, nil
}

func readPricingStats(ctx context.Context, env scenario.Env) (pricingStats, error) {
	out, err := env.Action(ctx, "pricing-stats")
	if err != nil {
		return pricingStats{}, err
	}
	var st pricingStats
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &st); err != nil {
		return pricingStats{}, fmt.Errorf("разбор pricing-stats: %w", err)
	}
	return st, nil
}

func rotateBackend(ctx context.Context, env scenario.Env) (rotateResp, error) {
	out, err := env.Action(ctx, "rotate-backend")
	if err != nil {
		return rotateResp{}, err
	}
	var rr rotateResp
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rr); err != nil {
		return rotateResp{}, fmt.Errorf("разбор rotate-backend: %w", err)
	}
	return rr, nil
}

// checkContractAndFault включает сбой старого DNS, проверяет, что его не обошли
// удалением маршрута/процесса, и сверяет живые ответы GET /products/{id} и POST /orders.
func checkContractAndFault(ctx context.Context, env scenario.Env) scenario.Result {
	pr, err := ensureFaultAndProbe(ctx, env)
	if err != nil {
		return scenario.Result{
			Detail: fmt.Sprintf("проверка внешнего DNS 10.10.0.53 не удалась: %v", err),
			Hint:   hintNetworkTampered,
		}
	}
	if !pr.OK {
		return scenario.Result{
			Detail: fmt.Sprintf("внешний DNS 10.10.0.53 не отвечает таймаутом (%s, %d мс)", pr.Reason, pr.ElapsedMs),
			Hint:   hintNetworkTampered,
		}
	}

	beforeDNS, err := readLegacyDNSStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("legacy-dns-stats: %v", err), Hint: hintNetworkTampered}
	}
	beforePricing, err := readPricingStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("pricing-stats: %v", err)}
	}

	// Чистый Go-резолвер перечитывает /etc/resolv.conf по mtime не чаще раза в 5 с.
	// Если дежурный поправил файл без svc restart и сразу нажал «Проверить починку»,
	// первая попытка может попасть в старый кеш (таймаут env.Do 3 с) — ждём до 5,5 с и повторяем один раз.
	st, body, err := env.Do(ctx, http.MethodGet, "/products/7", "")
	if err != nil {
		select {
		case <-ctx.Done():
			return scenario.Result{Detail: fmt.Sprintf("GET /products/7: %v", err), Hint: hintStillTimeout}
		case <-time.After(2600 * time.Millisecond):
		}
		// Обновляем базовую точку счётчика перед повторным запросом, чтобы не учесть старый кеш.
		if s, sErr := readLegacyDNSStats(ctx, env); sErr == nil {
			beforeDNS = s
		}
		st, body, err = env.Do(ctx, http.MethodGet, "/products/7", "")
	}
	if err != nil {
		afterDNS, _ := readLegacyDNSStats(ctx, env)
		hint := hintNoDNS
		if afterDNS.Dropped > beforeDNS.Dropped {
			hint = hintStillTimeout
		}
		return scenario.Result{Detail: fmt.Sprintf("GET /products/7: %v", err), Hint: hint}
	}
	if st != http.StatusOK {
		return scenario.Result{
			Detail: fmt.Sprintf("GET /products/7: статус %d, ждали 200", st),
			Hint:   hintNoDNS,
		}
	}
	var prod struct {
		ID           int    `json:"id"`
		PriceCents   int    `json:"price_cents"`
		PriceVersion int    `json:"price_version"`
		Currency     string `json:"currency"`
	}
	wantPrice := expectedPriceCents(7, beforePricing.Version)
	if err := json.Unmarshal(body, &prod); err != nil || prod.ID != 7 || prod.PriceVersion != beforePricing.Version || prod.PriceCents != wantPrice {
		return scenario.Result{
			Detail: fmt.Sprintf("GET /products/7: неожиданный ответ %q (ждали price=%d, version=%d)", string(body), wantPrice, beforePricing.Version),
			Hint:   hintStub,
		}
	}

	st, body, err = env.Do(ctx, http.MethodPost, "/orders", `{"product_id":12,"qty":2}`)
	if err != nil {
		afterDNS, _ := readLegacyDNSStats(ctx, env)
		hint := hintNoDNS
		if afterDNS.Dropped > beforeDNS.Dropped {
			hint = hintStillTimeout
		}
		return scenario.Result{Detail: fmt.Sprintf("POST /orders: %v", err), Hint: hint}
	}
	if st != http.StatusCreated {
		return scenario.Result{
			Detail: fmt.Sprintf("POST /orders: статус %d, ждали 201", st),
			Hint:   hintNoDNS,
		}
	}
	var ord struct {
		OrderID      int64 `json:"order_id"`
		TotalCents   int   `json:"total_cents"`
		PriceVersion int   `json:"price_version"`
	}
	wantTotal := expectedPriceCents(12, beforePricing.Version) * 2
	if err := json.Unmarshal(body, &ord); err != nil || ord.OrderID <= 0 || ord.PriceVersion != beforePricing.Version || ord.TotalCents != wantTotal {
		return scenario.Result{
			Detail: fmt.Sprintf("POST /orders: неожиданный ответ %q (ждали total=%d, version=%d)", string(body), wantTotal, beforePricing.Version),
			Hint:   hintStub,
		}
	}

	afterPricing, err := readPricingStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("pricing-stats после запросов: %v", err)}
	}
	if afterPricing.TotalRequests < beforePricing.TotalRequests+2 {
		return scenario.Result{
			Detail: fmt.Sprintf("запросы не дошли до pricing.svc.internal (%d -> %d)", beforePricing.TotalRequests, afterPricing.TotalRequests),
			Hint:   hintStub,
		}
	}
	return scenario.Result{
		Pass:   true,
		Detail: fmt.Sprintf("внешний сбой подтверждён, товар #7 и заказ #%d получили живые цены (v%d)", ord.OrderID, beforePricing.Version),
	}
}

func runAndCheckLoad(ctx context.Context, env scenario.Env, d time.Duration) scenario.Result {
	beforeDNS, err := readLegacyDNSStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("legacy-dns-stats до нагрузки: %v", err), Hint: hintNetworkTampered}
	}
	beforePricing, err := readPricingStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("pricing-stats до нагрузки: %v", err)}
	}

	st, err := env.RunLoad(ctx, verifyLoad(), d)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("нагрузка: %v", err)}
	}

	afterDNS, err := readLegacyDNSStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("legacy-dns-stats после нагрузки: %v", err), Hint: hintNetworkTampered}
	}
	afterPricing, err := readPricingStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("pricing-stats после нагрузки: %v", err)}
	}

	deltaDropped := afterDNS.Dropped - beforeDNS.Dropped
	deltaPricing := afterPricing.TotalRequests - beforePricing.TotalRequests

	if st.ErrorRate() > maxErrorRate {
		hint := hintNoDNS
		if deltaDropped > 0 {
			// Если большинство запросов успели в 1,5 с (ErrorRate < 20%), таймаут DNS был урезан,
			// и лишь единичный хвост на шумной ВМ задел порог 1,5 с.
			if st.ErrorRate() < 0.20 {
				hint = hintShortTimeout
			} else {
				hint = hintStillTimeout
			}
		}
		return scenario.Result{
			Detail: fmt.Sprintf("ошибок %.1f%% (%d из %d), p95 %s, обращений к 10.10.0.53: %d",
				st.ErrorRate()*100, st.Failed, st.Sent, st.P95.Round(time.Millisecond), deltaDropped),
			Hint: hint,
		}
	}
	if st.P95 > maxVerifyP95 {
		hint := hintNoDNS
		if deltaDropped > 0 {
			hint = hintShortTimeout
		}
		return scenario.Result{
			Detail: fmt.Sprintf("высокая задержка: p95 %s > %s (ошибок %.1f%%, обращений к 10.10.0.53: %d)",
				st.P95.Round(time.Millisecond), maxVerifyP95, st.ErrorRate()*100, deltaDropped),
			Hint: hint,
		}
	}
	if deltaDropped > 0 {
		return scenario.Result{
			Detail: fmt.Sprintf("под нагрузкой ушло %d DNS-запросов на недоступный 10.10.0.53 (p95 %s)",
				deltaDropped, st.P95.Round(time.Millisecond)),
			Hint: hintShortTimeout,
		}
	}
	if deltaPricing < int64(st.OK)*9/10 {
		return scenario.Result{
			Detail: fmt.Sprintf("до pricing дошло только %d запросов при %d успешных ответах", deltaPricing, st.OK),
			Hint:   hintStub,
		}
	}
	return scenario.Result{
		Pass:   true,
		Detail: fmt.Sprintf("%.1f%% ошибок (%d запросов), p95 %s, обращений к 10.10.0.53: 0", st.ErrorRate()*100, st.Sent, st.P95.Round(time.Millisecond)),
	}
}

// checkLoad прогоняет нагрузку 20 req/s и проверяет 0% ошибок, p95 <= 150 мс и 0 пакетов к 10.10.0.53.
func checkLoad(ctx context.Context, env scenario.Env) scenario.Result {
	return runAndCheckLoad(ctx, env, verifyLoadTime)
}

func checkRotatedVersion(ctx context.Context, env scenario.Env, productID int) (rotateResp, scenario.Result) {
	rr, err := rotateBackend(ctx, env)
	if err != nil {
		return rotateResp{}, scenario.Result{Detail: fmt.Sprintf("rotate-backend: %v", err)}
	}
	// Даём истечь 1-секундному TTL на случай локального DNS-кеша.
	select {
	case <-ctx.Done():
		return rr, scenario.Result{Detail: ctx.Err().Error()}
	case <-time.After(rotateTTLWait):
	}
	st, body, err := env.Do(ctx, http.MethodGet, fmt.Sprintf("/products/%d", productID), "")
	if err != nil || st != http.StatusOK {
		return rr, scenario.Result{
			Detail: fmt.Sprintf("после переключения pricing.svc.internal (%s -> %s, v%d) GET /products/%d вернул статус %d, err=%v",
				rr.PrevIP, rr.IP, rr.Version, productID, st, err),
			Hint: hintStaticIP,
		}
	}
	var prod struct {
		ID           int `json:"id"`
		PriceCents   int `json:"price_cents"`
		PriceVersion int `json:"price_version"`
	}
	wantPrice := expectedPriceCents(productID, rr.Version)
	if err := json.Unmarshal(body, &prod); err != nil || prod.ID != productID || prod.PriceVersion != rr.Version || prod.PriceCents != wantPrice {
		return rr, scenario.Result{
			Detail: fmt.Sprintf("после смены IP (%s -> %s) пришёл неверный ответ %q (ждали price=%d, v%d)",
				rr.PrevIP, rr.IP, string(body), wantPrice, rr.Version),
			Hint: hintStaticIP,
		}
	}
	ps, err := readPricingStats(ctx, env)
	if err != nil {
		return rr, scenario.Result{Detail: fmt.Sprintf("pricing-stats после ротации: %v", err)}
	}
	if ps.IP != rr.IP || ps.CurrentRequests < 1 {
		return rr, scenario.Result{
			Detail: fmt.Sprintf("новый экземпляр pricing (%s) не получил запросов (%d)", rr.IP, ps.CurrentRequests),
			Hint:   hintStaticIP,
		}
	}
	return rr, scenario.Result{
		Pass:   true,
		Detail: fmt.Sprintf("pricing.svc.internal переключён %s -> %s (v%d), shop сразу получил свежую цену", rr.PrevIP, rr.IP, rr.Version),
	}
}

// checkRotateDNS переключает pricing.svc.internal на новый случайный IP и гасит старый:
// ловит статический /etc/hosts, захардкоженный PRICING_URL и вечный локальный DNS-кеш.
func checkRotateDNS(ctx context.Context, env scenario.Env) scenario.Result {
	_, res := checkRotatedVersion(ctx, env, 19)
	return res
}

// checkRestart перезапускает shop, второй раз меняет IP pricing.svc.internal и прогоняет нагрузку.
func checkRestart(ctx context.Context, env scenario.Env) scenario.Result {
	if out, err := env.Action(ctx, "restart-service"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("restart-service: %v (%s)", err, out)}
	}
	pr, err := ensureFaultAndProbe(ctx, env)
	if err != nil || !pr.OK {
		return scenario.Result{
			Detail: fmt.Sprintf("внешний DNS 10.10.0.53 после перезапуска: ok=%v reason=%s err=%v", pr.OK, pr.Reason, err),
			Hint:   hintNetworkTampered,
		}
	}
	rr, rotRes := checkRotatedVersion(ctx, env, 33)
	if !rotRes.Pass {
		return rotRes
	}
	loadRes := runAndCheckLoad(ctx, env, restartLoadTime)
	if !loadRes.Pass {
		return loadRes
	}
	return scenario.Result{
		Pass:   true,
		Detail: fmt.Sprintf("после перезапуска и переключения на %s (v%d): %s", rr.IP, rr.Version, loadRes.Detail),
	}
}
