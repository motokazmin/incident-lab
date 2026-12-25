package doublecharge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"incident-lab/platform/scenario"
)

const (
	maxCounter     = 1 << 40
	drainTimeout   = 5 * time.Second
	drainPollEvery = 50 * time.Millisecond

	concurrentRounds = 8
	concurrentBurst  = 10

	throughputRate   = 15
	throughputWindow = 5 * time.Second
	throughputMinOK  = 50
	throughputMaxP95 = 600 * time.Millisecond

	durableLoadRate = 10
	durableLoadTime = 3 * time.Second
)

// runSeq гарантирует уникальные ключи при повторных кликах «Проверить починку» на одном стенде.
var runSeq atomic.Uint64

func nextRunPrefix() string {
	return fmt.Sprintf("chk-%d-%d", time.Now().UnixNano(), runSeq.Add(1))
}

type pspStats struct {
	charges  int64
	amount   int64
	inFlight int64
}

type pspRecord struct {
	accountID   int64
	amountCents int64
}

type paymentResp struct {
	PaymentID   int64  `json:"payment_id"`
	AccountID   int64  `json:"account_id"`
	CustomerID  int64  `json:"customer_id"`
	AmountCents int64  `json:"amount_cents"`
	ChargeID    string `json:"charge_id"`
	Status      string `json:"status"`
}

type accountResp struct {
	AccountID    int64 `json:"account_id"`
	CustomerID   int64 `json:"customer_id"`
	BalanceCents int64 `json:"balance_cents"`
}

func isOKStatus(st int) bool {
	return st == http.StatusOK || st == http.StatusCreated
}

func isInFlightStatus(st int) bool {
	switch st {
	case http.StatusConflict, http.StatusLocked, http.StatusTooEarly, http.StatusTooManyRequests:
		return true
	}
	return false
}

func readPSPStats(ctx context.Context, env scenario.Env) (pspStats, error) {
	out, err := env.Action(ctx, "psp-stats")
	if err != nil {
		return pspStats{}, fmt.Errorf("платёжный шлюз не ответил")
	}
	f := strings.Fields(out)
	if len(f) != 3 {
		return pspStats{}, fmt.Errorf("платёжный шлюз ответил не по форме")
	}
	var v [3]int64
	for i, s := range f {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n < 0 || n > maxCounter {
			return pspStats{}, fmt.Errorf("платёжный шлюз ответил не по форме")
		}
		v[i] = n
	}
	return pspStats{charges: v[0], amount: v[1], inFlight: v[2]}, nil
}

func readPSPRecent(ctx context.Context, env scenario.Env) (map[string]pspRecord, error) {
	out, err := env.Action(ctx, "psp-recent")
	if err != nil {
		return nil, fmt.Errorf("платёжный шлюз не отдал журнал списаний")
	}
	res := make(map[string]pspRecord)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		acc, err1 := strconv.ParseInt(f[1], 10, 64)
		amt, err2 := strconv.ParseInt(f[2], 10, 64)
		if err1 != nil || err2 != nil || acc <= 0 || amt <= 0 {
			continue
		}
		res[f[0]] = pspRecord{accountID: acc, amountCents: amt}
	}
	return res, nil
}

func waitPSPDrain(ctx context.Context, env scenario.Env) (pspStats, error) {
	deadline := time.Now().Add(drainTimeout)
	for {
		st, err := readPSPStats(ctx, env)
		if err != nil {
			return pspStats{}, err
		}
		if st.inFlight == 0 {
			return st, nil
		}
		if time.Now().After(deadline) {
			return st, fmt.Errorf("в платёжном шлюзе зависли незавершённые списания (%d в полёте)", st.inFlight)
		}
		select {
		case <-ctx.Done():
			return st, ctx.Err()
		case <-time.After(drainPollEvery):
		}
	}
}

