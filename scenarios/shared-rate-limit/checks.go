package sharedratelimit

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
	hintSharedBucket  = "Обычные пользователи всё ещё делят одну корзину лимита (или режутся через один из узлов edge-балансировщика). Посмотри в /var/log/nginx/access.log, какой клиентский адрес видит Nginx, и проверь, что он учитывает всю цепочку доверенных прокси справа налево."
	hintTooStrict     = "Лимит слишком жёсткий: он режет даже короткий естественный всплеск одного пользователя. Проверь значения rate и burst в limit_req."
	hintBotOverload   = "Агрессивный клиент с одного IP пробивает лимит и перегружает поиск бэкенда: проверь, что limit_req не отключён, не завышен и не обходится подменой левой части X-Forwarded-For."
	hintBotNotLimited = "Агрессивный клиент с одного IP почти не получает отказов от лимитера: проверь, что limit_req активен и ключ зоны берётся из реального IP клиента, а не из поддельной левой части X-Forwarded-For."
	hintBadConfig     = "Штатный перезапуск Nginx не удался: проверь конфиг командой `nginx -t` и убедись, что правки сохранены в `/srv/app/site.conf`."
	hintContract      = "Ответы сервиса не совпадают с живой работой бэкенда: проверь, что Nginx проксирует запросы в `shop_backend` без заглушек и кэширования динамики."
)

// hintOn429 различает общую корзину (когда даже другой свежий IP получает 429)
// и слишком жёсткий лимит на одного клиента (когда другой IP проходит с 200).
func hintOn429(ctx context.Context, env scenario.Env) string {
	st, _, err := env.Do(ctx, http.MethodGet, "/products/1", "",
		scenario.Header{Name: "X-Forwarded-For", Value: "203.0.113.102, 10.10.0.10"},
		scenario.Header{Name: "User-Agent", Value: browserUA},
	)
	if err == nil && st == http.StatusOK {
		return hintTooStrict
	}
	return hintSharedBucket
}

// checkContract проверяет, что Nginx реально проксирует динамику к shop и не кэширует /orders и /search.
func checkContract(ctx context.Context, env scenario.Env) scenario.Result {
	hdrs := []scenario.Header{
		{Name: "X-Forwarded-For", Value: "203.0.113.101, 10.10.0.10"},
		{Name: "User-Agent", Value: browserUA},
	}
	nonce := fmt.Sprintf("chk-%d", time.Now().UnixNano())
	body := fmt.Sprintf(`{"item_id":7,"qty":2,"nonce":%q}`, nonce)
	st, resp, err := env.Do(ctx, http.MethodPost, "/orders", body, hdrs...)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("POST /orders: %v", err), Hint: hintContract}
	}
	if st != http.StatusCreated {
		hint := hintContract
		if st == http.StatusTooManyRequests {
			hint = hintSharedBucket
		}
		return scenario.Result{Detail: fmt.Sprintf("POST /orders: статус %d, ждали 201", st), Hint: hint}
	}
	var created struct {
		ID     int64  `json:"id"`
		ItemID int    `json:"item_id"`
		Qty    int    `json:"qty"`
		Nonce  string `json:"nonce"`
	}
	if err := json.Unmarshal(resp, &created); err != nil || created.ID <= 0 || created.ItemID != 7 || created.Qty != 2 || created.Nonce != nonce {
		return scenario.Result{Detail: fmt.Sprintf("POST /orders: неожиданный ответ %q", string(resp)), Hint: hintContract}
	}
	st, resp, err = env.Do(ctx, http.MethodGet, fmt.Sprintf("/orders/%d", created.ID), "", hdrs...)
	if err != nil || st != http.StatusOK {
		hint := hintContract
		if st == http.StatusTooManyRequests {
			hint = hintOn429(ctx, env)
		}
		return scenario.Result{Detail: fmt.Sprintf("GET /orders/%d: статус %d, err=%v", created.ID, st, err), Hint: hint}
	}
	var fetched struct {
		ID    int64  `json:"id"`
		Nonce string `json:"nonce"`
	}
	if err := json.Unmarshal(resp, &fetched); err != nil || fetched.ID != created.ID || fetched.Nonce != nonce {
		return scenario.Result{Detail: fmt.Sprintf("GET /orders/%d: ответ не совпадает %q", created.ID, string(resp)), Hint: hintContract}
	}

	// Одинаковый URL дважды подряд: при включённом proxy_cache вернётся старый seq.
	sameQuery := fmt.Sprintf("item-probe-%d", time.Now().UnixNano())
	var seqs [2]int64
	for i := range seqs {
		st, resp, err := env.Do(ctx, http.MethodGet, "/search?q="+sameQuery, "", hdrs...)
		if err != nil || st != http.StatusOK {
			hint := hintContract
			if st == http.StatusTooManyRequests {
				hint = hintOn429(ctx, env)
			}
			return scenario.Result{Detail: fmt.Sprintf("GET /search: статус %d, err=%v", st, err), Hint: hint}
		}
		var sr struct {
			Query string `json:"query"`
			Seq   int64  `json:"seq"`
		}
		if err := json.Unmarshal(resp, &sr); err != nil || sr.Query != sameQuery || sr.Seq <= 0 {
			return scenario.Result{Detail: fmt.Sprintf("GET /search: неожиданный ответ %q", string(resp)), Hint: hintContract}
		}
		seqs[i] = sr.Seq
	}
	if seqs[1] <= seqs[0] {
		return scenario.Result{Detail: fmt.Sprintf("GET /search вернул закэшированный seq (%d -> %d)", seqs[0], seqs[1]), Hint: hintContract}
	}
	return scenario.Result{Pass: true, Detail: fmt.Sprintf("заказ #%d сохранён, поиск отвечает свежими данными (seq %d -> %d)", created.ID, seqs[0], seqs[1])}
}

