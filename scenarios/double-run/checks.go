package doublerun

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

var (
	pollEvery           = 150 * time.Millisecond
	idleTimeout         = 6 * time.Second
	drainSettlePause    = 300 * time.Millisecond
	baselineTimeout     = 6500 * time.Millisecond
	quietExtra          = 3200 * time.Millisecond
	slowStartTimeout    = 6500 * time.Millisecond
	slowFinishTimeout   = 20 * time.Second
	orderWriteBudget    = 900 * time.Millisecond
	poolRoundTimeout    = 7 * time.Second
	postRoundPause      = 400 * time.Millisecond
	failoverTimeout     = 8 * time.Second
	crashInFlightWait   = 6500 * time.Millisecond
	crashRecoverTimeout = 14 * time.Second
	postKillPause       = 300 * time.Millisecond
	poolWorkers         = 12
)

const (
	hintNoPayouts       = "Заказы созданы, но выплаты не доходят до банковского шлюза за отведённое время. Проверь `svc status`, `svc logs`, интервал планировщика и что расчёт не отключён."
	hintDuplicates      = "Один и тот же заказ оплачен банковским шлюзом дважды (или сумма переводов превышает сумму заказов). Локальный `sync.Mutex`, файловый `flock`, TCP-порт или случайная пауза не защищают от параллельного запуска на разных репликах — нужна общая блокировка в PostgreSQL (`pg_try_advisory_lock`)."
	hintIncomplete      = "Сумма переводов в банке или набор оплаченных заказов не совпадает с созданными заказами. Проверь, что все невыплаченные заказы попадают в расчёт ровно один раз."
	hintTableLock       = "Во время расчёта приём новых заказов (`POST /orders`) блокируется или тормозит. Не бери `LOCK TABLE orders` — используй `pg_try_advisory_lock`, который не мешает обычной записи в таблицы."
	hintPoolLeak        = "Сессионная advisory-блокировка осталась висеть на соединении в пуле `billing-1` и не дала второй реплике запустить расчёт. Бери `pg_try_advisory_lock` на выделенном `conn, err := s.db.Conn(ctx)` и обязательно вызывай `pg_advisory_unlock` на том же `conn` до `conn.Close()` (учитывая порядок `defer`)."
	hintFailover        = "Вторая реплика не перехватывает расчёт или пропускает часть продавцов, когда `billing-1` недоступна. Не привязывай планировщик к имени реплики и не дели продавцов между фиксированными инстансами — лидерство должно переходить автоматически через блокировку в PostgreSQL."
	hintStuckAfterCrash = "После аварийного завершения реплики (`SIGKILL`) прямо во время расчёта выплаты остановились или заказ пропал. Флаг `running` в таблице БД без привязки к сессии залипает навсегда, а пометка `settled = true` до ответа банка теряет выплату. Сессионный `pg_try_advisory_lock` PostgreSQL снимает автоматически при обрыве TCP-соединения."
)

type bankStats struct {
	InFlight    int64         `json:"in_flight"`
	Transfers   int           `json:"transfers"`
	TotalCents  int64         `json:"total_cents"`
	BySeller    map[int]int64 `json:"by_seller"`
	OrderCounts map[int64]int `json:"order_counts"`
	DupOrders   int           `json:"dup_orders"`
	Mode        string        `json:"mode"`
}

type createdOrder struct {
	ID          int64 `json:"id"`
	SellerID    int   `json:"seller_id"`
	AmountCents int64 `json:"amount_cents"`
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

func readBankStats(ctx context.Context, env scenario.Env) (bankStats, error) {
	out, err := env.Action(ctx, "bank-stats")
	if err != nil {
		return bankStats{}, fmt.Errorf("банк не отдал статистику: %w", err)
	}
	var st bankStats
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		return bankStats{}, fmt.Errorf("неверный JSON статистики банка")
	}
	if st.BySeller == nil {
		st.BySeller = map[int]int64{}
	}
	if st.OrderCounts == nil {
		st.OrderCounts = map[int64]int{}
	}
	return st, nil
}

func waitBankIdle(ctx context.Context, env scenario.Env, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		st, err := readBankStats(ctx, env)
		if err != nil {
			return err
		}
		if st.InFlight == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("переводы в банке не завершились за %s", timeout)
		}
		if err := pause(ctx, pollEvery); err != nil {
			return err
		}
	}
}