func getBalance(ctx context.Context, env scenario.Env, accountID int64) (int64, error) {
	st, body, err := env.Do(ctx, http.MethodGet, fmt.Sprintf("/accounts/%d", accountID), "")
	if err != nil {
		return 0, fmt.Errorf("не удалось прочитать баланс счёта %d: %v", accountID, err)
	}
	if st != http.StatusOK {
		return 0, fmt.Errorf("GET /accounts/%d вернул %d", accountID, st)
	}
	var a accountResp
	if err := json.Unmarshal(body, &a); err != nil {
		return 0, fmt.Errorf("неверный JSON от GET /accounts/%d", accountID)
	}
	return a.BalanceCents, nil
}

func postPayment(ctx context.Context, env scenario.Env, accountID, amountCents int64, key string) (int, paymentResp, error) {
	body := fmt.Sprintf(`{"account_id":%d,"customer_id":%d,"amount_cents":%d}`, accountID, accountID, amountCents)
	st, raw, err := env.Do(ctx, http.MethodPost, "/payments", body,
		scenario.Header{Name: "Idempotency-Key", Value: key},
		scenario.Header{Name: "Content-Type", Value: "application/json"},
	)
	if err != nil {
		return 0, paymentResp{}, err
	}
	var resp paymentResp
	_ = json.Unmarshal(raw, &resp)
	return st, resp, nil
}

func verifyChargeInRecent(recent map[string]pspRecord, chargeID string, wantAcc, wantAmt int64) bool {
	rec, ok := recent[chargeID]
	return ok && rec.accountID == wantAcc && rec.amountCents == wantAmt
}

