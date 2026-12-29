package lostmessages

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"incident-lab/platform/scenario"
)

var (
	deliveryTimeout = 15 * time.Second
	pollEvery       = 150 * time.Millisecond
	outageHold      = 3500 * time.Millisecond
	crashOutageHold = 1500 * time.Millisecond
	inFlightTimeout = 3 * time.Second
	inFlightPoll    = 50 * time.Millisecond
	inFlightTarget  = int64(3)

	baselineCount    = 30
	outageCount      = 20
	partialCount     = 20
	crashOutageCount = 20
	crashFlightCount = 12
)

var runSeq atomic.Uint64

func nextRunPrefix() string {
	return fmt.Sprintf("chk-%d-%d", time.Now().UnixNano(), runSeq.Add(1))
}

const (
	hintNotDelivered  = "Заказы приняты API, но не доходят до склада: проверь `svc status`, `svc logs` и что воркер читает стрим `ORDERS` и вызывает `POST http://127.0.0.1:9090/ship`."
	hintNoAck         = "Заказы доходят до склада, но воркер их не подтверждает: `ack_floor` не двигается за обработанными сообщениями. Вызывай `msg.Ack()` после успешного ответа склада, иначе брокер будет передоставлять заказы по кругу до исчерпания `MaxAckPending`."
	hintEarlyAck      = "Склад не принял ни одного заказа из пачки во время 503, но брокер уже закрыл эти сообщения (`ack_floor` сдвинулся или `ack_pending == 0` при `AckNone`/`Term`/`MaxDeliver`). Подтверждай сообщение только после успешного ответа склада."
	hintStuckDelivery = "Сообщения остались неподтверждёнными, но не дошли до склада за 15 секунд после восстановления. Проверь обработку ошибки (`msg.NakWithDelay` / `msg.Nak`) и разумный `AckWait` у консьюмера."
	hintPartialLost   = "При частичных сбоях часть упавших заказов пропала, хотя соседние прошли. Проверь политику подтверждений (`AckExplicitPolicy`, не `AckAllPolicy`): подтверждение одного заказа не должно закрывать предыдущие."
	hintLostOnCrash   = "После внезапного убийства процесса (`SIGKILL`) во время сбоя склада часть заказов пропала или зависла. Повторы и очередь в памяти процесса теряются при краше — держи неподтверждённые сообщения в брокере с умеренным `AckWait`."
	hintLostInFlight  = "После внезапного убийства процесса (`SIGKILL`) прямо во время отправки на склад часть заказов пропала или зависла. Не подтверждай сообщение до ответа склада и не ставь слишком большой `AckWait`."
)

type orderResp struct {
	OrderID   string `json:"order_id"`
	StreamSeq uint64 `json:"stream_seq"`
	Status    string `json:"status"`
}

type warehouseStats struct {
	Accepted   int    `json:"accepted"`
	Duplicates int64  `json:"duplicates"`
	Errors503  int64  `json:"errors_503"`
	InFlight   int64  `json:"in_flight"`
	Mode       string `json:"mode"`
}

type jszConsumer struct {
	Name   string `json:"name"`
	Config struct {
		AckPolicy string `json:"ack_policy"`
	} `json:"config"`
	Delivered struct {
		StreamSeq uint64 `json:"stream_seq"`
	} `json:"delivered"`
	AckFloor struct {
		StreamSeq uint64 `json:"stream_seq"`
	} `json:"ack_floor"`
	NumAckPending int `json:"num_ack_pending"`
	NumPending    int `json:"num_pending"`
}

type jszResponse struct {
	AccountDetails []struct {
		StreamDetail []struct {
			Name           string        `json:"name"`
			ConsumerDetail []jszConsumer `json:"consumer_detail"`
		} `json:"stream_detail"`
	} `json:"account_details"`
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

func setWarehouseMode(ctx context.Context, env scenario.Env, action string) error {
	_, err := env.Action(ctx, action)
	return err
}

func restoreWarehouse(ctx context.Context, env scenario.Env) error {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, err := env.Action(c, "warehouse-normal")
	return err
}

func readWarehouseStats(ctx context.Context, env scenario.Env) (warehouseStats, error) {
	out, err := env.Action(ctx, "warehouse-stats")
	if err != nil {
		return warehouseStats{}, fmt.Errorf("склад не отдал статистику: %w", err)
	}
	var st warehouseStats
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		return warehouseStats{}, fmt.Errorf("неверный JSON статистики склада")
	}
	return st, nil
}

func readWarehouseAccepted(ctx context.Context, env scenario.Env) (map[string]bool, error) {
	out, err := env.Action(ctx, "warehouse-accepted")
	if err != nil {
		return nil, fmt.Errorf("склад не отдал список принятых заказов: %w", err)
	}
	res := make(map[string]bool)
	for _, line := range strings.Split(out, "\n") {
		if id := strings.TrimSpace(line); id != "" {
			res[id] = true
		}
	}
	return res, nil
}

