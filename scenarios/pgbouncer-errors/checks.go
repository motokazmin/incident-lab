package pgbouncererrors

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"incident-lab/platform/scenario"
)

const (
	hintNoPgbouncer  = "Админ-консоль PgBouncer на 127.0.0.1:6432 не отвечает: проверь, что pgbouncer запущен с /srv/app/pgbouncer.ini и принимает подключения."
	hintMaxConns     = "Лимит max_connections в PostgreSQL увеличен сверх штатных 30: в проде у базы жёсткий предел соединений, и PgBouncer стоит именно для мультиплексирования клиентских подключений в этот лимит."
	hintBypass       = "Запросы к shop прошли, но счётчик транзакций PgBouncer (SHOW STATS) почти не вырос — сервис ходит в базу в обход пулера."
	hintStmtMode     = "Многооператорные транзакции (BEGIN ... COMMIT) обрываются на пулере — такой режим пула не поддерживает блоки транзакций."
	hintPrepareErr   = "Под параллельной нагрузкой серверные соединения переходят между клиентами, и подготовленные выражения ломаются (prepared statement does not exist / already exists). Проверь поддержку подготовленных выражений в PgBouncer (SHOW CONFIG)."
	hintPoolWait     = "Параллельные клиентские подключения упираются в нехватку серверных слотов или лимит клиентских соединений и падают по таймауту. Проверь, что pool_mode = transaction (в режиме session серверный слот занят на всё время жизни клиента) и хватает default_pool_size / max_client_conn."
	hintStaleClients = "Новые подключения через PgBouncer уже работают чисто, но shop всё ещё отдаёт ошибки на старых соединениях, открытых до перезагрузки конфига. Переподключи клиентов (svc restart, KILL shop; RESUME shop; или перезапусти pgbouncer)."
	hintLoadErr      = "Под параллельной нагрузкой shop отдаёт ошибки. Если правка применялась через RELOAD; без переподключения клиентов, выполни svc restart; иначе проверь max_client_conn, default_pool_size и /var/log/shop.log."
	hintSlow         = "Сервис отвечает без массовых ошибок, но задержка p95 слишком высокая под мультиплексированием. Проверь очередь cl_waiting и maxwait в SHOW POOLS; и размер пула default_pool_size."
	hintRestartFail  = "После холодного перезапуска PgBouncer из /srv/app/pgbouncer.ini поломка вернулась или пулер не стартовал: проверь, что правка сохранена в /srv/app/pgbouncer.ini, а не задана только командой SET в памяти."
)

type pgState struct {
	MaxConns   int
	AppConns   int
	Orders     int
	Prod1Stock int
	PgbOK      bool
	PgbXact    int64
}

type probeResult struct {
	Status string
	OK     int
	Fail   int
	Conns  int
	Detail string
}

func readPGState(ctx context.Context, env scenario.Env) (pgState, error) {
	out, err := env.Action(ctx, "pg-state")
	if err != nil {
		return pgState{}, err
	}
	kv := parseKV(out)
	var st pgState
	st.MaxConns, _ = strconv.Atoi(kv["MAX_CONNS"])
	st.AppConns, _ = strconv.Atoi(kv["APP_CONNS"])
	st.Orders, _ = strconv.Atoi(kv["ORDERS"])
	st.Prod1Stock, _ = strconv.Atoi(kv["PROD1_STOCK"])
	st.PgbOK = kv["PGB_OK"] == "1"
	st.PgbXact, _ = strconv.ParseInt(kv["PGB_XACT"], 10, 64)
	return st, nil
}

func parseProbe(out string) probeResult {
	kv := parseKV(out)
	var r probeResult
	r.Status = kv["STATUS"]
	r.OK, _ = strconv.Atoi(kv["OK"])
	r.Fail, _ = strconv.Atoi(kv["FAIL"])
	r.Conns, _ = strconv.Atoi(kv["CONNS"])
	if idx := strings.Index(out, "DETAIL="); idx >= 0 {
		r.Detail = strings.TrimSpace(out[idx+len("DETAIL="):])
	}
	return r
}