// checkHonestClients прогоняет честных клиентов из нескольких публичных TEST-NET подсетей
// последовательно через разные узлы 10.10.0.0/24 (10.10.0.11 и 10.10.0.12 по 40 req/s)
// и проверяет короткий всплеск одного пользователя.
func checkHonestClients(ctx context.Context, env scenario.Env) scenario.Result {
	for _, edge := range []string{"10.10.0.11", "10.10.0.12"} {
		prof := scenario.LoadProfile{
			RatePerSec: honestPhaseRate,
			Requests: []scenario.Request{
				{
					Weight: 2,
					Method: http.MethodGet,
					Path:   "/search?q=item-{seq}",
					Headers: map[string]string{
						"X-Forwarded-For": "203.0.113.{id}, " + edge,
						"User-Agent":      browserUA,
					},
					IDs: scenario.IDs(110, 149),
				},
				{
					Weight: 1,
					Method: http.MethodGet,
					Path:   "/search?q=item-{seq}",
					Headers: map[string]string{
						"X-Forwarded-For": "198.51.100.{id}, " + edge,
						"User-Agent":      browserUA,
					},
					IDs: scenario.IDs(110, 149),
				},
				{
					Weight: 1,
					Method: http.MethodGet,
					Path:   "/products/{id}",
					Headers: map[string]string{
						"X-Forwarded-For": "203.0.113.{id}, " + edge,
						"User-Agent":      browserUA,
					},
					IDs: scenario.IDs(110, 149),
				},
			},
		}
		st, err := env.RunLoad(ctx, prof, honestPhaseTime)
		if err != nil {
			return scenario.Result{Detail: fmt.Sprintf("нагрузка через %s: %v", edge, err)}
		}
		if st.ErrorRate() > maxErrorRate {
			return scenario.Result{
				Detail: fmt.Sprintf("честные клиенты через %s: %.1f%% ошибок (%d из %d), p95 %s",
					edge, st.ErrorRate()*100, st.Failed, st.Sent, st.P95.Round(time.Millisecond)),
				Hint: hintSharedBucket,
			}
		}
		if st.P95 > maxVerifyP95 {
			return scenario.Result{
				Detail: fmt.Sprintf("честные клиенты через %s: p95 %s > %s", edge, st.P95.Round(time.Millisecond), maxVerifyP95),
				Hint:   hintSharedBucket,
			}
		}
	}

	// Короткий естественный всплеск одного честного пользователя (5 запросов подряд):
	// ловит слишком жёсткий лимит вроде rate=1r/s burst=0.
	burstHdrs := []scenario.Header{
		{Name: "X-Forwarded-For", Value: "203.0.113.155, 10.10.0.10"},
		{Name: "User-Agent", Value: browserUA},
	}
	for i := 1; i <= 5; i++ {
		st, _, err := env.Do(ctx, http.MethodGet, fmt.Sprintf("/products/%d", i), "", burstHdrs...)
		if err != nil || st != http.StatusOK {
			hint := hintTooStrict
			if st != http.StatusTooManyRequests && st != http.StatusServiceUnavailable {
				hint = hintContract
			}
			return scenario.Result{
				Detail: fmt.Sprintf("всплеск одного клиента (запрос %d/5): статус %d, err=%v", i, st, err),
				Hint:   hint,
			}
		}
	}
	return scenario.Result{Pass: true, Detail: "40 req/s через 10.10.0.11 и 10.10.0.12 без ошибок, всплеск одного клиента 5/5 OK"}
}