func readBrokerConsumers(ctx context.Context, env scenario.Env) ([]jszConsumer, error) {
	out, err := env.Action(ctx, "nats-jsz")
	if err != nil {
		return nil, fmt.Errorf("брокер NATS не ответил на /jsz: %w", err)
	}
	var j jszResponse
	if err := json.Unmarshal([]byte(out), &j); err != nil {
		return nil, fmt.Errorf("неверный JSON от NATS /jsz")
	}
	var outCons []jszConsumer
	for _, acc := range j.AccountDetails {
		for _, st := range acc.StreamDetail {
			if st.Name == "ORDERS" {
				outCons = append(outCons, st.ConsumerDetail...)
			}
		}
	}
	return outCons, nil
}

// closedDuringOutage находит консьюмера стрима ORDERS, который уже получил пачку (delivered >= minSeq)
// и либо сдвинул ack_floor >= minSeq, либо не держит ни одного неподтверждённого сообщения
// (ловит ранний Ack, defer Ack, Term, AckNone и исчерпанный MaxDeliver).
func closedDuringOutage(consumers []jszConsumer, minSeq uint64) (jszConsumer, bool) {
	for _, c := range consumers {
		if c.Delivered.StreamSeq < minSeq {
			continue
		}
		if c.AckFloor.StreamSeq >= minSeq || (c.NumAckPending == 0 && c.NumPending == 0) {
			return c, true
		}
	}
	return jszConsumer{}, false
}

// consumerAckedUpTo проверяет, что активный консьюмер подтвердил сообщения до maxSeq включительно.
// Для AckNonePolicy допускаем delivered >= maxSeq, чтобы такая ложная починка доходила до checkWarehouseFailure.
func consumerAckedUpTo(consumers []jszConsumer, maxSeq uint64) bool {
	for _, c := range consumers {
		if c.Delivered.StreamSeq < maxSeq {
			continue
		}
		if c.AckFloor.StreamSeq >= maxSeq {
			return true
		}
		if c.Config.AckPolicy == "none" {
			return true
		}
	}
	return false
}

func postOrdersBatch(ctx context.Context, env scenario.Env, prefix string, count, concurrency int) ([]string, uint64, uint64, error) {
	ids := make([]string, count)
	seqs := make([]uint64, count)
	var (
		mu      sync.Mutex
		firstEr error
	)
	for base := 0; base < count; base += concurrency {
		n := min(concurrency, count-base)
		var g scenario.Group
		for j := range n {
			idx := base + j
			oid := fmt.Sprintf("%s-%02d", prefix, idx)
			ids[idx] = oid
			g.Go(func() {
				body := fmt.Sprintf(`{"order_id":%q,"customer_id":%d,"item_id":%d,"amount":1990}`, oid, 100+idx, 200+idx)
				st, raw, err := env.Do(ctx, http.MethodPost, "/orders", body,
					scenario.Header{Name: "Content-Type", Value: "application/json"},
				)
				if err != nil || st != http.StatusAccepted {
					mu.Lock()
					if firstEr == nil {
						firstEr = fmt.Errorf("POST /orders (%s): status=%d err=%v", oid, st, err)
					}
					mu.Unlock()
					return
				}
				var resp orderResp
				if err := json.Unmarshal(raw, &resp); err != nil || resp.StreamSeq == 0 {
					mu.Lock()
					if firstEr == nil {
						firstEr = fmt.Errorf("POST /orders (%s): некорректный ответ %q", oid, string(raw))
					}
					mu.Unlock()
					return
				}
				seqs[idx] = resp.StreamSeq
			})
		}
		g.Wait()
		if firstEr != nil {
			return nil, 0, 0, firstEr
		}
	}
	var minSeq, maxSeq uint64
	for _, s := range seqs {
		if minSeq == 0 || s < minSeq {
			minSeq = s
		}
		if s > maxSeq {
			maxSeq = s
		}
	}
	return ids, minSeq, maxSeq, nil
}

func countDelivered(accepted map[string]bool, ids []string) int {
	n := 0
	for _, id := range ids {
		if accepted[id] {
			n++
		}
	}
	return n
}

func waitDelivered(ctx context.Context, env scenario.Env, ids []string, timeout time.Duration) (int, error) {
	deadline := time.Now().Add(timeout)
	last := 0
	for {
		accepted, err := readWarehouseAccepted(ctx, env)
		if err != nil {
			return last, err
		}
		last = countDelivered(accepted, ids)
		if last == len(ids) {
			return last, nil
		}
		if time.Now().After(deadline) {
			return last, nil
		}
		if err := pause(ctx, pollEvery); err != nil {
			return last, err
		}
	}
}