func prepareCleanWindow(ctx context.Context, env scenario.Env) error {
	if err := waitBankIdle(ctx, env, idleTimeout); err != nil {
		return err
	}
	if _, err := env.Action(ctx, "drain-orders"); err != nil {
		return fmt.Errorf("не удалось очистить старые заказы: %w", err)
	}
	if err := pause(ctx, drainSettlePause); err != nil {
		return err
	}
	if err := waitBankIdle(ctx, env, idleTimeout); err != nil {
		return err
	}
	if _, err := env.Action(ctx, "drain-orders"); err != nil {
		return fmt.Errorf("не удалось очистить хвост заказов: %w", err)
	}
	if _, err := env.Action(ctx, "bank-reset"); err != nil {
		return fmt.Errorf("не удалось сбросить счётчики банка: %w", err)
	}
	return nil
}

func createOrder(ctx context.Context, env scenario.Env, sellerID int, amountCents int64) (createdOrder, error) {
	body := fmt.Sprintf(`{"seller_id":%d,"amount_cents":%d}`, sellerID, amountCents)
	status, resp, err := env.Do(ctx, http.MethodPost, "/orders", body, scenario.Header{
		Name:  "Content-Type",
		Value: "application/json",
	})
	if err != nil {
		return createdOrder{}, fmt.Errorf("POST /orders: %w", err)
	}
	if status != http.StatusCreated {
		return createdOrder{}, fmt.Errorf("POST /orders вернул статус %d", status)
	}
	var ord createdOrder
	if err := json.Unmarshal(resp, &ord); err != nil || ord.ID <= 0 {
		return createdOrder{}, fmt.Errorf("POST /orders вернул неверный ответ")
	}
	return ord, nil
}

func waitForTotal(ctx context.Context, env scenario.Env, wantTotal int64, timeout time.Duration) (bankStats, error) {
	deadline := time.Now().Add(timeout)
	var last bankStats
	for {
		st, err := readBankStats(ctx, env)
		if err != nil {
			return bankStats{}, err
		}
		last = st
		if st.TotalCents >= wantTotal && st.InFlight == 0 {
			return st, nil
		}
		if time.Now().After(deadline) {
			return last, nil
		}
		if err := pause(ctx, pollEvery); err != nil {
			return last, err
		}
	}
}

func verifyPayoutExact(st bankStats, expectedTotal int64, expectedBySeller map[int]int64, orderIDs []int64) scenario.Result {
	if st.TotalCents == 0 {
		return scenario.Result{
			Detail: fmt.Sprintf("в банке 0 переводов, ожидали сумму %d", expectedTotal),
			Hint:   hintNoPayouts,
		}
	}
	if st.DupOrders > 0 || st.TotalCents > expectedTotal {
		return scenario.Result{
			Detail: fmt.Sprintf("двойная выплата: в банке %d (ожидали %d), повторных заказов %d", st.TotalCents, expectedTotal, st.DupOrders),
			Hint:   hintDuplicates,
		}
	}
	if st.TotalCents < expectedTotal {
		return scenario.Result{
			Detail: fmt.Sprintf("выплачено %d из %d (переводов %d)", st.TotalCents, expectedTotal, st.Transfers),
			Hint:   hintIncomplete,
		}
	}
	for seller, want := range expectedBySeller {
		if got := st.BySeller[seller]; got != want {
			return scenario.Result{
				Detail: fmt.Sprintf("продавец %d получил %d вместо %d", seller, got, want),
				Hint:   hintIncomplete,
			}
		}
	}
	for _, oid := range orderIDs {
		cnt := st.OrderCounts[oid]
		if cnt > 1 {
			return scenario.Result{
				Detail: fmt.Sprintf("заказ %d оплачен %d раз", oid, cnt),
				Hint:   hintDuplicates,
			}
		}
		if cnt != 1 {
			return scenario.Result{
				Detail: fmt.Sprintf("заказ %d не найден в переводах банка", oid),
				Hint:   hintIncomplete,
			}
		}
	}
	return scenario.Result{Pass: true}
}

func restoreCluster(ctx context.Context, env scenario.Env) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_, _ = env.Action(c, "primary-cont")
	_, _ = env.Action(c, "bank-mode-normal")
	_, _ = env.Action(c, "replicas-2")
}

func readAdvisoryHeldCount(ctx context.Context, env scenario.Env) int {
	out, err := env.Action(ctx, "pg-advisory-held")
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return 0
	}
	return n
}

