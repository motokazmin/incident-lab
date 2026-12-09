package heavyreports

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"incident-lab/platform/scenario"
)

const (
	floodWorkers = 30
	floodRate    = 80
	maxErrorRate = 0.005
	maxP95       = 150 * time.Millisecond

	// Товары для функциональных проверок: category = (id-1)%20 + 1, price = 500 + (id%10)*100.
	reportCat3Product = 3 // категория 3, цена 800
	reportCat3Price   = 800
	reportCat3Qty     = 2

	directCat4      = 4 // заказ из действия erp-direct-order: товар 4 (категория 4, цена 900), 3 шт.
	directCat4Price = 900
	directCat4Qty   = 3

	orderProbeProduct = 5 // категория 5, цена 1000
	orderProbePrice   = 1000
	orderProbeQty     = 3
)

// Интервалы флуда и стабилизации; unit-тесты укорачивают их.
var (
	floodWarmup   = 250 * time.Millisecond
	floodTime     = 10 * time.Second
	floodCooldown = 700 * time.Millisecond
	// floodMinStep ограничивает скорость tight-loop при быстрых 429/503 на 1 vCPU (TierSmall),
	// чтобы сам генератор флуда не душил CPU/vsock на верных починках с быстрым отказом.
	floodMinStep = 100 * time.Millisecond
)

func criticalMix(rate int) scenario.LoadProfile {
	reqs := []scenario.Request{
		{Weight: 40, Method: http.MethodGet, Path: "/products/{id}", IDs: scenario.IDs(1, numProducts)},
		{Weight: 40, Method: http.MethodPost, Path: "/orders", Body: `{"product_id":{id},"qty":1}`, IDs: scenario.IDs(1, numProducts)},
		{Weight: 20, Method: http.MethodGet, Path: "/orders/{id}", IDs: scenario.IDs(1, initOrders)},
	}
	return scenario.LoadProfile{
		RatePerSec: rate,
		Requests:   reqs,
		// Короткий залп на 7 критичных запросов раз в секунду: при переборке отчётов 1..6
		// суммарно ≤ 15 слотов ERP (0% ошибок), а при пуле отчётов ≥ 10 пробивает предел 16.
		Burst: &scenario.Burst{
			Every:    time.Second,
			Size:     7,
			Requests: reqs,
		},
	}
}

func erpOverloads(ctx context.Context, env scenario.Env) (int64, error) {
	out, err := env.Action(ctx, "erp-overloads")
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(out), 10, 64)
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

// checkOrdersUnderFlood создаёт постоянный шквал тяжёлых отчётов по всем 20 категориям
// и одновременно подаёт 80 RPS критичного трафика (товары и заказы). Заказы не должны
// падать и тормозить, независимо от того, как именно изолированы отчёты.
func checkOrdersUnderFlood(ctx context.Context, env scenario.Env) scenario.Result {
	before, err := erpOverloads(ctx, env)
	if err != nil {
		return scenario.Result{Detail: "не удалось спросить ERP"}
	}

	floodCtx, cancel := context.WithCancel(ctx)
	var g scenario.Group
	for i := range floodWorkers {
		cat := i%numCategories + 1
		g.Go(func() {
			for floodCtx.Err() == nil {
				start := time.Now()
				_, _, _ = env.Do(floodCtx, http.MethodGet, fmt.Sprintf("/reports/sales?category=%d", cat), "")
				cat = cat%numCategories + 1
				if d := floodMinStep - time.Since(start); d > 0 {
					_ = pause(floodCtx, d)
				}
			}
		})
	}
	defer func() {
		cancel()
		g.Wait()
	}()

	if err := pause(ctx, floodWarmup); err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	st, err := env.RunLoad(ctx, criticalMix(floodRate), floodTime)
	cancel()
	g.Wait()
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if err := pause(ctx, floodCooldown); err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	after, err := erpOverloads(ctx, env)
	if err != nil {
		return scenario.Result{Detail: "не удалось спросить ERP"}
	}
	detail := fmt.Sprintf("%d критичных запросов, ошибок %.1f%%, p95 %d мс", st.Sent, st.ErrorRate()*100, st.P95.Milliseconds())
	if st.ErrorRate() > maxErrorRate || st.P95 > maxP95 {
		res := scenario.Result{Detail: detail}
		switch {
		case after > before:
			res.Detail = fmt.Sprintf("%s; ERP отклонил %d запросов по перегрузке", detail, after-before)
			res.Hint = hintBigPool
		case st.P95 > maxP95:
			res.Hint = hintSharedPool
		}
		return res
	}
	return scenario.Result{Pass: true, Detail: detail}
}