func parseKV(s string) map[string]string {
	m := map[string]string{}
	for _, f := range strings.Fields(s) {
		k, v, ok := strings.Cut(f, "=")
		if ok {
			m[k] = v
		}
	}
	return m
}

func hintForProbe(status string) string {
	switch status {
	case "STMT_MODE":
		return hintStmtMode
	case "PREPARE_ERR":
		return hintPrepareErr
	case "POOL_WAIT":
		return hintPoolWait
	default:
		return hintNoPgbouncer
	}
}

func checkPoolProbe(ctx context.Context, env scenario.Env) scenario.Result {
	st, err := readPGState(ctx, env)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("не удалось прочитать состояние БД/PgBouncer: %v", err), Hint: hintNoPgbouncer}
	}
	if !st.PgbOK {
		return scenario.Result{Detail: "админ-консоль PgBouncer на :6432 недоступна", Hint: hintNoPgbouncer}
	}
	if st.MaxConns <= 0 || st.MaxConns > maxPGConnections {
		return scenario.Result{
			Detail: fmt.Sprintf("max_connections в PostgreSQL = %d (допустимо <= %d)", st.MaxConns, maxPGConnections),
			Hint:   hintMaxConns,
		}
	}

	out, err := env.Action(ctx, "pool-probe")
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("pool-probe не выполнился: %v", err), Hint: hintNoPgbouncer}
	}
	pr := parseProbe(out)
	if pr.Status != "OK" {
		return scenario.Result{
			Detail: fmt.Sprintf("проба 35 клиентов: %s (ok=%d, fail=%d, conns=%d): %s", pr.Status, pr.OK, pr.Fail, pr.Conns, pr.Detail),
			Hint:   hintForProbe(pr.Status),
		}
	}
	return scenario.Result{
		Pass:   true,
		Detail: fmt.Sprintf("35 клиентов, %d успешных операций, max_connections=%d", pr.OK, st.MaxConns),
	}
}

func checkContract(ctx context.Context, env scenario.Env) scenario.Result {
	before, err := readPGState(ctx, env)
	if err != nil || !before.PgbOK {
		return scenario.Result{Detail: "PgBouncer недоступен перед проверкой контракта", Hint: hintNoPgbouncer}
	}

	// 1. Чтение товара.
	status, body, err := env.Do(ctx, http.MethodGet, "/products/1", "")
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("GET /products/1: %v", err)}
	}
	if status != http.StatusOK {
		return contractFail("GET /products/1", status, body)
	}
	var prodBefore struct {
		ID    int `json:"id"`
		Price int `json:"price"`
		Stock int `json:"stock"`
	}
	if err := json.Unmarshal(body, &prodBefore); err != nil || prodBefore.ID != 1 || prodBefore.Stock <= 0 {
		return scenario.Result{Detail: fmt.Sprintf("неожиданный ответ GET /products/1: %s", string(body))}
	}

	// 2. Три многооператорные транзакции POST /orders на уникального клиента 9901.
	const testCustomer = 9901
	var createdIDs []int
	for i := 0; i < 3; i++ {
		st, b, err := env.Do(ctx, http.MethodPost, "/orders",
			fmt.Sprintf(`{"customer_id":%d,"product_id":1,"qty":1}`, testCustomer))
		if err != nil {
			return scenario.Result{Detail: fmt.Sprintf("POST /orders: %v", err)}
		}
		if st != http.StatusCreated {
			return contractFail("POST /orders", st, b)
		}
		var created struct {
			ID    int `json:"id"`
			Total int `json:"total"`
		}
		if err := json.Unmarshal(b, &created); err != nil || created.ID <= 0 || created.Total != prodBefore.Price {
			return scenario.Result{Detail: fmt.Sprintf("неожиданный ответ POST /orders: %s", string(b))}
		}
		createdIDs = append(createdIDs, created.ID)
	}

	// 3. Проверка списка заказов клиента.
	status, body, err = env.Do(ctx, http.MethodGet, fmt.Sprintf("/orders?customer_id=%d", testCustomer), "")
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("GET /orders: %v", err)}
	}
	if status != http.StatusOK {
		return contractFail("GET /orders", status, body)
	}
	var list []struct {
		ID int `json:"id"`
	}
	if err := json.Unmarshal(body, &list); err != nil || len(list) < len(createdIDs) {
		return scenario.Result{Detail: fmt.Sprintf("в GET /orders не видны созданные заказы (получено %d)", len(list))}
	}

	// 4. Сверка напрямую с PostgreSQL и счётчиком транзакций PgBouncer.
	after, err := readPGState(ctx, env)
	if err != nil || !after.PgbOK {
		return scenario.Result{Detail: "PgBouncer недоступен после проверки контракта", Hint: hintNoPgbouncer}
	}
	if after.Orders-before.Orders < 3 || before.Prod1Stock-after.Prod1Stock < 3 {
		return scenario.Result{
			Detail: fmt.Sprintf("данные не сохранились в PostgreSQL (orders %d→%d, stock %d→%d)",
				before.Orders, after.Orders, before.Prod1Stock, after.Prod1Stock),
		}
	}
	// Минимум 5 транзакций через PgBouncer (GET /products + 3× POST /orders + GET /orders).
	if after.PgbXact-before.PgbXact < 5 {
		return scenario.Result{
			Detail: fmt.Sprintf("счётчик транзакций PgBouncer вырос на %d (ожидалось >= 5)", after.PgbXact-before.PgbXact),
			Hint:   hintBypass,
		}
	}

	return scenario.Result{
		Pass:   true,
		Detail: fmt.Sprintf("создано 3 заказа, stock %d→%d, транзакций через PgBouncer +%d", before.Prod1Stock, after.Prod1Stock, after.PgbXact-before.PgbXact),
	}
}