// checkBaseline проверяет, что в штатном режиме все свежие заказы доходят до склада
// и воркер действительно подтверждает их в брокере (ack_floor >= maxSeq).
func checkBaseline(ctx context.Context, env scenario.Env) scenario.Result {
	if err := setWarehouseMode(ctx, env, "warehouse-normal"); err != nil {
		return scenario.Result{Detail: "не удалось перевести склад в штатный режим"}
	}
	prefix := nextRunPrefix() + "-base"
	ids, _, maxSeq, err := postOrdersBatch(ctx, env, prefix, baselineCount, 6)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	got, err := waitDelivered(ctx, env, ids, deliveryTimeout)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if got != len(ids) {
		return scenario.Result{
			Detail: fmt.Sprintf("в штатном режиме до склада дошло %d из %d заказов", got, len(ids)),
			Hint:   hintNotDelivered,
		}
	}

	deadline := time.Now().Add(deliveryTimeout)
	for {
		consumers, err := readBrokerConsumers(ctx, env)
		if err != nil {
			return scenario.Result{Detail: err.Error()}
		}
		if consumerAckedUpTo(consumers, maxSeq) {
			return scenario.Result{Pass: true, Detail: fmt.Sprintf("все %d свежих заказов доставлены на склад и подтверждены (seq=%d)", len(ids), maxSeq)}
		}
		if time.Now().After(deadline) {
			return scenario.Result{
				Detail: fmt.Sprintf("все %d заказов дошли до склада, но ack_floor в брокере так и не дошёл до seq=%d", len(ids), maxSeq),
				Hint:   hintNoAck,
			}
		}
		if err := pause(ctx, pollEvery); err != nil {
			return scenario.Result{Detail: err.Error()}
		}
	}
}