type reportResp struct {
	Category    *int   `json:"category"`
	OrdersCount *int   `json:"orders_count"`
	Qty         *int   `json:"qty"`
	Revenue     *int64 `json:"revenue"`
}

func fetchReport(ctx context.Context, env scenario.Env, cat int) (reportResp, error) {
	st, body, err := env.Do(ctx, http.MethodGet, fmt.Sprintf("/reports/sales?category=%d", cat), "")
	if err != nil {
		return reportResp{}, err
	}
	if st != http.StatusOK {
		return reportResp{}, fmt.Errorf("категория %d: статус %d вместо 200", cat, st)
	}
	var r reportResp
	if err := json.Unmarshal(body, &r); err != nil || r.Category == nil || r.OrdersCount == nil || r.Qty == nil || r.Revenue == nil {
		return reportResp{}, fmt.Errorf("категория %d: ответ не похож на отчёт", cat)
	}
	if *r.Category != cat || *r.OrdersCount <= 0 || *r.Qty <= 0 || *r.Revenue <= 0 {
		return reportResp{}, fmt.Errorf("категория %d: некорректные цифры отчёта (%+v)", cat, string(body))
	}
	return r, nil
}

// checkReportsWork проверяет, что отчёты не выключены, не обрываются коротким таймаутом
// и отражают свежие заказы — как через витрину shop, так и напрямую в ERP (ловит кеш).
func checkReportsWork(ctx context.Context, env scenario.Env) scenario.Result {
	for _, cat := range []int{3, 7, 12} {
		if _, err := fetchReport(ctx, env, cat); err != nil {
			return scenario.Result{Detail: "отчёт не работает: " + err.Error()}
		}
	}

	// Заказ через POST /orders обязан сразу попасть в отчёт категории 3.
	before3, err := fetchReport(ctx, env, 3)
	if err != nil {
		return scenario.Result{Detail: "отчёт до заказа: " + err.Error()}
	}
	st, _, err := env.Do(ctx, http.MethodPost, "/orders", fmt.Sprintf(`{"product_id":%d,"qty":%d}`, reportCat3Product, reportCat3Qty))
	if err != nil || st != http.StatusCreated {
		return scenario.Result{Detail: fmt.Sprintf("заказ для сверки отчёта: статус %d, %v", st, err)}
	}
	after3, err := fetchReport(ctx, env, 3)
	if err != nil {
		return scenario.Result{Detail: "отчёт после заказа: " + err.Error()}
	}
	wantRev3 := *before3.Revenue + int64(reportCat3Qty*reportCat3Price)
	if *after3.OrdersCount != *before3.OrdersCount+1 || *after3.Qty != *before3.Qty+reportCat3Qty || *after3.Revenue != wantRev3 {
		res := scenario.Result{Detail: fmt.Sprintf("отчёт категории 3 не обновился после заказа: было %d/%d/%d, стало %d/%d/%d",
			*before3.OrdersCount, *before3.Qty, *before3.Revenue, *after3.OrdersCount, *after3.Qty, *after3.Revenue)}
		if *after3.OrdersCount == *before3.OrdersCount && *after3.Revenue == *before3.Revenue {
			res.Hint = hintCache
		}
		return res
	}

	// Заказ напрямую в ERP (в обход shop) ловит кеш с инвалидацией только в createOrder.
	before4, err := fetchReport(ctx, env, directCat4)
	if err != nil {
		return scenario.Result{Detail: "отчёт до прямого заказа: " + err.Error()}
	}
	if _, err := env.Action(ctx, "erp-direct-order"); err != nil {
		return scenario.Result{Detail: "не удалось создать заказ в ERP"}
	}
	after4, err := fetchReport(ctx, env, directCat4)
	if err != nil {
		return scenario.Result{Detail: "отчёт после прямого заказа: " + err.Error()}
	}
	wantRev4 := *before4.Revenue + int64(directCat4Qty*directCat4Price)
	if *after4.OrdersCount != *before4.OrdersCount+1 || *after4.Qty != *before4.Qty+directCat4Qty || *after4.Revenue != wantRev4 {
		res := scenario.Result{Detail: fmt.Sprintf("отчёт категории %d не увидел прямой заказ в ERP: было %d/%d/%d, стало %d/%d/%d",
			directCat4, *before4.OrdersCount, *before4.Qty, *before4.Revenue, *after4.OrdersCount, *after4.Qty, *after4.Revenue)}
		if *after4.OrdersCount == *before4.OrdersCount && *after4.Revenue == *before4.Revenue {
			res.Hint = hintCache
		}
		return res
	}

	return scenario.Result{Pass: true, Detail: "отчёты отвечают 200 OK и отражают свежие заказы"}
}