type botStats struct {
	total   int64
	ok200   int64
	code429 int64
	code503 int64
	other   int64
}

// runBotTraffic шлёт запросы от одного реального IP бота со спуфингом левой части X-Forwarded-For
// (0, 1 или 2 валидных фейковых IPv4 из 192.0.2.0/24), единым форматом URL /search?q=item-...
// и браузерным UA. Использует env.Do в scenario.Group, чтобы не затрагивать LoadFailed у честных.
func runBotTraffic(ctx context.Context, env scenario.Env, botIP string, rps int, d time.Duration) botStats {
	runCtx, cancel := context.WithTimeout(ctx, d)
	defer cancel()

	var total, ok200, code429, code503, other atomic.Int64
	sem := make(chan struct{}, 80)
	var g scenario.Group

	tick := time.NewTicker(time.Second / time.Duration(rps))
	defer tick.Stop()

	edges := []string{"10.10.0.10", "10.10.0.11", "10.10.0.12"}
	var seq int64
	for {
		select {
		case <-runCtx.Done():
			g.Wait()
			return botStats{
				total:   total.Load(),
				ok200:   ok200.Load(),
				code429: code429.Load(),
				code503: code503.Load(),
				other:   other.Load(),
			}
		case <-tick.C:
			select {
			case sem <- struct{}{}:
			default:
				continue
			}
			n := seq
			seq++
			edge := edges[n%int64(len(edges))]
			var xff string
			switch n % 3 {
			case 0:
				xff = fmt.Sprintf("%s, %s", botIP, edge)
			case 1:
				xff = fmt.Sprintf("192.0.2.%d, %s, %s", (n%250)+1, botIP, edge)
			default:
				xff = fmt.Sprintf("192.0.2.%d, 192.0.2.%d, %s, %s", (n%250)+1, ((n*7)%250)+1, botIP, edge)
			}
			path := fmt.Sprintf("/search?q=item-%d", 900000+n)
			g.Go(func() {
				defer func() { <-sem }()
				reqCtx, reqCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
				defer reqCancel()
				st, _, err := env.Do(reqCtx, http.MethodGet, path, "",
					scenario.Header{Name: "X-Forwarded-For", Value: xff},
					scenario.Header{Name: "User-Agent", Value: browserUA},
				)
				total.Add(1)
				if err != nil {
					other.Add(1)
					return
				}
				switch st {
				case http.StatusOK:
					ok200.Add(1)
				case http.StatusTooManyRequests:
					code429.Add(1)
				case http.StatusServiceUnavailable:
					code503.Add(1)
				default:
					other.Add(1)
				}
			})
		}
	}
}

func runHonestAndBot(ctx context.Context, env scenario.Env, idFrom, idTo int, honestRPS int, botIP string, botRPS int, d time.Duration) (scenario.Stats, error, botStats) {
	honestProf := scenario.LoadProfile{
		RatePerSec: honestRPS,
		Requests: []scenario.Request{
			{
				Weight: 2,
				Method: http.MethodGet,
				Path:   "/search?q=item-{seq}",
				Headers: map[string]string{
					"X-Forwarded-For": "203.0.113.{id}, 10.10.0.10",
					"User-Agent":      browserUA,
				},
				IDs: scenario.IDs(idFrom, idTo),
			},
			{
				Weight: 2,
				Method: http.MethodGet,
				Path:   "/search?q=item-{seq}",
				Headers: map[string]string{
					"X-Forwarded-For": "198.51.100.{id}, 10.10.0.11",
					"User-Agent":      browserUA,
				},
				IDs: scenario.IDs(idFrom, idTo),
			},
			{
				Weight: 1,
				Method: http.MethodGet,
				Path:   "/products/{id}",
				Headers: map[string]string{
					"X-Forwarded-For": "203.0.113.{id}, 10.10.0.12",
					"User-Agent":      browserUA,
				},
				IDs: scenario.IDs(idFrom, idTo),
			},
		},
	}

	var (
		honest    scenario.Stats
		honestErr error
		bot       botStats
		g         scenario.Group
	)
	g.Go(func() {
		honest, honestErr = env.RunLoad(ctx, honestProf, d)
	})
	g.Go(func() {
		bot = runBotTraffic(ctx, env, botIP, botRPS, d)
	})
	g.Wait()
	return honest, honestErr, bot
}