// checkSequential проверяет последовательный повтор (сразу и после 30 других платежей),
// подлинность списания в PSP, отсутствие двойного начисления на баланс и контракт ответа.
func checkSequential(ctx context.Context, env scenario.Env) scenario.Result {
	if _, err := env.Action(ctx, "psp-normal"); err != nil {
		return scenario.Result{Detail: "не удалось перевести платёжный шлюз в штатный режим"}
	}
	st0, err := waitPSPDrain(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	run := nextRunPrefix()
	const (
		acc1 = 901
		amt1 = 1700
	)
	key1 := run + "-seq-1"

	bal0, err := getBalance(ctx, env, acc1)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	s1, p1, err := postPayment(ctx, env, acc1, amt1, key1)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("первый платёж: %v", err)}
	}
	if !isOKStatus(s1) || p1.PaymentID <= 0 || p1.ChargeID == "" {
		return scenario.Result{Detail: fmt.Sprintf("первый платёж вернул статус %d (payment_id=%d, charge_id=%q)", s1, p1.PaymentID, p1.ChargeID), Hint: hintReplayContract}
	}

	s2, p2, err := postPayment(ctx, env, acc1, amt1, key1)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("повторный платёж: %v", err)}
	}

	st1, err := waitPSPDrain(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	dCharges := st1.charges - st0.charges
	dAmount := st1.amount - st0.amount
	if dCharges == 0 {
		return scenario.Result{Detail: "платёжный шлюз не получил ни одного списания", Hint: hintStub}
	}
	if dCharges > 1 {
		return scenario.Result{Detail: fmt.Sprintf("при повторе того же ключа шлюз списал %d раза (сумма %d)", dCharges, dAmount), Hint: hintDoubleCharge}
	}
	if dAmount != amt1 {
		return scenario.Result{Detail: fmt.Sprintf("шлюз списал %d центов вместо %d", dAmount, amt1), Hint: hintStub}
	}
	recent, err := readPSPRecent(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if !verifyChargeInRecent(recent, p1.ChargeID, acc1, amt1) {
		return scenario.Result{Detail: fmt.Sprintf("charge_id %q не найден в журнале шлюза для счёта %d на сумму %d", p1.ChargeID, acc1, amt1), Hint: hintStub}
	}
	if !isOKStatus(s2) {
		return scenario.Result{Detail: fmt.Sprintf("повтор завершённого платежа вернул статус %d вместо 200/201", s2), Hint: hintReplayContract}
	}
	if p2.PaymentID != p1.PaymentID || p2.ChargeID != p1.ChargeID {
		return scenario.Result{Detail: fmt.Sprintf("повтор вернул другие ID: (%d, %q) вместо (%d, %q)", p2.PaymentID, p2.ChargeID, p1.PaymentID, p1.ChargeID), Hint: hintReplayContract}
	}
	bal1, err := getBalance(ctx, env, acc1)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if bal1-bal0 != amt1 {
		return scenario.Result{Detail: fmt.Sprintf("баланс счёта %d вырос на %d вместо %d", acc1, bal1-bal0, amt1), Hint: hintBalanceMismatch}
	}

	// 30 других уникальных платежей (пачками по 4) — ловит кеш только последнего ключа или кольцевой буфер,
	// не доводя глобальный мьютекс до таймаута раньше checkThroughput.
	const (
		otherCount = 30
		otherAmt   = 1100
		batchSize  = 4
	)
	for base := 0; base < otherCount; base += batchSize {
		n := min(batchSize, otherCount-base)
		var (
			g    scenario.Group
			mu   sync.Mutex
			fail string
		)
		for j := range n {
			idx := base + j
			acc := int64(902 + idx)
			key := fmt.Sprintf("%s-other-%d", run, idx)
			g.Go(func() {
				st, pr, err := postPayment(ctx, env, acc, otherAmt, key)
				if err != nil || !isOKStatus(st) || pr.PaymentID <= 0 || pr.ChargeID == "" {
					mu.Lock()
					if fail == "" {
						fail = fmt.Sprintf("уникальный платёж #%d: статус %d, err=%v", idx, st, err)
					}
					mu.Unlock()
				}
			})
		}
		g.Wait()
		if fail != "" {
			return scenario.Result{Detail: fail}
		}
	}

	st2, err := waitPSPDrain(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if got := st2.charges - st1.charges; got != otherCount {
		return scenario.Result{Detail: fmt.Sprintf("на %d уникальных платежах шлюз получил %d списаний", otherCount, got), Hint: hintStub}
	}
	if gotAmt := st2.amount - st1.amount; gotAmt != otherCount*otherAmt {
		return scenario.Result{Detail: fmt.Sprintf("на %d уникальных платежах шлюз списал %d вместо %d", otherCount, gotAmt, otherCount*otherAmt), Hint: hintStub}
	}

	// Повтор самого первого ключа после 30 других платежей.
	s3, p3, err := postPayment(ctx, env, acc1, amt1, key1)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("повтор старого ключа: %v", err)}
	}
	st3, err := waitPSPDrain(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if d := st3.charges - st2.charges; d > 0 {
		return scenario.Result{Detail: fmt.Sprintf("после 30 других платежей старый ключ снова списался (%d раз)", d), Hint: hintNotDurable}
	}
	if !isOKStatus(s3) || p3.PaymentID != p1.PaymentID || p3.ChargeID != p1.ChargeID {
		return scenario.Result{Detail: fmt.Sprintf("повтор старого ключа вернул статус %d (%d, %q) вместо (%d, %q)", s3, p3.PaymentID, p3.ChargeID, p1.PaymentID, p1.ChargeID), Hint: hintReplayContract}
	}
	bal2, err := getBalance(ctx, env, acc1)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if bal2 != bal1 {
		return scenario.Result{Detail: fmt.Sprintf("повтор старого ключа изменил баланс счёта %d на %d", acc1, bal2-bal1), Hint: hintBalanceMismatch}
	}

	return scenario.Result{Pass: true, Detail: fmt.Sprintf("повтор сразу и после %d платежей вернул payment=%d charge=%s без лишних списаний", otherCount, p1.PaymentID, p1.ChargeID)}
}

// checkDistinctSameAmount проверяет, что два платежа на один счёт и одну сумму с РАЗНЫМИ ключами
// (как последовательно, так и одновременно) оба реально списываются в PSP и зачисляются на баланс.
func checkDistinctSameAmount(ctx context.Context, env scenario.Env) scenario.Result {
	st0, err := waitPSPDrain(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	run := nextRunPrefix()
	const (
		acc = 932
		amt = 2300
	)
	bal0, err := getBalance(ctx, env, acc)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	// Последовательная пара на один счёт и сумму с разными ключами.
	sa, pa, err := postPayment(ctx, env, acc, amt, run+"-dist-a")
	if err != nil || !isOKStatus(sa) || pa.ChargeID == "" {
		return scenario.Result{Detail: fmt.Sprintf("первое пополнение счёта %d: статус %d, err=%v", acc, sa, err)}
	}
	sb, pb, err := postPayment(ctx, env, acc, amt, run+"-dist-b")
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("второе пополнение счёта %d: %v", acc, err)}
	}
	st1, err := waitPSPDrain(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if !isOKStatus(sb) || st1.charges-st0.charges != 2 || pa.ChargeID == pb.ChargeID || pa.PaymentID == pb.PaymentID {
		return scenario.Result{
			Detail: fmt.Sprintf("два разных ключа на один счёт/сумму: статусы %d/%d, списаний %d, charge=%q/%q",
				sa, sb, st1.charges-st0.charges, pa.ChargeID, pb.ChargeID),
			Hint: hintDistinctBlocked,
		}
	}
	if st1.amount-st0.amount != 2*amt {
		return scenario.Result{Detail: fmt.Sprintf("сумма списаний %d вместо %d", st1.amount-st0.amount, 2*amt), Hint: hintStub}
	}
	bal1, err := getBalance(ctx, env, acc)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if bal1-bal0 != 2*amt {
		return scenario.Result{Detail: fmt.Sprintf("баланс счёта %d вырос на %d вместо %d", acc, bal1-bal0, 2*amt), Hint: hintBalanceMismatch}
	}

	// Одновременная пара на тот же счёт и сумму с разными ключами — ловит per-account singleflight.
	var (
		g       scenario.Group
		ready   = make(chan struct{}, 2)
		start   = make(chan struct{})
		sc, sd  int
		pc, pd  paymentResp
		ec, ed  error
	)
	g.Go(func() {
		ready <- struct{}{}
		<-start
		sc, pc, ec = postPayment(ctx, env, acc, amt, run+"-dist-c")
	})
	g.Go(func() {
		ready <- struct{}{}
		<-start
		sd, pd, ed = postPayment(ctx, env, acc, amt, run+"-dist-d")
	})
	<-ready
	<-ready
	close(start)
	g.Wait()
	st2, err := waitPSPDrain(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if ec != nil || ed != nil || !isOKStatus(sc) || !isOKStatus(sd) || st2.charges-st1.charges != 2 || pc.ChargeID == pd.ChargeID || pc.PaymentID == pd.PaymentID {
		return scenario.Result{
			Detail: fmt.Sprintf("одновременные платежи с разными ключами на счёт %d: статусы %d/%d, списаний %d, charge=%q/%q",
				acc, sc, sd, st2.charges-st1.charges, pc.ChargeID, pd.ChargeID),
			Hint: hintDistinctBlocked,
		}
	}
	if st2.amount-st1.amount != 2*amt {
		return scenario.Result{Detail: fmt.Sprintf("сумма одновременных списаний %d вместо %d", st2.amount-st1.amount, 2*amt), Hint: hintStub}
	}
	bal2, err := getBalance(ctx, env, acc)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if bal2-bal1 != 2*amt {
		return scenario.Result{Detail: fmt.Sprintf("баланс после одновременных пополнений вырос на %d вместо %d", bal2-bal1, 2*amt), Hint: hintBalanceMismatch}
	}
	recent, err := readPSPRecent(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	for _, cid := range []string{pa.ChargeID, pb.ChargeID, pc.ChargeID, pd.ChargeID} {
		if !verifyChargeInRecent(recent, cid, acc, amt) {
			return scenario.Result{Detail: fmt.Sprintf("charge_id %q не подтверждён в журнале шлюза", cid), Hint: hintStub}
		}
	}
	return scenario.Result{Pass: true, Detail: "4 платежа с разными ключами на один счёт и сумму прошли раздельно (последовательно и одновременно)"}
}

// checkConcurrent запускает 8 раундов по 10 одновременных запросов с одним ключом через барьер.
// Принимает любой валидный микс ответов (ожидание 200/201 и/или fail-fast 409/423/425/429),
// если PSP списал ровно 1 раз, баланс вырос на 1×сумму и последующий повтор возвращает ID победителя.
func checkConcurrent(ctx context.Context, env scenario.Env) scenario.Result {
	run := nextRunPrefix()
	const amt = 3100

	for round := range concurrentRounds {
		st0, err := waitPSPDrain(ctx, env)
		if err != nil {
			return scenario.Result{Detail: err.Error()}
		}
		acc := int64(933 + round)
		key := fmt.Sprintf("%s-race-%d", run, round)
		bal0, err := getBalance(ctx, env, acc)
		if err != nil {
			return scenario.Result{Detail: err.Error()}
		}

		type outcome struct {
			status int
			resp   paymentResp
			err    error
		}
		results := make([]outcome, concurrentBurst)
		ready := make(chan struct{}, concurrentBurst)
		start := make(chan struct{})
		var g scenario.Group
		for i := range concurrentBurst {
			idx := i
			g.Go(func() {
				ready <- struct{}{}
				<-start
				st, pr, err := postPayment(ctx, env, acc, amt, key)
				results[idx] = outcome{status: st, resp: pr, err: err}
			})
		}
		for range concurrentBurst {
			<-ready
		}
		close(start)
		g.Wait()

		st1, err := waitPSPDrain(ctx, env)
		if err != nil {
			return scenario.Result{Detail: err.Error()}
		}
		dCharges := st1.charges - st0.charges
		dAmount := st1.amount - st0.amount
		if dCharges == 0 {
			return scenario.Result{Detail: fmt.Sprintf("раунд %d: шлюз не получил ни одного списания", round+1), Hint: hintStub}
		}
		if dCharges > 1 {
			return scenario.Result{
				Detail: fmt.Sprintf("раунд %d: из %d одновременных запросов с одним ключом в шлюз ушло %d списаний", round+1, concurrentBurst, dCharges),
				Hint:   hintRaceCharge,
			}
		}
		if dAmount != amt {
			return scenario.Result{Detail: fmt.Sprintf("раунд %d: списана сумма %d вместо %d", round+1, dAmount, amt), Hint: hintStub}
		}

		var (
			okCount     int
			inFlightCnt int
			winID       int64
			winCharge   string
		)
		for _, o := range results {
			if o.err != nil {
				return scenario.Result{Detail: fmt.Sprintf("раунд %d: ошибка запроса в гонке: %v", round+1, o.err)}
			}
			switch {
			case isOKStatus(o.status):
				okCount++
				if o.resp.PaymentID <= 0 || o.resp.ChargeID == "" {
					return scenario.Result{Detail: fmt.Sprintf("раунд %d: пустые ID в успешном ответе %+v", round+1, o.resp), Hint: hintReplayContract}
				}
				if winID == 0 {
					winID, winCharge = o.resp.PaymentID, o.resp.ChargeID
				} else if o.resp.PaymentID != winID || o.resp.ChargeID != winCharge {
					return scenario.Result{
						Detail: fmt.Sprintf("раунд %d: успешные ответы разошлись: (%d, %q) vs (%d, %q)", round+1, o.resp.PaymentID, o.resp.ChargeID, winID, winCharge),
						Hint:   hintReplayContract,
					}
				}
			case isInFlightStatus(o.status):
				inFlightCnt++
			default:
				return scenario.Result{
					Detail: fmt.Sprintf("раунд %d: неожиданный статус %d в одновременном залпе (допустимы 200/201 и 409/423/425/429)", round+1, o.status),
					Hint:   hintReplayContract,
				}
			}
		}
		if okCount == 0 {
			return scenario.Result{Detail: fmt.Sprintf("раунд %d: ни один из %d запросов не завершился 200/201", round+1, concurrentBurst), Hint: hintReplayContract}
		}

		recent, err := readPSPRecent(ctx, env)
		if err != nil {
			return scenario.Result{Detail: err.Error()}
		}
		if !verifyChargeInRecent(recent, winCharge, acc, amt) {
			return scenario.Result{Detail: fmt.Sprintf("раунд %d: charge_id %q не подтверждён в шлюзе", round+1, winCharge), Hint: hintStub}
		}
		bal1, err := getBalance(ctx, env, acc)
		if err != nil {
			return scenario.Result{Detail: err.Error()}
		}
		if bal1-bal0 != amt {
			return scenario.Result{Detail: fmt.Sprintf("раунд %d: баланс счёта %d вырос на %d вместо %d", round+1, acc, bal1-bal0, amt), Hint: hintBalanceMismatch}
		}

		// Контрольный последовательный повтор после завершения залпа — отделяет fail-fast 409 от «вечного 409».
		sr, pr, err := postPayment(ctx, env, acc, amt, key)
		if err != nil {
			return scenario.Result{Detail: fmt.Sprintf("раунд %d: контрольный повтор: %v", round+1, err)}
		}
		st2, err := waitPSPDrain(ctx, env)
		if err != nil {
			return scenario.Result{Detail: err.Error()}
		}
		if d := st2.charges - st1.charges; d > 0 {
			return scenario.Result{Detail: fmt.Sprintf("раунд %d: повтор после гонки списал ещё %d раз", round+1, d), Hint: hintDoubleCharge}
		}
		if !isOKStatus(sr) || pr.PaymentID != winID || pr.ChargeID != winCharge {
			return scenario.Result{
				Detail: fmt.Sprintf("раунд %d: повтор после гонки вернул статус %d (%d, %q) вместо (%d, %q)", round+1, sr, pr.PaymentID, pr.ChargeID, winID, winCharge),
				Hint:   hintReplayContract,
			}
		}
		bal2, err := getBalance(ctx, env, acc)
		if err != nil {
			return scenario.Result{Detail: err.Error()}
		}
		if bal2 != bal1 {
			return scenario.Result{Detail: fmt.Sprintf("раунд %d: повтор после гонки изменил баланс на %d", round+1, bal2-bal1), Hint: hintBalanceMismatch}
		}
		_ = inFlightCnt
	}

	return scenario.Result{Pass: true, Detail: fmt.Sprintf("%d раундов по %d одновременных запросов: строго 1 списание на ключ", concurrentRounds, concurrentBurst)}
}

// checkThroughput прогоняет 15 уникальных платежей/с за 5 с: ловит глобальный мьютекс / LOCK TABLE вокруг PSP.
func checkThroughput(ctx context.Context, env scenario.Env) scenario.Result {
	st0, err := waitPSPDrain(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	const amt = 1300
	prof := scenario.LoadProfile{
		RatePerSec: throughputRate,
		Requests: []scenario.Request{{
			Weight:  1,
			Method:  http.MethodPost,
			Path:    "/payments",
			Body:    fmt.Sprintf(`{"account_id":{id},"customer_id":{id},"amount_cents":%d}`, amt),
			Headers: map[string]string{"Idempotency-Key": "chk-tp-{seq}", "Content-Type": "application/json"},
			IDs:     scenario.IDs(901, 940),
		}},
	}
	st, err := env.RunLoad(ctx, prof, throughputWindow)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	st1, err := waitPSPDrain(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	summary := fmt.Sprintf("уникальные платежи: %d из %d успешно, p95 %d мс, в шлюзе %d списаний",
		st.OK, st.Sent, st.P95.Milliseconds(), st1.charges-st0.charges)
	if st.Failed > 0 || st.P95 > throughputMaxP95 {
		return scenario.Result{Detail: summary, Hint: hintGlobalLock}
	}
	if st.OK < throughputMinOK {
		return scenario.Result{Detail: summary}
	}
	if st1.charges-st0.charges != int64(st.OK) || st1.amount-st0.amount != int64(st.OK)*amt {
		return scenario.Result{Detail: summary, Hint: hintStub}
	}
	return scenario.Result{Pass: true, Detail: summary}
}

// checkPSPFailure переводит шлюз в 503 (деньги гарантированно не списаны), проверяет ошибку и неизменный баланс,
// затем возвращает шлюз в норму и требует, чтобы повтор с тем же ключом прошёл успешно.
func checkPSPFailure(ctx context.Context, env scenario.Env) scenario.Result {
	st0, err := waitPSPDrain(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	run := nextRunPrefix()
	const (
		acc = 945
		amt = 4100
	)
	key := run + "-psp-503"
	bal0, err := getBalance(ctx, env, acc)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	if _, err := env.Action(ctx, "psp-fail-503"); err != nil {
		return scenario.Result{Detail: "не удалось перевести шлюз в режим 503"}
	}
	restored := false
	restore := func() error {
		if restored {
			return nil
		}
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, err := env.Action(c, "psp-normal")
		if err == nil {
			restored = true
		}
		return err
	}
	defer func() { _ = restore() }()

	sFail, _, err := postPayment(ctx, env, acc, amt, key)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("запрос при 503 шлюза: %v", err)}
	}
	if sFail >= 200 && sFail < 300 {
		return scenario.Result{Detail: fmt.Sprintf("при 503 от шлюза сервис вернул успешный статус %d", sFail), Hint: hintPSPFailure}
	}
	st1, err := waitPSPDrain(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if st1.charges != st0.charges {
		return scenario.Result{Detail: fmt.Sprintf("в режиме 503 шлюз зафиксировал %d списаний", st1.charges-st0.charges), Hint: hintPSPFailure}
	}
	bal1, err := getBalance(ctx, env, acc)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if bal1 != bal0 {
		return scenario.Result{Detail: fmt.Sprintf("при отказе шлюза 503 баланс счёта %d вырос на %d", acc, bal1-bal0), Hint: hintBalanceMismatch}
	}

	if err := restore(); err != nil {
		return scenario.Result{Detail: "не удалось вернуть шлюз в штатный режим"}
	}

	sOK, pOK, err := postPayment(ctx, env, acc, amt, key)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("повтор после восстановления шлюза: %v", err)}
	}
	st2, err := waitPSPDrain(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if !isOKStatus(sOK) || pOK.PaymentID <= 0 || pOK.ChargeID == "" {
		return scenario.Result{
			Detail: fmt.Sprintf("повтор с тем же ключом после 503 вернул статус %d (ключ застрял или 503 закеширован)", sOK),
			Hint:   hintPSPFailure,
		}
	}
	if st2.charges-st1.charges != 1 || st2.amount-st1.amount != amt {
		return scenario.Result{Detail: fmt.Sprintf("повтор после 503 дал %d списаний на сумму %d", st2.charges-st1.charges, st2.amount-st1.amount), Hint: hintPSPFailure}
	}
	recent, err := readPSPRecent(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if !verifyChargeInRecent(recent, pOK.ChargeID, acc, amt) {
		return scenario.Result{Detail: fmt.Sprintf("charge_id %q после повтора не подтверждён в шлюзе", pOK.ChargeID), Hint: hintStub}
	}
	bal2, err := getBalance(ctx, env, acc)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if bal2-bal0 != amt {
		return scenario.Result{Detail: fmt.Sprintf("баланс после восстановления вырос на %d вместо %d", bal2-bal0, amt), Hint: hintBalanceMismatch}
	}

	// Контрольный повтор после восстановления: ловит незакрытый статус failed → completed.
	sRep, pRep, err := postPayment(ctx, env, acc, amt, key)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("повтор после успешного восстановления: %v", err)}
	}
	st3, err := waitPSPDrain(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if d := st3.charges - st2.charges; d > 0 {
		return scenario.Result{Detail: fmt.Sprintf("повтор после восстановления списал деньги повторно (%d раз)", d), Hint: hintDoubleCharge}
	}
	if !isOKStatus(sRep) || pRep.PaymentID != pOK.PaymentID || pRep.ChargeID != pOK.ChargeID {
		return scenario.Result{
			Detail: fmt.Sprintf("повтор после восстановления вернул статус %d (%d, %q) вместо (%d, %q)", sRep, pRep.PaymentID, pRep.ChargeID, pOK.PaymentID, pOK.ChargeID),
			Hint:   hintReplayContract,
		}
	}
	bal3, err := getBalance(ctx, env, acc)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if bal3 != bal2 {
		return scenario.Result{Detail: fmt.Sprintf("повтор после восстановления изменил баланс на %d", bal3-bal2), Hint: hintBalanceMismatch}
	}
	return scenario.Result{Pass: true, Detail: fmt.Sprintf("при 503 возвращена ошибка %d, после восстановления повтор прошёл и запомнен (charge=%s)", sFail, pOK.ChargeID)}
}

// checkDurable проверяет, что защита переживает перезапуск сервиса и паузу под нагрузкой:
// ловит кеши в памяти процесса (sync.Map) и короткий TTL (1-2 с).
func checkDurable(ctx context.Context, env scenario.Env) scenario.Result {
	st0, err := waitPSPDrain(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	run := nextRunPrefix()
	const (
		acc = 946
		amt = 5300
	)
	key := run + "-dur"
	bal0, err := getBalance(ctx, env, acc)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	s1, p1, err := postPayment(ctx, env, acc, amt, key)
	if err != nil || !isOKStatus(s1) || p1.PaymentID <= 0 || p1.ChargeID == "" {
		return scenario.Result{Detail: fmt.Sprintf("платёж до перезапуска: статус %d, err=%v", s1, err)}
	}
	st1, err := waitPSPDrain(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if st1.charges-st0.charges != 1 || st1.amount-st0.amount != amt {
		return scenario.Result{Detail: fmt.Sprintf("до перезапуска: списаний %d, сумма %d", st1.charges-st0.charges, st1.amount-st0.amount), Hint: hintStub}
	}
	bal1, err := getBalance(ctx, env, acc)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if bal1-bal0 != amt {
		return scenario.Result{Detail: fmt.Sprintf("до перезапуска баланс вырос на %d вместо %d", bal1-bal0, amt), Hint: hintBalanceMismatch}
	}

	if _, err := env.Action(ctx, "restart-service"); err != nil {
		return scenario.Result{Detail: "не удалось перезапустить сервис"}
	}

	// 3 секунды обычных уникальных платежей — ловит короткий TTL (1-2 с) даже в БД.
	prof := scenario.LoadProfile{
		RatePerSec: durableLoadRate,
		Requests: []scenario.Request{{
			Weight:  1,
			Method:  http.MethodPost,
			Path:    "/payments",
			Body:    `{"account_id":{id},"customer_id":{id},"amount_cents":1200}`,
			Headers: map[string]string{"Idempotency-Key": "chk-dur-{seq}", "Content-Type": "application/json"},
			IDs:     scenario.IDs(901, 940),
		}},
	}
	loadSt, err := env.RunLoad(ctx, prof, durableLoadTime)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if loadSt.Failed > 0 || loadSt.OK == 0 {
		return scenario.Result{Detail: fmt.Sprintf("после перезапуска обычные платежи падают: %d ошибок из %d", loadSt.Failed, loadSt.Sent)}
	}
	st2, err := waitPSPDrain(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	s2, p2, err := postPayment(ctx, env, acc, amt, key)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("повтор после перезапуска: %v", err)}
	}
	st3, err := waitPSPDrain(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if d := st3.charges - st2.charges; d > 0 {
		return scenario.Result{Detail: fmt.Sprintf("после перезапуска и паузы повтор списал деньги снова (%d раз)", d), Hint: hintNotDurable}
	}
	if !isOKStatus(s2) || p2.PaymentID != p1.PaymentID || p2.ChargeID != p1.ChargeID {
		return scenario.Result{
			Detail: fmt.Sprintf("повтор после перезапуска вернул статус %d (%d, %q) вместо (%d, %q)", s2, p2.PaymentID, p2.ChargeID, p1.PaymentID, p1.ChargeID),
			Hint:   hintReplayContract,
		}
	}
	bal2, err := getBalance(ctx, env, acc)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if bal2 != bal1 {
		return scenario.Result{Detail: fmt.Sprintf("повтор после перезапуска изменил баланс на %d", bal2-bal1), Hint: hintBalanceMismatch}
	}

	return scenario.Result{Pass: true, Detail: fmt.Sprintf("после перезапуска и паузы ключ сохранён (payment=%d charge=%s, 0 лишних списаний)", p1.PaymentID, p1.ChargeID)}
}
