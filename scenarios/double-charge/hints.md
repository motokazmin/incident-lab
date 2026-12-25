## Что происходит в логах

График ошибок показывает `0%`, а график «Повторные списания» растёт. Посмотри живые логи сервиса: какие запросы `POST /payments` приходят и какие статусы они возвращают.

```sh
svc logs
```

Сравни поведение `pay-retry-...` (возвращают `200` за 1–2 мс — значит, защита по ключу работает!) с `pay-burst-...`: одинаковый ключ, одна и та же миллисекунда, несколько `status=201` и разные `charge=ch_...`.

## Что накопилось в базе

Посмотри таблицу `payments` под ролью приложения (`payments`): по каким ключам создалось несколько списаний с разными `charge_id`.

```sh
psql -U payments -d payments -c "SELECT idempotency_key, count(*), array_agg(charge_id) FROM payments WHERE idempotency_key <> '' GROUP BY idempotency_key HAVING count(*) > 1 ORDER BY count(*) DESC LIMIT 10"
```

Основная масса дублей (по 6 списаний на один ключ) приходится на `pay-burst-...` — запросы, которые пришли одновременно.

## Как устроена таблица idempotency_keys

Проверь схему таблицы `idempotency_keys` в PostgreSQL:

```sh
psql -U payments -d payments -c "\d idempotency_keys"
```

Первичный ключ `idempotency_keys_pkey` на `key` уже есть, как и колонки `status` и `response_json`. Значит, база готова держать уникальность ключей — проблема в том, **когда** код записывает ключ.

## Воспроизведи гонку вручную

Пошли два одинаковых запроса с одним `Idempotency-Key` **одновременно** и сравни `payment_id` и `charge_id` в ответах:

```sh
for i in 1 2; do curl -sS -X POST http://127.0.0.1:8080/payments -H 'Idempotency-Key: diag-race-1' -d '{"account_id":1,"customer_id":1,"amount_cents":100}' & done; wait; echo
```

Открой `/srv/app/payments.go` (`createPayment`) и посмотри порядок операций вокруг `s.chargePSP`.

## Почему SELECT перед вызовом шлюза не спасает от гонки

В `createPayment` сначала выполняется `s.findIdempotent` (`SELECT`), затем вызов `s.chargePSP` (`120 мс`), и только в транзакции после шлюза идёт `INSERT INTO idempotency_keys ... ON CONFLICT (key) DO NOTHING`.

Пока первый запрос ждёт ответа шлюза, второй одновременный запрос тоже делает `SELECT`, ничего не находит, вызывает `chargePSP` и начисляет баланс повторно, а `ON CONFLICT DO NOTHING` молча проглатывает конфликт ключа.

Нужно атомарно резервировать ключ в `idempotency_keys` (`INSERT ... VALUES ($1, 'processing') ON CONFLICT (key) DO NOTHING`) **до** вызова `chargePSP`:
- если `RowsAffected() == 0` и ключ уже `completed` — вернуть `writeRawJSON(w, http.StatusOK, raw)`;
- если ключ ещё `processing` — вернуть `409 Conflict` (или `429 Too Many Requests`), не вызывая шлюз;
- если шлюз вернул `503` (деньги не списаны) — удалить запись `processing`, чтобы повтор прошёл;
- в транзакции после `chargePSP` перевести запись из `processing` в `completed` через `UPDATE`.

## Готовая правка

Все изменения — в одном файле `/srv/app/payments.go` (новые импорты не нужны).

1. В `createPayment` замени блок `if key != ""` перед `s.chargePSP` на атомарную резервацию:

```go
	if key != "" {
		res, err := s.db.ExecContext(r.Context(),
			`INSERT INTO idempotency_keys (key, status) VALUES ($1, 'processing') ON CONFLICT (key) DO NOTHING`, key,
		)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "db reserve error")
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if status, raw, ok := s.findIdempotent(r.Context(), key); ok && status == "completed" && raw != "" {
				writeRawJSON(w, http.StatusOK, raw)
				return
			}
			writeError(w, http.StatusConflict, "payment in progress")
			return
		}
	}
```

2. В ветке `if pspStatus == http.StatusServiceUnavailable` освободи ключ (с `context.WithoutCancel`, чтобы обрыв клиента не оставил запись):

```go
			if key != "" {
				_, _ = s.db.ExecContext(context.WithoutCancel(r.Context()), `DELETE FROM idempotency_keys WHERE key = $1 AND status = 'processing'`, key)
			}
```

3. В транзакции замени `INSERT INTO idempotency_keys ...` на `UPDATE`:

```go
			`UPDATE idempotency_keys SET status = 'completed', response_json = $2 WHERE key = $1`,
```

Сохрани `/srv/app/payments.go`, выполни `svc deploy` в терминале и нажми «Проверить починку».