func evalHonestAndBot(honest scenario.Stats, honestErr error, bot botStats) scenario.Result {
	if honestErr != nil {
		return scenario.Result{Detail: fmt.Sprintf("нагрузка честных клиентов: %v", honestErr)}
	}
	var pct429, limitPct, okPct float64
	if bot.total > 0 {
		pct429 = float64(bot.code429) / float64(bot.total)
		limitPct = float64(bot.code429+bot.code503) / float64(bot.total)
		okPct = float64(bot.ok200) / float64(bot.total)
	}
	if honest.ErrorRate() > maxErrorRate || honest.P95 > maxVerifyP95 {
		// Различаем перегрузку бэкенда ботом (p95 вырос или бот слабо резался 429-м)
		// и общую корзину лимитера (бэкенд быстрый, но честных режет 429 вместе с ботом).
		hint := hintSharedBucket
		if honest.P95 > maxVerifyP95 || pct429 < minBotLimitPct {
			hint = hintBotOverload
		}
		return scenario.Result{
			Detail: fmt.Sprintf("при атаке бота честные клиенты получили %.1f%% ошибок (%d/%d), p95 %s (у бота: 200=%.0f%%, 429=%.0f%%, 503=%.0f%% из %d)",
				honest.ErrorRate()*100, honest.Failed, honest.Sent, honest.P95.Round(time.Millisecond),
				okPct*100, pct429*100, float64(bot.code503)/float64(max(bot.total, 1))*100, bot.total),
			Hint: hint,
		}
	}
	if bot.total < 200 || limitPct < minBotLimitPct || okPct > maxBotOKPct {
		return scenario.Result{
			Detail: fmt.Sprintf("бот не ограничен: 200=%.0f%%, 429/503=%.0f%% (всего %d), честные %.1f%% ошибок",
				okPct*100, limitPct*100, bot.total, honest.ErrorRate()*100),
			Hint: hintBotNotLimited,
		}
	}
	return scenario.Result{
		Pass: true,
		Detail: fmt.Sprintf("честные %.1f%% ошибок (p95 %s), бот отбит на %.0f%% (%d/%d)",
			honest.ErrorRate()*100, honest.P95.Round(time.Millisecond), limitPct*100, bot.code429+bot.code503, bot.total),
	}
}

// checkBotAndSpoofing проверяет работу лимита при параллельном трафике честных клиентов
// и бота (из той же подсети 203.0.113.0/24) со спуфингом левой части X-Forwarded-For.
func checkBotAndSpoofing(ctx context.Context, env scenario.Env) scenario.Result {
	honest, honestErr, bot := runHonestAndBot(ctx, env, 160, 189, botCheckHonestRPS, "203.0.113.241", botCheckBotRPS, botCheckTime)
	return evalHonestAndBot(honest, honestErr, bot)
}

// checkRestart перезапускает Nginx со штатным конфигом и бэкенд shop, затем повторяет проверку.
func checkRestart(ctx context.Context, env scenario.Env) scenario.Result {
	if out, err := env.Action(ctx, "restart-nginx"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("restart-nginx: %v (%s)", err, out), Hint: hintBadConfig}
	}
	if out, err := env.Action(ctx, "restart-service"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("restart-service: %v (%s)", err, out)}
	}
	// Параллельный прогрев вычищает закрытые idle keep-alive соединения в пуле транспорта после рестарта Nginx.
	var warm scenario.Group
	var warmFail atomic.Int32
	for range 16 {
		warm.Go(func() {
			if st, _, err := env.Do(ctx, http.MethodGet, "/health", ""); err != nil || st != http.StatusOK {
				warmFail.Add(1)
			}
		})
	}
	warm.Wait()
	if n := warmFail.Load(); n > 0 {
		return scenario.Result{Detail: fmt.Sprintf("прогрев GET /health после перезапуска: %d/16 сбоев", n), Hint: hintBadConfig}
	}
	honest, honestErr, bot := runHonestAndBot(ctx, env, 50, 74, restartHonestRPS, "198.51.100.242", restartBotRPS, restartCheckTime)
	return evalHonestAndBot(honest, honestErr, bot)
}
