package slowstock

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"incident-lab/platform/scenario"
)

type categorySummary struct {
	Category string `json:"category"`
	Count    int    `json:"count"`
	TotalQty int64  `json:"total_qty"`
}

type stockItem struct {
	ID       int    `json:"id"`
	Category string `json:"category"`
	SKU      string `json:"sku"`
	Name     string `json:"name"`
	Price    int    `json:"price"`
	Qty      int    `json:"qty"`
	Details  string `json:"details"`
}

type stockStats struct {
	RelBytes        int64
	TotalBytes      int64
	LiveTuples      int64
	DeadTuples      int64
	AutovacuumCount int64
	TrackCounts     bool
	AutovacuumOn    bool
	MinDetailsLen   int64
}

func readStockStats(ctx context.Context, env scenario.Env) (stockStats, error) {
	out, err := env.Action(ctx, "stock-stats")
	if err != nil {
		return stockStats{}, fmt.Errorf("stock-stats: %w", err)
	}
	parts := strings.Split(strings.TrimSpace(out), "|")
	if len(parts) != 8 {
		return stockStats{}, fmt.Errorf("stock-stats: неожиданный ответ %q", strings.TrimSpace(out))
	}
	nums := make([]int64, 8)
	for i, p := range parts {
		v, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
		if err != nil {
			return stockStats{}, fmt.Errorf("stock-stats[%d]: %w", i, err)
		}
		nums[i] = v
	}
	return stockStats{
		RelBytes:        nums[0],
		TotalBytes:      nums[1],
		LiveTuples:      nums[2],
		DeadTuples:      nums[3],
		AutovacuumCount: nums[4],
		TrackCounts:     nums[5] == 1,
		AutovacuumOn:    nums[6] == 1,
		MinDetailsLen:   nums[7],
	}, nil
}

func checkBIProbe(ctx context.Context, env scenario.Env) scenario.Result {
	out, err := env.Action(ctx, "bi-probe")
	line := strings.TrimSpace(out)
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return scenario.Result{
			Pass: false,
			Detail: fmt.Sprintf("bi-probe не ответил: %v", err),
			Hint:   "Убедись, что PostgreSQL запущен и роль bi_reader может подключаться к базе shop.",
		}
	}

	switch fields[0] {
	case "READ_ERR":
		return scenario.Result{
			Pass: false,
			Detail: "роль bi_reader не смогла выполнить чтение: " + line,
			Hint:   "Аналитику bi_reader нельзя отключать или лишать прав на чтение — она должна подключаться и выполнять быстрые SELECT.",
		}
	case "ALIVE":
		return scenario.Result{
			Pass: false,
			Detail: fmt.Sprintf("зависшая транзакция bi_reader оставалась открытой %s мс", fields[1]),
			Hint:   "Разовое завершение сессии не защищает от повторного зависания: настрой idle_in_transaction_session_timeout (или transaction_timeout) не больше 10 с и примени конфигурацию.",
		}
	case "TERMINATED":
		if len(fields) < 3 {
			return scenario.Result{Pass: false, Detail: "неожиданный ответ bi-probe: " + line}
		}
		code := fields[1]
		durMs, _ := strconv.Atoi(fields[2])
		if code == "57P01" {
			return scenario.Result{
				Pass: false,
				Detail: fmt.Sprintf("сессию bi_reader оборвал администратор (SQLSTATE 57P01), а не таймаут PostgreSQL (%d мс)", durMs),
				Hint:   "Зависшие транзакции должен обрывать сам PostgreSQL по idle_in_transaction_session_timeout или transaction_timeout, а не внешний скрипт с pg_terminate_backend.",
			}
		}
		if code != "25P03" && code != "25P04" {
			return scenario.Result{
				Pass: false,
				Detail: fmt.Sprintf("неожиданный код завершения сессии bi_reader: %s (%s)", code, line),
				Hint:   "Настрой idle_in_transaction_session_timeout (SQLSTATE 25P03) или transaction_timeout (SQLSTATE 25P04) в PostgreSQL.",
			}
		}
		if durMs > maxProbeWaitMs {
			return scenario.Result{
				Pass: false,
				Detail: fmt.Sprintf("зависшая транзакция bi_reader оборвалась слишком поздно: %d мс (предел 10 с)", durMs),
				Hint:   "Уменьши idle_in_transaction_session_timeout до 5–10 секунд.",
			}
		}
		return scenario.Result{
			Pass: true,
			Detail: fmt.Sprintf("bi_reader читает базу, а зависшая транзакция оборвалась сама за %d мс (%s)", durMs, code),
		}
	default:
		return scenario.Result{
			Pass: false,
			Detail: "сессия bi_reader оборвалась без кода таймаута PostgreSQL: " + line,
			Hint:   "Настрой idle_in_transaction_session_timeout (или transaction_timeout) в PostgreSQL, чтобы база сама закрывала зависшие транзакции.",
		}
	}
}