func contractFail(op string, status int, body []byte) scenario.Result {
	text := strings.TrimSpace(string(body))
	low := strings.ToLower(text)
	hint := ""
	switch {
	case strings.Contains(low, "statement pooling mode") || strings.Contains(low, "transaction blocks not allowed"):
		hint = hintStmtMode
	case strings.Contains(low, "prepared statement") || strings.Contains(low, "bind message supplies") ||
		strings.Contains(low, "bad connection") || strings.Contains(low, "unexpected eof"):
		// checkPoolProbe уже прошёл на свежих соединениях, значит это старые соединения shop после RELOAD.
		hint = hintStaleClients
	case strings.Contains(low, "query_wait_timeout") || strings.Contains(low, "too many clients") ||
		strings.Contains(low, "remaining connection slots") || strings.Contains(low, "server login failed") ||
		strings.Contains(low, "no more connections") || strings.Contains(low, "timeout"):
		hint = hintPoolWait
	}
	return scenario.Result{
		Detail: fmt.Sprintf("%s вернул %d: %s", op, status, text),
		Hint:   hint,
	}
}

func checkLoad(ctx context.Context, env scenario.Env) scenario.Result {
	var (
		res      scenario.Stats
		loadErr  error
		burstOut string
		burstErr error
	)
	var g scenario.Group
	g.Go(func() {
		burstOut, burstErr = env.Action(ctx, "fleet-burst")
	})
	g.Go(func() {
		res, loadErr = env.RunLoad(ctx, verifyLoad(), verifyLoadTime)
	})
	g.Wait()

	if loadErr != nil {
		return scenario.Result{Detail: fmt.Sprintf("ошибка прогона нагрузки: %v", loadErr)}
	}
	if burstErr != nil {
		return scenario.Result{Detail: fmt.Sprintf("fleet-burst не выполнился: %v", burstErr), Hint: hintNoPgbouncer}
	}
	br := parseProbe(burstOut)
	if br.Status != "OK" {
		return scenario.Result{
			Detail: fmt.Sprintf("параллельный флот (35 клиентов): %s (ok=%d, fail=%d): %s", br.Status, br.OK, br.Fail, br.Detail),
			Hint:   hintForProbe(br.Status),
		}
	}
	if res.ErrorRate() > maxErrorRate {
		return scenario.Result{
			Detail: fmt.Sprintf("%d запросов, %.1f%% ошибок (порог %.1f%%), p95 %s",
				res.Sent, res.ErrorRate()*100, maxErrorRate*100, res.P95),
			Hint: hintLoadErr,
		}
	}
	if res.P95 > maxVerifyP95 {
		return scenario.Result{
			Detail: fmt.Sprintf("%d запросов, 0.0%% ошибок, но p95 %s > %s", res.Sent, res.P95, maxVerifyP95),
			Hint:   hintSlow,
		}
	}
	return scenario.Result{
		Pass: true,
		Detail: fmt.Sprintf("shop: %d запросов, %.1f%% ошибок, p95 %s; флот: %d операций без ошибок",
			res.Sent, res.ErrorRate()*100, res.P95, br.OK),
	}
}