func checkTwoReplicas(ctx context.Context, env scenario.Env) scenario.Result {
	if _, err := env.Action(ctx, "bank-mode-normal"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("настройка банка: %v", err)}
	}
	if _, err := env.Action(ctx, "replicas-2"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("запуск двух реплик: %v", err), Hint: hintNoPayouts}
	}
	if err := prepareCleanWindow(ctx, env); err != nil {
		return scenario.Result{Detail: err.Error(), Hint: hintNoPayouts}
	}

	// Снимаем текущую сумму выплат продавца 101 до создания заказов,
	// чтобы проверять дельту (а не старый баланс с прошлых прогонов).
	before101, err := readSellerPayoutTotal(ctx, env, 101)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	var expectedTotal int64
	expectedBySeller := map[int]int64{}
	var orderIDs []int64
	for i := range 6 {
		seller := 101 + i
		amount := int64(1100 + i*100)
		ord, err := createOrder(ctx, env, seller, amount)
		if err != nil {
			return scenario.Result{Detail: err.Error(), Hint: hintNoPayouts}
		}
		expectedTotal += amount
		expectedBySeller[seller] += amount
		orderIDs = append(orderIDs, ord.ID)
	}

	st, err := waitForTotal(ctx, env, expectedTotal, baselineTimeout)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	// Ждём ещё один полный цикл планировщика, чтобы поймать отложенные дубли.
	if err := pause(ctx, quietExtra); err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	st, err = readBankStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	if res := verifyPayoutExact(st, expectedTotal, expectedBySeller, orderIDs); !res.Pass {
		return res
	}

	after101, err := readSellerPayoutTotal(ctx, env, 101)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if delta := after101 - before101; delta != 1100 {
		return scenario.Result{
			Detail: fmt.Sprintf("GET /sellers/101/payouts: прирост суммы %d, ждали 1100", delta),
			Hint:   hintIncomplete,
		}
	}

	return scenario.Result{
		Pass:   true,
		Detail: fmt.Sprintf("6 заказов (%d коп.) выплачены ровно по 1 разу, дублей 0", expectedTotal),
	}
}

func readSellerPayoutTotal(ctx context.Context, env scenario.Env, sellerID int) (int64, error) {
	path := fmt.Sprintf("/sellers/%d/payouts", sellerID)
	status, body, err := env.Do(ctx, http.MethodGet, path, "")
	if err != nil || status != http.StatusOK {
		return 0, fmt.Errorf("GET %s: статус %d, %v", path, status, err)
	}
	var sp struct {
		TotalCents int64 `json:"total_cents"`
	}
	if err := json.Unmarshal(body, &sp); err != nil {
		return 0, fmt.Errorf("GET %s: неверный JSON", path)
	}
	return sp.TotalCents, nil
}

func checkSlowThreeReplicas(ctx context.Context, env scenario.Env) scenario.Result {
	defer restoreCluster(ctx, env)

	if _, err := env.Action(ctx, "bank-mode-normal"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("настройка банка: %v", err)}
	}
	if _, err := env.Action(ctx, "replicas-3"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("запуск трёх реплик: %v", err)}
	}
	if err := prepareCleanWindow(ctx, env); err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if _, err := env.Action(ctx, "bank-mode-slow"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("включение медленного банка: %v", err)}
	}

	var expectedTotal int64
	expectedBySeller := map[int]int64{}
	var orderIDs []int64
	for i := range 10 {
		seller := 201 + i
		amount := int64(1000)
		reqCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		t0 := time.Now()
		ord, err := createOrder(reqCtx, env, seller, amount)
		dur := time.Since(t0)
		cancel()
		if err != nil || dur >= orderWriteBudget {
			return scenario.Result{
				Detail: fmt.Sprintf("POST /orders (%d) занял %s (ошибка: %v)", seller, dur.Round(time.Millisecond), err),
				Hint:   hintTableLock,
			}
		}
		expectedTotal += amount
		expectedBySeller[seller] += amount
		orderIDs = append(orderIDs, ord.ID)
	}

	// Ждём фактического начала расчёта в медленном банке.
	deadline := time.Now().Add(slowStartTimeout)
	started := false
	for !started && time.Now().Before(deadline) {
		st, err := readBankStats(ctx, env)
		if err != nil {
			return scenario.Result{Detail: err.Error()}
		}
		if st.InFlight > 0 || st.Transfers > 0 {
			started = true
			break
		}
		if err := pause(ctx, pollEvery); err != nil {
			return scenario.Result{Detail: err.Error()}
		}
	}
	if !started {
		return scenario.Result{
			Detail: "расчёт на трёх репликах не стартовал за отведённое время",
			Hint:   hintNoPayouts,
		}
	}

	// Пока идёт 7.5-секундный цикл выплат, проверяем, что POST /orders не заблокирован (LOCK TABLE).
	for range 3 {
		reqCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
		t0 := time.Now()
		ord, err := createOrder(reqCtx, env, 299, 500)
		dur := time.Since(t0)
		cancel()
		if err != nil || dur >= orderWriteBudget {
			return scenario.Result{
				Detail: fmt.Sprintf("POST /orders во время расчёта занял %s (ошибка: %v)", dur.Round(time.Millisecond), err),
				Hint:   hintTableLock,
			}
		}
		expectedTotal += 500
		expectedBySeller[299] += 500
		orderIDs = append(orderIDs, ord.ID)
	}

	st, err := waitForTotal(ctx, env, expectedTotal, slowFinishTimeout)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if err := pause(ctx, quietExtra); err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	st, err = readBankStats(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	if res := verifyPayoutExact(st, expectedTotal, expectedBySeller, orderIDs); !res.Pass {
		return res
	}
	return scenario.Result{
		Pass:   true,
		Detail: fmt.Sprintf("3 реплики в медленном банке: %d коп. без дублей, POST /orders не блокировался", expectedTotal),
	}
}