func fetchProductStock(ctx context.Context, env scenario.Env, id int) (int, error) {
	st, body, err := env.Do(ctx, http.MethodGet, fmt.Sprintf("/products/%d", id), "")
	if err != nil {
		return 0, err
	}
	if st != http.StatusOK {
		return 0, fmt.Errorf("товар %d: статус %d", id, st)
	}
	var p struct {
		ID    *int `json:"id"`
		Stock *int `json:"stock"`
	}
	if err := json.Unmarshal(body, &p); err != nil || p.ID == nil || p.Stock == nil || *p.ID != id {
		return 0, fmt.Errorf("ответ не похож на товар %d", id)
	}
	return *p.Stock, nil
}

func checkOrdersFunctional(ctx context.Context, env scenario.Env) scenario.Result {
	before, err := fetchProductStock(ctx, env, orderProbeProduct)
	if err != nil {
		return scenario.Result{Detail: "остаток до заказа: " + err.Error()}
	}
	st, body, err := env.Do(ctx, http.MethodPost, "/orders", fmt.Sprintf(`{"product_id":%d,"qty":%d}`, orderProbeProduct, orderProbeQty))
	if err != nil || st != http.StatusCreated {
		return scenario.Result{Detail: fmt.Sprintf("заказ не создан: статус %d, %v", st, err)}
	}
	var created struct {
		OrderID *int64 `json:"order_id"`
	}
	if err := json.Unmarshal(body, &created); err != nil || created.OrderID == nil || *created.OrderID <= 0 {
		return scenario.Result{Detail: "ответ заказа без order_id"}
	}
	st, body, err = env.Do(ctx, http.MethodGet, fmt.Sprintf("/orders/%d", *created.OrderID), "")
	if err != nil || st != http.StatusOK {
		return scenario.Result{Detail: fmt.Sprintf("чтение заказа %d: статус %d, %v", *created.OrderID, st, err)}
	}
	var got struct {
		ProductID *int `json:"product_id"`
		Qty       *int `json:"qty"`
		Total     *int `json:"total"`
	}
	if err := json.Unmarshal(body, &got); err != nil || got.ProductID == nil || got.Qty == nil || got.Total == nil {
		return scenario.Result{Detail: "ответ чтения заказа неполон"}
	}
	if *got.ProductID != orderProbeProduct || *got.Qty != orderProbeQty || *got.Total != orderProbeQty*orderProbePrice {
		return scenario.Result{Detail: fmt.Sprintf("в заказе %d: товар %d, шт %d, сумма %d", *created.OrderID, *got.ProductID, *got.Qty, *got.Total)}
	}
	after, err := fetchProductStock(ctx, env, orderProbeProduct)
	if err != nil {
		return scenario.Result{Detail: "остаток после заказа: " + err.Error()}
	}
	if after != before-orderProbeQty {
		return scenario.Result{Detail: fmt.Sprintf("после заказа остаток изменился с %d на %d (ждали %d)", before, after, before-orderProbeQty)}
	}
	return scenario.Result{Pass: true, Detail: fmt.Sprintf("заказ %d создан, остаток %d → %d", *created.OrderID, before, after)}
}

func checkDurable(ctx context.Context, env scenario.Env) scenario.Result {
	before, err := fetchProductStock(ctx, env, orderProbeProduct)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if _, err := env.Action(ctx, "restart-service"); err != nil {
		return scenario.Result{Detail: "сервис не поднялся после перезапуска"}
	}
	after, err := fetchProductStock(ctx, env, orderProbeProduct)
	if err != nil {
		return scenario.Result{Detail: "после перезапуска: " + err.Error()}
	}
	if after != before {
		return scenario.Result{Detail: fmt.Sprintf("остаток был %d, стал %d", before, after)}
	}
	if _, err := fetchReport(ctx, env, 5); err != nil {
		return scenario.Result{Detail: "отчёт после перезапуска: " + err.Error()}
	}
	return scenario.Result{Pass: true, Detail: fmt.Sprintf("остаток %d и отчёты пережили перезапуск", after)}
}
