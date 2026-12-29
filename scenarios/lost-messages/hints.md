## Жив ли воркер

Начни с базового вопроса: падает ли сам сервис `fulfillment` или работает ровно.

```sh
svc status
```

Процесс запущен, а `перезапусков с начала: 0` — воркер не падает и не уходит в OOM. Значит, заказы теряются в штатной работе.

## Где именно расходятся счётчики

Сравни, сколько заказов принял входной API (`orders`) и сколько дошло до склада (`warehouse`):

```sh
curl -s http://127.0.0.1:8080/stats && curl -s http://127.0.0.1:9090/stats
```

Обрати внимание на разницу между `published` и `accepted` и на растущий счётчик `errors_503` на складе: API принял все заказы, а часть запросов к складу получила `503`.

## Что в логах воркера

Посмотри ошибки склада в логе `fulfillment`:

```sh
grep -E 'status=503' /var/log/fulfillment.log | tail -n 10
```

Во время коротких сбоев склада в логах появляются строки `order=ord-... warehouse status=503`, но после восстановления склада те же `order_id` больше не появляются и на склад не доходят.

## Что происходит в брокере NATS JetStream

Проверь состояние стрима `ORDERS` и консьюмера `fulfillment` через HTTP-мониторинг NATS:

```sh
curl -s 'http://127.0.0.1:8222/jsz?streams=true&consumers=true' | jq -M '.account_details[0].stream_detail[0] | {messages: .state.messages, consumer: (.consumer_detail[0] | {name, delivered: .delivered.stream_seq, ack_floor: .ack_floor.stream_seq, pending: .num_pending, ack_pending: .num_ack_pending, redelivered: .num_redelivered})}'
```

В стриме лежат все опубликованные сообщения, но у консьюмера `ack_floor` (граница непрерывно подтверждённых сообщений) равен `delivered`, `pending` и `ack_pending` (выданные воркеру, но ещё не подтверждённые сообщения) равны `0`, а `redelivered: 0`. Брокер считает, что воркер успешно обработал абсолютно все заказы, включая те, что получили `503`.

## Почему брокер считает упавшие сообщения обработанными

Найди в коде обработчика, где вызывается подтверждение `Ack()`:

```sh
grep -n 'Ack()' /srv/app/worker.go
```

Открой `/srv/app/worker.go` и посмотри метод `handle`: `msg.Ack()` вызывается **в самом начале**, ещё до `w.ship(...)`. Как только брокер получает `Ack`, он считает доставку завершённой — поэтому ни `503` от склада, ни внезапное падение воркера (`SIGKILL`) в момент отправки не приведут к повторной доставке.

Нужно подтверждать сообщение **только после** успешного `200 OK` от склада, а при ошибке доставки возвращать его брокеру на повторную попытку (`msg.NakWithDelay(...)` или `msg.Nak()`). Невалидный JSON, который никогда не станет валидным, стоит завершать через `msg.Term()`.

## Готовая правка

Все изменения — в одном файле `/srv/app/worker.go` (новые импорты не нужны). Замени метод `handle` целиком:

```go
func (w *Worker) handle(ctx context.Context, msg jetstream.Msg) {
	var ev OrderEvent
	if err := json.Unmarshal(msg.Data(), &ev); err != nil {
		log.Printf("bad order payload: %v", err)
		_ = msg.Term()
		return
	}

	start := time.Now()
	status, err := w.ship(ctx, msg.Data())
	dur := time.Since(start).Round(time.Millisecond)
	if err != nil {
		log.Printf("order=%s ship err=%v dur=%s", ev.OrderID, err, dur)
		_ = msg.NakWithDelay(500 * time.Millisecond)
		return
	}
	if status != http.StatusOK {
		log.Printf("order=%s warehouse status=%d dur=%s", ev.OrderID, status, dur)
		_ = msg.NakWithDelay(500 * time.Millisecond)
		return
	}
	if err := msg.Ack(); err != nil {
		log.Printf("order=%s ack err=%v", ev.OrderID, err)
		return
	}
	log.Printf("order=%s shipped status=%d dur=%s", ev.OrderID, status, dur)
}
```

Сохрани `/srv/app/worker.go`, выполни `svc deploy` в терминале и нажми «Проверить починку».