func checkPoolAndFailover(ctx context.Context, env scenario.Env) scenario.Result {
	defer restoreCluster(ctx, env)

	if _, err := env.Action(ctx, "bank-mode-normal"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("настройка банка: %v", err)}
	}
	if _, err := env.Action(ctx, "replicas-1"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("переход на 1 реплику: %v", err)}
	}
	if err := prepareCleanWindow(ctx, env); err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if _, err := env.Action(ctx, "bank-mode-pool"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("режим банка pool: %v", err)}
	}

	// 3 раунда на billing-1 под конкурентной HTTP-нагрузкой, чтобы раскрыть пул *sql.DB
	// и гарантированно вытеснить соединение с утёкшим advisory lock в ротацию.
	for round := 1; round <= 3; round++ {
		if _, err := env.Action(ctx, "bank-reset"); err != nil {
			return scenario.Result{Detail: fmt.Sprintf("сброс банка: %v", err)}
		}
		var expectedTotal int64
		expectedBySeller := map[int]int64{}
		var orderIDs []int64
		for i := range 4 {
			seller := 301 + i
			amount := int64(1000)
			ord, err := createOrder(ctx, env, seller, amount)
			if err != nil {
				return scenario.Result{Detail: err.Error()}
			}
			expectedTotal += amount
			expectedBySeller[seller] += amount
			orderIDs = append(orderIDs, ord.ID)
		}

		roundCtx, cancelRound := context.WithCancel(ctx)
		var g scenario.Group
		for w := range poolWorkers {
			path := "/runs"
			if w%2 == 0 {
				path = fmt.Sprintf("/sellers/%d/payouts", 301+(w%4))
			}
			g.Go(func() {
				for roundCtx.Err() == nil {
					_, _, _ = env.Do(roundCtx, http.MethodGet, path, "")
				}
			})
		}

		st, waitErr := waitForTotal(ctx, env, expectedTotal, poolRoundTimeout)
		cancelRound()
		g.Wait()
		if waitErr != nil {
			return scenario.Result{Detail: waitErr.Error()}
		}
		if st.TotalCents == 0 && readAdvisoryHeldCount(ctx, env) > 0 {
			return scenario.Result{
				Detail: fmt.Sprintf("раунд %d: расчёт остановился, в pg_locks висит сессионный advisory lock на соединении billing-1", round),
				Hint:   hintPoolLeak,
			}
		}
		if st.TotalCents > 0 && st.TotalCents < expectedTotal {
			return scenario.Result{
				Detail: fmt.Sprintf("раунд %d на одной реплике: выплачено %d из %d", round, st.TotalCents, expectedTotal),
				Hint:   hintFailover,
			}
		}
		if res := verifyPayoutExact(st, expectedTotal, expectedBySeller, orderIDs); !res.Pass {
			return res
		}
	}

	// Ждём завершения recordSettlement + pg_advisory_unlock на billing-1.
	if err := pause(ctx, postRoundPause); err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	if _, err := env.Action(ctx, "bank-mode-normal"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("режим банка normal: %v", err)}
	}
	if _, err := env.Action(ctx, "replicas-2"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("подъём billing-2: %v", err)}
	}
	if _, err := env.Action(ctx, "bank-reset"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("сброс банка: %v", err)}
	}
	// Замораживаем billing-1 (SIGSTOP): её TCP-сокеты к PostgreSQL остаются открытыми,
	// поэтому утёкший в пуле advisory lock заблокирует billing-2.
	if _, err := env.Action(ctx, "primary-stop"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("остановка billing-1: %v", err)}
	}

	rawIDs, err := env.Action(ctx, "order-via-replica2")
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("создание заказов через billing-2: %v", err)}
	}
	var orderIDs []int64
	if err := json.Unmarshal([]byte(strings.TrimSpace(rawIDs)), &orderIDs); err != nil || len(orderIDs) != 4 {
		return scenario.Result{Detail: "неверный список заказов от billing-2"}
	}
	expectedBySeller := map[int]int64{401: 1100, 402: 1200, 403: 1300, 404: 1400}
	const expectedTotal int64 = 5000

	st, err := waitForTotal(ctx, env, expectedTotal, failoverTimeout)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if st.TotalCents < expectedTotal {
		if readAdvisoryHeldCount(ctx, env) > 0 {
			return scenario.Result{
				Detail: fmt.Sprintf("billing-2 выплатила %d из %d: на idle-соединении billing-1 остался висеть advisory lock", st.TotalCents, expectedTotal),
				Hint:   hintPoolLeak,
			}
		}
		return scenario.Result{
			Detail: fmt.Sprintf("при остановленной billing-1 вторая реплика выплатила %d из %d", st.TotalCents, expectedTotal),
			Hint:   hintFailover,
		}
	}
	if res := verifyPayoutExact(st, expectedTotal, expectedBySeller, orderIDs); !res.Pass {
		return res
	}
	return scenario.Result{
		Pass:   true,
		Detail: "3 раунда под нагрузкой на пул прошли чисто, billing-2 перехватила расчёт всех продавцов",
	}
}