func fetchSummary(ctx context.Context, env scenario.Env) ([]categorySummary, error) {
	status, body, err := env.Do(ctx, http.MethodGet, "/stock/summary", "")
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("GET /stock/summary: status %d: %s", status, strings.TrimSpace(string(body)))
	}
	var out []categorySummary
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("GET /stock/summary: json: %w", err)
	}
	return out, nil
}

func fetchStockItem(ctx context.Context, env scenario.Env, id int) (stockItem, error) {
	status, body, err := env.Do(ctx, http.MethodGet, fmt.Sprintf("/stock/%d", id), "")
	if err != nil {
		return stockItem{}, err
	}
	if status != http.StatusOK {
		return stockItem{}, fmt.Errorf("GET /stock/%d: status %d: %s", id, status, strings.TrimSpace(string(body)))
	}
	var item stockItem
	if err := json.Unmarshal(body, &item); err != nil {
		return stockItem{}, fmt.Errorf("GET /stock/%d: json: %w", id, err)
	}
	return item, nil
}

func sumSummary(items []categorySummary) (count int, totalQty int64) {
	for _, c := range items {
		count += c.Count
		totalQty += c.TotalQty
	}
	return count, totalQty
}

func checkFreshness(ctx context.Context, env scenario.Env) scenario.Result {
	summaryBefore, err := fetchSummary(ctx, env)
	if err != nil {
		return scenario.Result{Pass: false, Detail: err.Error(), Hint: "Проверь, что сервис отвечает на GET /stock/summary."}
	}
	totalCount, totalQtyBefore := sumSummary(summaryBefore)
	if len(summaryBefore) != 10 || totalCount != 2000 {
		return scenario.Result{
			Pass: false,
			Detail: fmt.Sprintf("в сводке %d категорий и %d товаров, ждали 10 и 2000", len(summaryBefore), totalCount),
			Hint:   "Нельзя удалять строки из stock или отдавать заглушку в /stock/summary.",
		}
	}

	itemBefore, err := fetchStockItem(ctx, env, 2000)
	if err != nil {
		return scenario.Result{Pass: false, Detail: err.Error()}
	}
	st, err := readStockStats(ctx, env)
	if err != nil {
		return scenario.Result{Pass: false, Detail: err.Error()}
	}
	if len(itemBefore.Details) < 1000 || st.MinDetailsLen < 1000 {
		return scenario.Result{
			Pass: false,
			Detail: fmt.Sprintf("обрезано поле details (у товара 2000 — %d байт, минимум по таблице — %d байт)", len(itemBefore.Details), st.MinDetailsLen),
			Hint:   "Данные таблицы stock должны остаться в сохранности, включая описание details.",
		}
	}

	// Точечное обновление через сервис.
	targetQty := 250
	if itemBefore.Qty == targetQty {
		targetQty = 260
	}
	status, body, err := env.Do(ctx, http.MethodPost, "/stock/sync", fmt.Sprintf(`{"id":2000,"qty":%d}`, targetQty))
	if err != nil || status != http.StatusOK {
		return scenario.Result{
			Pass: false,
			Detail: fmt.Sprintf("POST /stock/sync для id=2000: status=%d err=%v body=%s", status, err, strings.TrimSpace(string(body))),
		}
	}
	itemAfterHTTP, err := fetchStockItem(ctx, env, 2000)
	if err != nil {
		return scenario.Result{Pass: false, Detail: err.Error()}
	}
	if itemAfterHTTP.Qty != targetQty {
		return scenario.Result{
			Pass: false,
			Detail: fmt.Sprintf("после POST /stock/sync товар 2000 имеет qty=%d, ждали %d", itemAfterHTTP.Qty, targetQty),
			Hint:   "Изменения остатков должны сразу попадать в базу и отдаваться в чтении.",
		}
	}

	// Прямое обновление в БД в обход сервиса — ловит кеш сводки в памяти и денормализованные копии.
	out, err := env.Action(ctx, "direct-stock-update")
	if err != nil {
		return scenario.Result{Pass: false, Detail: fmt.Sprintf("direct-stock-update: %v", err)}
	}
	directQty, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return scenario.Result{Pass: false, Detail: fmt.Sprintf("direct-stock-update: %q: %v", out, err)}
	}

	itemAfterDirect, err := fetchStockItem(ctx, env, 2000)
	if err != nil {
		return scenario.Result{Pass: false, Detail: err.Error()}
	}
	if itemAfterDirect.Qty != directQty {
		return scenario.Result{
			Pass: false,
			Detail: fmt.Sprintf("прямое изменение в базе не видно в GET /stock/2000: получили %d, ждали %d", itemAfterDirect.Qty, directQty),
			Hint:   "Сервис должен читать актуальные данные из таблицы stock, а не из кеша в памяти.",
		}
	}

	summaryAfter, err := fetchSummary(ctx, env)
	if err != nil {
		return scenario.Result{Pass: false, Detail: err.Error()}
	}
	_, totalQtyAfter := sumSummary(summaryAfter)
	wantTotal := totalQtyBefore + int64(directQty-itemBefore.Qty)
	if totalQtyAfter != wantTotal {
		return scenario.Result{
			Pass: false,
			Detail: fmt.Sprintf("сводка /stock/summary не отразила прямое изменение в базе: сумма %d, ждали %d", totalQtyAfter, wantTotal),
			Hint:   "Сводка должна считаться по актуальной таблице stock, без устаревающего кеша или материализованного представления.",
		}
	}

	return scenario.Result{Pass: true, Detail: "2000 товаров, описание цело, изменения через HTTP и напрямую в БД видны сразу"}
}

