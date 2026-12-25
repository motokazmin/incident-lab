## Что происходит в логах

График ошибок показывает `0%`, а график «Повторные списания» растёт. Посмотри живые логи сервиса: какие запросы приходят на `POST /payments` и что происходит с заголовком `Idempotency-Key`.

```sh
svc logs
```

Обрати внимание на строки с одинаковым `key=pay-...`: меняется ли `charge=...` и `payment=...` при повторе одного и того же ключа?

## Что накопилось в базе

Посмотри таблицу `payments` в PostgreSQL под ролью приложения (`payments`): сколько строк создаётся на один и тот же `idempotency_key` и какие `charge_id` в них записаны.

```sh
psql -U payments -d payments -c "SELECT idempotency_key, count(*), array_agg(charge_id) FROM payments WHERE idempotency_key <> '' GROUP BY idempotency_key HAVING count(*) > 1 ORDER BY count(*) DESC LIMIT 10"
```

Если для одного ключа в `payments` несколько разных `charge_id`, значит сервис каждый раз заново обращался к платёжному шлюзу.

## Как устроена таблица payments

Проверь структуру и ограничения таблицы `payments`: есть ли защита от повторов на уровне базы.

```sh
psql -U payments -d payments -c "\d payments"
```

Обрати внимание: в таблице уже есть дубли по `idempotency_key`, поэтому повесить `UNIQUE` прямо на `payments` не получится без очистки финансовой истории — и одного `UNIQUE` после вызова шлюза всё равно мало.

## Воспроизведи проблему вручную

Пошли два одинаковых запроса с одним `Idempotency-Key` и сравни `payment_id` и `charge_id` в ответах:

```sh
for i in 1 2; do curl -sS -X POST http://127.0.0.1:8080/payments -H 'Idempotency-Key: diag-repro-1' -d '{"account_id":1,"customer_id":1,"amount_cents":100}'; echo; done
```

Затем открой `/srv/app/payments.go` (`createPayment`) и посмотри, что сервис делает с заголовком `Idempotency-Key` до вызова `s.chargePSP`.

## Почему простого SELECT перед вызовом шлюза недостаточно

Даже если сначала делать `SELECT` в `payments`, между чтением и записью идёт вызов шлюза (`~120 мс`). Два одновременных запроса с одним ключом оба не найдут строку, оба вызовут `chargePSP` и дважды спишут деньги.

Нужно атомарно зарезервировать ключ в PostgreSQL **до** вызова шлюза — в отдельной таблице `idempotency_keys (key PRIMARY KEY, status, ...)` через `INSERT ... ON CONFLICT (key) DO NOTHING`.

## Как обработать гонку, повтор и ошибку 503

1. При старте (или миграцией под ролью `payments`) создай таблицу `idempotency_keys (key text PRIMARY KEY, status text NOT NULL, payment_id bigint, charge_id text, response_json text, created_at timestamptz NOT NULL DEFAULT now())`.
2. В начале `createPayment` выполни `INSERT INTO idempotency_keys (key, status) VALUES ($1, 'processing') ON CONFLICT (key) DO NOTHING`.
3. Если `RowsAffected() == 0`, прочитай строку по `key`:
   - если `status == 'completed'`, верни `200 OK` с сохранённым `response_json` (те же `payment_id` и `charge_id`), не вызывая шлюз и не меняя баланс;
   - если `status == 'processing'`, верни `409 Conflict` (или `429 Too Many Requests`), не вызывая шлюз.
4. Вызови `s.chargePSP`. Если шлюз вернул `503` (деньги не списаны), удали строку `WHERE key = $1 AND status = 'processing'` и верни ошибку клиенту.
5. В одной транзакции запиши строку в `payments`, обнови баланс в `accounts` и переведи `idempotency_keys` в `status = 'completed'` с сохранённым JSON ответа.

## Готовая правка

Добавь создание таблицы `idempotency_keys` в `/srv/app/main.go` после настройки пула (`db.SetConnMaxLifetime`):

```go
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS idempotency_keys (
			key text PRIMARY KEY,
			status text NOT NULL,
			payment_id bigint,
			charge_id text,
			response_json text,
			created_at timestamptz NOT NULL DEFAULT now()
		)
	`); err != nil {
		log.Fatal(err)
	}
```

В `/srv/app/payments.go` добавь в импорты `"database/sql"` и `"time"`, а в начале `createPayment` (сразу после валидации `req`) зарезервируй ключ, обрабатывай `503` через `DELETE` и сохраняй `response_json` в той же транзакции, что и `payments` с `accounts`:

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
			var status string
			var respJSON sql.NullString
			err := s.db.QueryRowContext(r.Context(),
				`SELECT status, response_json FROM idempotency_keys WHERE key = $1`, key,
			).Scan(&status, &respJSON)
			if err == nil && status == "completed" && respJSON.Valid {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(respJSON.String))
				return
			}
			writeError(w, http.StatusConflict, "payment in progress")
			return
		}
	}

	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)
	if err != nil {
		if pspStatus == http.StatusServiceUnavailable && key != "" {
			c, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
			_, _ = s.db.ExecContext(c, `DELETE FROM idempotency_keys WHERE key = $1 AND status = 'processing'`, key)
			cancel()
			writeError(w, http.StatusServiceUnavailable, "payment gateway unavailable")
			return
		}
		writeError(w, http.StatusBadGateway, "payment gateway error")
		return
	}
```

Внутри транзакции перед `tx.Commit()` собери `out := paymentResponse{...}`, сериализуй `raw, _ := json.Marshal(out)` и выполни:

```go
	if key != "" {
		if _, err := tx.ExecContext(r.Context(),
			`UPDATE idempotency_keys SET status = 'completed', payment_id = $2, charge_id = $3, response_json = $4 WHERE key = $1`,
			key, paymentID, chargeID, string(raw),
		); err != nil {
			writeError(w, http.StatusInternalServerError, "db idempotency update error")
			return
		}
	}
```

Сохрани оба файла, выполни `svc deploy` в терминале и нажми «Проверить починку».