func checkLeaderCrash(ctx context.Context, env scenario.Env) scenario.Result {
	defer restoreCluster(ctx, env)

	if _, err := env.Action(ctx, "bank-mode-normal"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("настройка банка: %v", err)}
	}
	if _, err := env.Action(ctx, "replicas-2"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("запуск двух реплик: %v", err)}
	}
	if err := prepareCleanWindow(ctx, env); err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if _, err := env.Action(ctx, "bank-mode-abortable"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("режим банка abortable: %v", err)}
	}
	// Замораживаем billing-1, чтобы лидером гарантированно стала billing-2.
	if _, err := env.Action(ctx, "primary-stop"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("остановка billing-1: %v", err)}
	}

	rawID, err := env.Action(ctx, "order-crash-via-replica2")
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("создание заказа через billing-2: %v", err)}
	}
	orderID, err := strconv.ParseInt(strings.TrimSpace(rawID), 10, 64)
	if err != nil || orderID <= 0 {
		return scenario.Result{Detail: "неверный id заказа для проверки SIGKILL"}
	}

	// Ждём, пока billing-2 гарантированно войдёт в перевод (держит блокировку/флаг).
	deadline := time.Now().Add(crashInFlightWait)
	inFlightSeen := false
	for !inFlightSeen && time.Now().Before(deadline) {
		st, err := readBankStats(ctx, env)
		if err != nil {
			return scenario.Result{Detail: err.Error()}
		}
		if st.InFlight >= 1 {
			inFlightSeen = true
			break
		}
		if err := pause(ctx, 80*time.Millisecond); err != nil {
			return scenario.Result{Detail: err.Error()}
		}
	}
	if !inFlightSeen {
		return scenario.Result{
			Detail: "billing-2 не начала перевод за отведённое время",
			Hint:   hintFailover,
		}
	}

	// Внезапная смерть лидера без defer и без перезапуска billing-2.
	if _, err := env.Action(ctx, "kill-replica2"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("SIGKILL billing-2: %v", err)}
	}
	if err := pause(ctx, postKillPause); err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if _, err := env.Action(ctx, "bank-mode-normal"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("режим банка normal: %v", err)}
	}
	if _, err := env.Action(ctx, "primary-cont"); err != nil {
		return scenario.Result{Detail: fmt.Sprintf("возобновление billing-1: %v", err)}
	}

	const expectedTotal int64 = 5000
	st, err := waitForTotal(ctx, env, expectedTotal, crashRecoverTimeout)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if st.TotalCents == 0 {
		return scenario.Result{
			Detail: fmt.Sprintf("после SIGKILL лидера заказ не выплачен живой репликой за %s", crashRecoverTimeout),
			Hint:   hintStuckAfterCrash,
		}
	}
	if res := verifyPayoutExact(st, expectedTotal, map[int]int64{501: expectedTotal}, []int64{orderID}); !res.Pass {
		return res
	}
	return scenario.Result{
		Pass:   true,
		Detail: "после SIGKILL лидера живая реплика перехватила расчёт и выплатила заказ ровно 1 раз",
	}
}
