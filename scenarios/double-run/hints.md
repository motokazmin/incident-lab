## Что запущено на стенде

График ошибок на нуле, а график «Двойные выплаты» растёт каждые несколько секунд. Проверь, какие процессы сервиса работают прямо сейчас:

```sh
svc status
```

Обрати внимание, сколько экземпляров `/srv/app/bin/billing` запущено одновременно.

## Что происходит в логах

Посмотри, кто и в какой момент запускает расчёт выплат в общем журнале сервиса:

```sh
grep 'settlement start' /var/log/billing.log | tail -n 10
```

В каждой паре строк расчёт стартует одновременно от `instance=billing-1` и `instance=billing-2` с одинаковым числом заказов (`orders=...`) и одинаковой суммой (`total=...`).

## Что записалось в базе

Проверь последние расчётные циклы в таблице `settlement_runs`:

```sh
psql -U billing -d billing -c "SELECT id, instance_id, orders_count, total_cents, to_char(started_at, 'HH24:MI:SS.MS') AS started FROM settlement_runs ORDER BY id DESC LIMIT 8;"
```

Строки идут парами: `billing-1` и `billing-2` стартуют в одну и ту же секунду с разницей в единицы миллисекунд и записывают одинаковые `orders_count` и `total_cents`.

## Кто подключён к базе

Посмотри в `pg_stat_activity`, с каких адресов приходят подключения к базе `billing`:

```sh
psql -U billing -d billing -c "SELECT client_addr, count(*) FROM pg_stat_activity WHERE datname = 'billing' GROUP BY client_addr ORDER BY client_addr;"
```

К одной базе подключены два независимых экземпляра с разных адресов (`127.0.0.1` и `10.20.2.2`), как два разных пода в Kubernetes: у них раздельные память, файловая система и сетевые порты, а общая точка — PostgreSQL.

## Почему не сработала защита в коде

Открой `/srv/app/settlement.go` и посмотри, как защищена функция `runSettlement`:

```sh
grep -n 'settleMu' /srv/app/settlement.go
```

`s.settleMu.TryLock()` — это `sync.Mutex` в памяти одного процесса Go. Пока реплика была одна, он защищал от наложения запусков внутри процесса. Когда реплик стало две, у каждой появился свой `settleMu`, и обе одновременно входят в `runSettlement`, читают одни и те же `orders WHERE NOT settled` и отправляют переводы в банк.

## Как координировать реплики через PostgreSQL

Чтобы в один момент времени расчёт выполняла только одна реплика во всём кластере, нужна распределённая блокировка в общей базе — **advisory lock** PostgreSQL:

- `SELECT pg_try_advisory_lock(26001)` пытается взять сессионную блокировку с произвольным числовым ключом `bigint` без ожидания; возвращает `true` только одной реплике и `false` остальным.
- Если процесс-лидер внезапно упадёт (`SIGKILL`, OOM killer), ядро закроет TCP-сокет, и PostgreSQL **автоматически снимет** сессионную блокировку — в отличие от флага `running = true` в таблице.
- **Важно про пул `*sql.DB` в Go:** сессионная блокировка привязана к конкретному соединению PostgreSQL. Нельзя вызывать `pg_try_advisory_lock` и `pg_advisory_unlock` напрямую на `s.db`: они попадут на разные соединения пула, и блокировка утечёт. Нужно выделить соединение через `conn, err := s.db.Conn(ctx)` и снимать блокировку на том же `conn` **до** `conn.Close()`.

## Готовая правка

Открой `/srv/app/settlement.go` и в функции `runSettlement` сразу после блока `s.settleMu.TryLock()` (до `s.loadUnsettledOrders`) добавь получение и освобождение advisory lock на выделенном соединении (новые импорты не нужны):

```go
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("db conn: %w", err)
	}
	defer conn.Close()

	var locked bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", 26001).Scan(&locked); err != nil {
		return fmt.Errorf("advisory lock: %w", err)
	}
	if !locked {
		return nil
	}
	defer conn.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", 26001)
```

Порядок `defer` важен: в Go отложенные вызовы выполняются снизу вверх (LIFO), поэтому сначала выполнится `pg_advisory_unlock`, а затем `conn.Close()` вернёт уже чистое соединение в пул.

Сохрани `/srv/app/settlement.go`, выполни `svc deploy` в терминале и нажми «Проверить починку».