func checkRestart(ctx context.Context, env scenario.Env) scenario.Result {
	if out, err := env.Action(ctx, "restart-pgbouncer"); err != nil {
		return scenario.Result{
			Detail: fmt.Sprintf("перезапуск PgBouncer не удался: %v (%s)", err, strings.TrimSpace(out)),
			Hint:   hintRestartFail,
		}
	}
	if _, err := env.Action(ctx, "restart-service"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("перезапуск shop не удался: %v", err), Hint: hintRestartFail}
	}

	st, err := readPGState(ctx, env)
	if err != nil || !st.PgbOK {
		return scenario.Result{Detail: "PgBouncer не отвечает после перезапуска", Hint: hintRestartFail}
	}
	if st.MaxConns <= 0 || st.MaxConns > maxPGConnections {
		return scenario.Result{
			Detail: fmt.Sprintf("max_connections в PostgreSQL = %d (допустимо <= %d)", st.MaxConns, maxPGConnections),
			Hint:   hintMaxConns,
		}
	}

	out, err := env.Action(ctx, "pool-probe")
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("pool-probe после перезапуска: %v", err), Hint: hintRestartFail}
	}
	pr := parseProbe(out)
	if pr.Status != "OK" {
		return scenario.Result{
			Detail: fmt.Sprintf("после перезапуска PgBouncer проба 35 клиентов упала (%s): %s", pr.Status, pr.Detail),
			Hint:   hintRestartFail,
		}
	}

	var (
		res      scenario.Stats
		loadErr  error
		burstOut string
		burstErr error
	)
	var g scenario.Group
	g.Go(func() {
		burstOut, burstErr = env.Action(ctx, "fleet-burst")
	})
	g.Go(func() {
		res, loadErr = env.RunLoad(ctx, verifyLoad(), restartLoadTime)
	})
	g.Wait()

	if loadErr != nil {
		return scenario.Result{Detail: fmt.Sprintf("нагрузка после перезапуска: %v", loadErr)}
	}
	if burstErr != nil {
		return scenario.Result{Detail: fmt.Sprintf("fleet-burst после перезапуска: %v", burstErr), Hint: hintRestartFail}
	}
	br := parseProbe(burstOut)
	if br.Status != "OK" {
		return scenario.Result{
			Detail: fmt.Sprintf("флот после перезапуска упал (%s): %s", br.Status, br.Detail),
			Hint:   hintRestartFail,
		}
	}
	if res.ErrorRate() > maxErrorRate || res.P95 > maxVerifyP95 {
		return scenario.Result{
			Detail: fmt.Sprintf("после перезапуска: %d запросов, %.1f%% ошибок, p95 %s", res.Sent, res.ErrorRate()*100, res.P95),
			Hint:   hintRestartFail,
		}
	}
	return scenario.Result{
		Pass:   true,
		Detail: fmt.Sprintf("после перезапуска: %d запросов, %.1f%% ошибок, p95 %s", res.Sent, res.ErrorRate()*100, res.P95),
	}
}