// checkWarehouseFailure переводит склад в 503 на 3.5 с, проверяет, что брокер не закрыл
// необработанные сообщения (ack_floor < minSeq и есть pending/ack_pending), затем восстанавливает склад и ждёт 20/20.
func checkWarehouseFailure(ctx context.Context, env scenario.Env) scenario.Result {
	if err := setWarehouseMode(ctx, env, "warehouse-error503"); err != nil {
		return scenario.Result{Detail: "не удалось перевести склад в режим 503"}
	}
	restored := false
	restore := func() error {
		if restored {
			return nil
		}
		err := restoreWarehouse(ctx, env)
		if err == nil {
			restored = true
		}
		return err
	}
	defer func() { _ = restore() }()

	prefix := nextRunPrefix() + "-outage"
	ids, minSeq, _, err := postOrdersBatch(ctx, env, prefix, outageCount, 5)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if err := pause(ctx, outageHold); err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	acceptedDuring, err := readWarehouseAccepted(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if got := countDelivered(acceptedDuring, ids); got != 0 {
		return scenario.Result{
			Detail: fmt.Sprintf("в режиме 503 склад неожиданно принял %d из %d заказов", got, len(ids)),
		}
	}

	consumers, err := readBrokerConsumers(ctx, env)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if bad, closed := closedDuringOutage(consumers, minSeq); closed {
		return scenario.Result{
			Detail: fmt.Sprintf("во время 503 склада (0/%d принято) консьюмер %q уже закрыл пачку с seq=%d (ack_floor=%d, ack_pending=%d, pending=%d)",
				len(ids), bad.Name, minSeq, bad.AckFloor.StreamSeq, bad.NumAckPending, bad.NumPending),
			Hint: hintEarlyAck,
		}
	}

	if err := restore(); err != nil {
		return scenario.Result{Detail: "не удалось вернуть склад в штатный режим"}
	}

	got, err := waitDelivered(ctx, env, ids, deliveryTimeout)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if got != len(ids) {
		consumersAfter, _ := readBrokerConsumers(ctx, env)
		hint := hintStuckDelivery
		if _, closed := closedDuringOutage(consumersAfter, minSeq); closed {
			hint = hintEarlyAck
		}
		return scenario.Result{
			Detail: fmt.Sprintf("после 3,5 с сбоя склада дошло %d из %d заказов", got, len(ids)),
			Hint:   hint,
		}
	}
	return scenario.Result{Pass: true, Detail: fmt.Sprintf("после 3,5 с сбоя 503 все %d заказов доставлены на склад (ack_floor держался до %d)", len(ids), minSeq)}
}

// checkPartialFailure включает режим flaky-once (первая попытка каждого второго заказа даёт 503,
// вторая — 200 OK). Ловит AckAllPolicy, когда подтверждение чётного заказа стирает упавший нечётный.
func checkPartialFailure(ctx context.Context, env scenario.Env) scenario.Result {
	if err := setWarehouseMode(ctx, env, "warehouse-flaky-once"); err != nil {
		return scenario.Result{Detail: "не удалось перевести склад в режим flaky-once"}
	}
	defer func() { _ = restoreWarehouse(ctx, env) }()

	prefix := nextRunPrefix() + "-flaky"
	ids, _, _, err := postOrdersBatch(ctx, env, prefix, partialCount, 4)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	got, err := waitDelivered(ctx, env, ids, deliveryTimeout)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if got != len(ids) {
		return scenario.Result{
			Detail: fmt.Sprintf("при частичных сбоях склада дошло %d из %d заказов", got, len(ids)),
			Hint:   hintPartialLost,
		}
	}
	return scenario.Result{Pass: true, Detail: fmt.Sprintf("при частичных сбоях 503 все %d заказов доставлены", len(ids))}
}

// checkCrashInFlight переводит склад в slow (1500 мс с отменой по контексту), дожидается >=3
// одновременных запросов в полёте, убивает воркер (SIGKILL), возвращает склад в normal и ждёт 12/12.
func checkCrashInFlight(ctx context.Context, env scenario.Env) scenario.Result {
	if err := setWarehouseMode(ctx, env, "warehouse-slow"); err != nil {
		return scenario.Result{Detail: "не удалось перевести склад в режим slow"}
	}
	restored := false
	restore := func() error {
		if restored {
			return nil
		}
		err := restoreWarehouse(ctx, env)
		if err == nil {
			restored = true
		}
		return err
	}
	defer func() { _ = restore() }()

	prefix := nextRunPrefix() + "-crash-flight"
	ids, _, _, err := postOrdersBatch(ctx, env, prefix, crashFlightCount, crashFlightCount)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	deadline := time.Now().Add(inFlightTimeout)
	var peakInFlight int64
	for time.Now().Before(deadline) {
		st, err := readWarehouseStats(ctx, env)
		if err == nil && st.InFlight > peakInFlight {
			peakInFlight = st.InFlight
		}
		if peakInFlight >= inFlightTarget {
			break
		}
		if err := pause(ctx, inFlightPoll); err != nil {
			return scenario.Result{Detail: err.Error()}
		}
	}

	if _, err := env.Action(ctx, "kill-worker"); err != nil {
		return scenario.Result{Detail: "воркер не перезапустился после SIGKILL в полёте"}
	}
	if err := restore(); err != nil {
		return scenario.Result{Detail: "не удалось вернуть склад в штатный режим"}
	}

	got, err := waitDelivered(ctx, env, ids, deliveryTimeout)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if got != len(ids) {
		return scenario.Result{
			Detail: fmt.Sprintf("после SIGKILL в момент отправки (в полёте было %d) дошло %d из %d заказов", peakInFlight, got, len(ids)),
			Hint:   hintLostInFlight,
		}
	}
	return scenario.Result{Pass: true, Detail: fmt.Sprintf("после SIGKILL в полёте (%d активных вызовов) все %d заказов доставлены", peakInFlight, len(ids))}
}

// checkCrashDuringOutage убивает воркер (SIGKILL) во время 503 склада, затем восстанавливает
// склад и требует доставку 20/20 за deliveryTimeout. Ловит in-memory ретраи и очереди.
func checkCrashDuringOutage(ctx context.Context, env scenario.Env) scenario.Result {
	if err := setWarehouseMode(ctx, env, "warehouse-error503"); err != nil {
		return scenario.Result{Detail: "не удалось перевести склад в режим 503"}
	}
	restored := false
	restore := func() error {
		if restored {
			return nil
		}
		err := restoreWarehouse(ctx, env)
		if err == nil {
			restored = true
		}
		return err
	}
	defer func() { _ = restore() }()

	prefix := nextRunPrefix() + "-crash-outage"
	ids, _, _, err := postOrdersBatch(ctx, env, prefix, crashOutageCount, 5)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if err := pause(ctx, crashOutageHold); err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if _, err := env.Action(ctx, "kill-worker"); err != nil {
		return scenario.Result{Detail: "воркер не перезапустился после SIGKILL"}
	}
	if err := restore(); err != nil {
		return scenario.Result{Detail: "не удалось вернуть склад в штатный режим"}
	}

	got, err := waitDelivered(ctx, env, ids, deliveryTimeout)
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if got != len(ids) {
		return scenario.Result{
			Detail: fmt.Sprintf("после SIGKILL воркера во время сбоя склада дошло %d из %d заказов", got, len(ids)),
			Hint:   hintLostOnCrash,
		}
	}
	return scenario.Result{Pass: true, Detail: fmt.Sprintf("после SIGKILL во время сбоя склада все %d заказов передоставлены", len(ids))}
}