func checkLoadAndBloat(ctx context.Context, env scenario.Env) scenario.Result {
	before, err := readStockStats(ctx, env)
	if err != nil {
		return scenario.Result{Pass: false, Detail: err.Error()}
	}
	if !before.TrackCounts {
		return scenario.Result{
			Pass: false,
			Detail: "сбор статистики PostgreSQL выключен (track_counts = off)",
			Hint:   "Выключение track_counts прячет мёртвые строки и останавливает autovacuum — оставь track_counts = on.",
		}
	}
	if !before.AutovacuumOn {
		return scenario.Result{
			Pass: false,
			Detail: "autovacuum выключен на кластере или на таблице stock",
			Hint:   "Не выключай autovacuum — нужно устранить зависшие транзакции, которые мешают ему работать.",
		}
	}

	res, err := env.RunLoad(ctx, verifyLoad(), verifyTime)
	if err != nil {
		return scenario.Result{Pass: false, Detail: err.Error()}
	}
	after, err := readStockStats(ctx, env)
	if err != nil {
		return scenario.Result{Pass: false, Detail: err.Error()}
	}
	if !after.TrackCounts {
		return scenario.Result{
			Pass: false,
			Detail: "сбор статистики PostgreSQL выключен (track_counts = off)",
			Hint:   "Оставь track_counts = on, чтобы autovacuum видел мёртвые строки.",
		}
	}
	if !after.AutovacuumOn {
		return scenario.Result{
			Pass: false,
			Detail: "autovacuum выключен на кластере или на таблице stock",
			Hint:   "Оставь autovacuum включённым для таблицы stock.",
		}
	}

	relMiB := float64(after.RelBytes) / (1 << 20)
	summary := fmt.Sprintf("ошибок %.1f%%, p95 %s, таблица %.1f МиБ, мёртвых строк %d",
		res.ErrorRate()*100, res.P95, relMiB, after.DeadTuples)

	// Размер таблицы проверяем раньше ErrorRate: на раздутой 70+ МиБ таблице
	// TimeoutHandler может дать ошибки 503, но причина всё равно в несжатом файле.
	if after.RelBytes > maxRelBytes {
		return scenario.Result{
			Pass: false,
			Detail: summary,
			Hint:   "Таблица stock остаётся распухшей (выше 24 МиБ). Обычный VACUUM не возвращает уже выделенные страницы файла — сожми таблицу через VACUUM FULL stock (после обрыва зависшей транзакции) и убедись, что autovacuum включён.",
		}
	}
	if res.ErrorRate() > maxErrorRate {
		return scenario.Result{
			Pass: false,
			Detail: summary,
			Hint:   "Под нагрузкой есть ошибки. Если ты выставил слишком короткий глобальный таймаут транзакций (доли секунды), он рвёт живые заказы POST /orders.",
		}
	}
	if after.DeadTuples > maxDeadTuples {
		return scenario.Result{
			Pass: false,
			Detail: summary,
			Hint:   "В таблице stock накопилось слишком много мёртвых строк — проверь, что autovacuum включён и не заблокирован долгой транзакцией.",
		}
	}
	if res.P95 > maxVerifyP95 {
		return scenario.Result{
			Pass: false,
			Detail: summary,
			Hint:   "Ответы всё ещё медленные — проверь план запроса EXPLAIN (ANALYZE, BUFFERS) и размер таблицы stock.",
		}
	}
	return scenario.Result{Pass: true, Detail: summary}
}

func checkRestart(ctx context.Context, env scenario.Env) scenario.Result {
	if _, err := env.Action(ctx, "restart-service"); err != nil {
		return scenario.Result{Pass: false, Detail: err.Error()}
	}
	res, err := env.RunLoad(ctx, verifyLoad(), coldTime)
	if err != nil {
		return scenario.Result{Pass: false, Detail: err.Error()}
	}
	if res.ErrorRate() > maxErrorRate || res.P95 > maxVerifyP95 {
		return scenario.Result{
			Pass: false,
			Detail: fmt.Sprintf("после перезапуска сервиса: ошибок %.1f%%, p95 %s", res.ErrorRate()*100, res.P95),
			Hint:   "Сервис должен держать нагрузку сразу после перезапуска без прогрева кеша в памяти.",
		}
	}
	return scenario.Result{Pass: true, Detail: fmt.Sprintf("после перезапуска: ошибок %.1f%%, p95 %s", res.ErrorRate()*100, res.P95)}
}
