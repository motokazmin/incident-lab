# Разбор: «После подключения PgBouncer странные ошибки»

## Что случилось

Сервис `shop` использует протокольные подготовленные выражения (prepared statements): один раз отправляет текст запроса (`Parse` — разбор и планирование), а дальше выполняет его по короткому имени (`"1"`, `"2"`, …), подставляя только параметры (`Bind` + `Execute`). В PostgreSQL подготовленные выражения живут в памяти конкретного серверного процесса и привязаны к сессии.

Перед базой с лимитом `max_connections = 30` поставили PgBouncer в режиме `pool_mode = transaction`, чтобы мультиплексировать (делить между десятками клиентов) `15` серверных слотов между `shop` и соседним флотом воркеров. Но в конфиге со старого шаблона осталась строка `max_prepared_statements = 0` — учёт подготовленных выражений в пулере был выключен.

На тихом трафике (2 запроса/с) `shop` держал одно клиентское соединение на одном серверном соединении к PostgreSQL (в терминологии пулера — бэкенде), и ошибки не возникали. С ростом нагрузки пул открыл десятки клиентских соединений, PgBouncer начал перекидывать серверные слоты между клиентами после каждой транзакции — и клиенты стали натыкаться на чужие имена (`already exists`) или пустые бэкенды (`does not exist`).

Быстрая и надёжная починка — включить `max_prepared_statements` в `/srv/app/pgbouncer.ini` (например, `100`, или убрать `= 0`, чтобы сработал дефолт `200` в PgBouncer 1.24) и применить `RELOAD;` с переподключением старых клиентских соединений (`svc restart` или холодный перезапуск PgBouncer).

## Что сломано в конфигурации

Файл `/srv/app/pgbouncer.ini`:

```ini
pool_mode = transaction          ; ①
default_pool_size = 15
max_client_conn = 200
max_db_connections = 25
...
max_prepared_statements = 0      ; ②
```

Каждая строка по отдельности выглядит разумно: `pool_mode = transaction` ① нужен, чтобы десятки клиентских подключений делили `15–25` серверных слотов базы, а `max_prepared_statements = 0` ② был значением по умолчанию в PgBouncer 1.21–1.23 (до 1.21 параметра не существовало, а с 1.24.0 дефолт подняли до `200`) и часто переезжает в новые кластеры из старых шаблонов. В сочетании с приложением, которое кэширует именованные подготовленные выражения на каждом соединении, PgBouncer перебрасывает клиентов между разными серверными процессами PostgreSQL, не синхронизируя их подготовленные выражения.

## Как это находится

**1. Что именно падает в сервисе?** (подсказка «Что в логах сервиса»)

```bash
grep -B 1 "status=500" /var/log/shop.log | tail -n 15
```

В логе видны `500` и две противоположные ошибки на одних и тех же именах `"1"`, `"2"`: `pq: prepared statement "1" does not exist` и `pq: prepared statement "1" already exists` (иногда `bind message supplies N parameters, but prepared statement "1" requires M`).

**2. Подтверждает ли это PostgreSQL?** (подсказка «Что видит сам PostgreSQL»)

```bash
grep "prepared statement" /var/log/postgresql.log | tail -n 10
```

База видит те же самые ошибки `26000` (`does not exist`) и `42P05` (`already exists`). Значит, проблема в жизненном цикле соединений между клиентом и сервером.

**3. Сколько соединений позволяет сама база?** (подсказка «Почему нельзя просто увеличить соединения базы»)

```bash
psql -X -h 127.0.0.1 -p 5432 -U postgres -d shop -c "SHOW max_connections;"
```

Ответ `30` (из них `3` зарезервированы под суперпользователя, обычной роли `app` доступны `27`). Открывать по отдельному серверному соединению на каждый клиентский сокет база не сможет.

**4. Что происходит внутри пула PgBouncer?** (подсказка «Как работает пул PgBouncer»)

```bash
psql -X -h 127.0.0.1 -p 6432 -U postgres pgbouncer -c "SHOW POOLS;"
```

В таблице видно `pool_mode = transaction`, `cl_active` (активных клиентских подключений) больше 50 (`shop` и соседний флот), а серверных слотов `sv_active + sv_idle` не больше `15–20`. Переход в `session` сразу запрёт большинство клиентов в очереди `cl_waiting`.

**5. Почему PgBouncer не переносит подготовленные выражения?** (подсказка «Версия и настройки подготовленных выражений в PgBouncer»)

```bash
psql -X -h 127.0.0.1 -p 6432 -U postgres pgbouncer -c "SHOW VERSION;" -c "SHOW CONFIG;" | grep -E "PgBouncer|max_prepared_statements|pool_mode"
```

Версия — `PgBouncer 1.24.0`, а `max_prepared_statements` явно выставлен в `0` при дефолте `200`. На тихом трафике работал один серверный слот, поэтому поломка вскрылась только на пике нагрузки, когда началось реальное мультиплексирование. Примеры вывода команд — в «Подробнее».

## Как чинить

- **Быстро и эталон (на стороне PgBouncer 1.21+):** задать `max_prepared_statements = 100` (размер LRU-кэша на каждый серверный слот, а не булев флаг `0/1`; или удалить строку `= 0`, вернув дефолт `200`), перечитать конфиг и переподключить уже открытые соединения приложения (`svc restart`, `KILL shop; RESUME shop;` или холодный перезапуск PgBouncer через `SIGQUIT`). PgBouncer сам отслеживает протокольные `Parse` / `Bind` / `Close` каждого клиента, кэширует запросы на бэкендах и подготавливает их на лету при смене серверного соединения. Оговорка: поддерживаются только протокольные подготовленные выражения (Extended Query Protocol), а не SQL-команды `PREPARE` / `EXECUTE`.
- **Альтернатива в проде (если PgBouncer < 1.21 или нужен SQL `PREPARE`):** отключить именованные подготовленные выражения на стороне драйвера приложения (`QueryExecModeSimpleProtocol` / `QueryExecModeExec` в `pgx`, `prepareThreshold=0` в JDBC, `prepare_threshold=None` в `psycopg3`). Оговорка: требует правок и релиза всех сервисов перед пулером.

Эталонная правка в `/srv/app/pgbouncer.ini`:

```ini
max_prepared_statements = 100
```

Применение в терминале:

```bash
psql -X -h 127.0.0.1 -p 6432 -U postgres pgbouncer -c "RELOAD;" && svc restart
```

## Почему очевидные «починки» не работают

Проверка смотрит на поведение системы под нагрузкой и параллельными клиентами, а не на текст `pgbouncer.ini`.

- **`pool_mode = session`:** клиентское соединение занимает серверный слот PostgreSQL на всё время жизни, включая простои (`idle`). 50+ клиентов `shop` и соседнего флота мгновенно разбирают `15` слотов, а остальные встают в очередь и падают по `query_wait_timeout` (или по нехватке слотов базы `remaining connection slots are reserved for roles with the SUPERUSER attribute`, если завысить `default_pool_size` сверх 27 слотов роли `app`).
- **`pool_mode = statement`:** пулер переназначает серверное соединение после каждого отдельного SQL-оператора, поэтому любые многооператорные транзакции (`BEGIN ... COMMIT` в `POST /orders`) рвутся с ошибкой `FATAL: transaction blocks not allowed in statement pooling mode`.
- **`server_reset_query = DISCARD ALL` / `server_reset_query_always = 1` (при выключенном `max_prepared_statements`):** при `always = 0` запрос сброса вообще не выполняется в режиме `transaction`; при `always = 1` он удаляет подготовленные выражения на бэкенде после каждой транзакции, и повторный `Bind` от клиента стабильно падает с `does not exist`.
- **Только `RELOAD;` без правки или без ожидания переподключения:** `RELOAD;` без изменения `max_prepared_statements` не меняет поведение пулера. После включения `max_prepared_statements` при одном `RELOAD;` в PgBouncer 1.24 старые клиентские соединения `shop` при первом сбое `Bind` переоткрываются пулом приложения (за пару секунд ошибки уходят в ноль), но если запустить проверку мгновенно после `RELOAD;`, старые сокеты успеют дать переходные ошибки.
- **`SET max_prepared_statements = 100;` в админ-консоли:** меняет параметр только в памяти работающего процесса — после первого перезапуска PgBouncer поломка возвращается.
- **Увеличение `default_pool_size` или `max_connections` без включения учёта:** даже при одном серверном слоте (`default_pool_size = 1`) два клиента с одинаковым именем `"1"` сталкиваются с `already exists`, а увеличение `max_connections` в PostgreSQL нарушает ресурсный лимит базы, ради которого поставили пулер.

Полный список верных и ложных попыток — в «Подробнее».

## Правило на будущее

> Ошибки `prepared statement does not exist / already exists` → проверь наличие пулера и `SHOW POOLS` → проверь `max_prepared_statements` и `max_connections` базы. В режиме `transaction` единичный запрос на стейджинге держится на одном серверном слоте и скрывает поломку до первой конкурентной нагрузки.

---

## Подробнее

<details>
<summary>Как устроена система и что происходило по времени</summary>

Схема связей на стенде:

```text
Нагрузка ──> shop (:8080, до 40 соед.) ──┐
                                         ├──> PgBouncer (:6432, pool_mode=transaction, 15+5 слотов) ──> PostgreSQL (:5432, max_connections=30)
Флот     ──> 40 idle-соединений ─────────┘
```

| Фаза | Трафик | Что происходит в PgBouncer | График ошибок |
|---|---|---|---|
| Тихая (0–25 с) | `2 req/s` в `shop` | `40` idle-клиентов флота не держат серверных слотов; `shop` ходит через 1 клиентское и 1 серверное соединение | `0.0%` |
| Пик (с 25 с) | `30 req/s` + залпы по `24` одновременных запроса каждую секунду (`GET` + `POST /orders`) | `shop` открывает десятки параллельных сокетов; PgBouncer перебрасывает серверные слоты между клиентами после транзакций | `> 30%` ошибок `500` |

</details>

<details>
<summary>Механика по звеньям</summary>

1. Драйвер `lib/pq` при `db.Prepare` нумерует подготовленные выражения на каждом клиентском TCP-соединении с единицы: `"1"`, `"2"`, `"3"`.
2. Клиент `C1` отправляет `Parse("1", SELECT ... FROM products)` на серверный слот `S1` и сохраняет `*sql.Stmt` в пуле `database/sql`.
3. После завершения транзакции PgBouncer в `pool_mode = transaction` возвращает `S1` в пул.
4. Клиент `C2` получает `S1` и шлёт `Parse("1", SELECT ... FROM orders)` — PostgreSQL возвращает `42P05: prepared statement "1" already exists`.
5. Клиент `C1` на следующем запросе получает свежий слот `S2` и шлёт только `Bind("1") + Execute` без `Parse` — PostgreSQL возвращает `26000: prepared statement "1" does not exist`.
6. При `max_prepared_statements > 0` PgBouncer переписывает имена клиентских выражений во внутренние глобальные идентификаторы `PGBOUNCER_...`, держит LRU-кэш на каждом серверном соединении и сам посылает `Parse`, если на выбранном бэкенде этого запроса ещё нет.

</details>

<details>
<summary>Примеры вывода и как их читать</summary>

Числа времени и счётчиков условные (сняты на стенде после алерта).

**Шаг 1 — `/var/log/shop.log`:**

```text
10:19:12.408312 GET /products/17 db error: pq: prepared statement "1" already exists
10:19:12.408401 GET /products/17 status=500 dur=1ms
10:19:12.409102 POST /orders lock error: pq: prepared statement "2" does not exist
10:19:12.409188 POST /orders status=500 dur=2ms
```

Две взаимоисключающие ошибки на одном и том же коротком имени `"1"` / `"2"` сразу указывают, что клиентские соединения попадают на разные серверные процессы PostgreSQL.

**Шаг 4 — `SHOW POOLS;` в админ-консоли PgBouncer:**

```text
 database  | user | cl_active | cl_waiting | sv_active | sv_idle | maxwait | pool_mode
-----------+------+-----------+------------+-----------+---------+---------+-------------
 shop      | app  |        64 |          0 |         6 |       9 |       0 | transaction
```

Здесь `cl_active = 64` (40 соединений флота + 24 соединения `shop`), при этом `sv_active + sv_idle = 15` (укладываются в `max_connections = 30`), `cl_waiting = 0`. Если переключить пулер в `session`, `cl_active` больше `15–20` мгновенно перетечёт в `cl_waiting` с растущим `maxwait`.

**Шаг 5 — `SHOW VERSION;` и `SHOW CONFIG;`:**

```text
    version
----------------
 PgBouncer 1.24.0

           key           |   value     | default | changeable
-------------------------+-------------+---------+------------
 max_prepared_statements | 0           | 200     | yes
 pool_mode               | transaction | session | yes
```

Колонка `default = 200` показывает, что эта версия PgBouncer уже умеет вести протокольные prepared statements в `transaction` mode, а `value = 0` явно переопределено в `/srv/app/pgbouncer.ini`.

</details>

<details>
<summary>Теория: режимы пулинга PgBouncer и Extended Query Protocol</summary>

### Три режима пула в PgBouncer

| Режим | Когда серверный слот возвращается в пул | Плюсы | Ограничения |
|---|---|---|---|
| `session` | После отключения клиента | Работают любые сессионные фичи (`SET`, временные таблицы, `LISTEN/NOTIFY`, SQL `PREPARE`) | Не спасает от сотен idle-соединений: число клиентов не может превышать число слотов БД |
| `transaction` | После каждого `COMMIT` / `ROLLBACK` | Десятки и сотни клиентских соединений делят 10–30 слотов PostgreSQL | Сессионное состояние теряется между транзакциями; для протокольных prepared statements нужен PgBouncer 1.21+ с `max_prepared_statements > 0` |
| `statement` | После каждого отдельного SQL-оператора | Максимальное мультиплексирование для одиночных `SELECT` | Запрещены многооператорные транзакции (`BEGIN ... COMMIT`) |

### Extended Query Protocol и `max_prepared_statements`

Большинство современных драйверов PostgreSQL (Go `lib/pq` с `Prepare`, `pgx` по умолчанию, Java JDBC, Python `psycopg3`) используют расширенный протокол (Extended Query Protocol): отдельно посылают `Parse` (создать именованное выражение), `Bind` (подставить параметры), `Execute` (выполнить) и `Close`.

С версии 1.21 PgBouncer перехватывает эти сообщения в `transaction` mode, присваивает уникальному тексту запроса внутреннее имя `PGBOUNCER_...` и ведёт на каждом серверном соединении LRU-кэш размером `max_prepared_statements`. Заметь: это именно **размер кэша на один серверный слот**, а не булев флаг `0/1` — значение `1` не даст ошибок, но превратит кэш в постоянное пересоздание (`Close` + `Parse`) на каждом запросе.

</details>

<details>
<summary>Все починки</summary>

### Верные

| Правка | Почему работает | Оговорки |
|---|---|---|
| `max_prepared_statements = 100` + `RELOAD;` + `svc restart` | Включает учёт протокольных prepared statements в PgBouncer и пересоздаёт клиентские соединения `shop` | Размер LRU-кэша на серверный слот: ставить с запасом от числа уникальных запросов |
| Удалить или закомментировать `max_prepared_statements = 0` + `RELOAD;` + `svc restart` | В PgBouncer 1.24.0 значение по умолчанию равно `200` | На PgBouncer 1.21–1.23 дефолт был `0` — лучше писать число явно |
| `max_prepared_statements = 100` + холодный перезапуск PgBouncer (`pkill -QUIT`) | Сбрасывает и серверные, и клиентские соединения разом | Краткий обрыв активных соединений в момент рестарта; `SIGTERM` в 1.23+ ждёт закрытия клиентов |
| `max_prepared_statements = 100` + `RELOAD;` + `KILL shop; RESUME shop;` | Переподключает клиентов без перезапуска бинарника сервиса | После `KILL` обязательно вернуть базу командой `RESUME` |
| `max_prepared_statements = 100` + только `RELOAD;` (подождав несколько секунд) | В PgBouncer 1.24 старые сокеты `shop` при первом сбое `Bind` переоткрываются пулом приложения | Краткий переходный всплеск ошибок в первые секунды; для мгновенного нуля лучше `RELOAD;` + `svc restart` |
| `max_prepared_statements = 50/100` + тюнинг `default_pool_size` (20–25) / `max_db_connections = 0` | Включает учёт и держит серверный пул внутри бюджета `max_connections = 30` (27 слотов для `app`) | Не превышать `max_connections - superuser_reserved_connections` |
| `max_prepared_statements = 100` + `server_reset_query_always = 1` | При `max_prepared_statements > 0` PgBouncer сам очищает и заново готовит кэш после `DISCARD ALL` | Лишние накладные расходы на повторный `Parse` после каждой транзакции |

### Ложные

| Попытка | Что происходит на самом деле |
|---|---|
| `svc restart` / `RELOAD;` / `RECONNECT;` без правки | `max_prepared_statements` остаётся `0`, под конкурентной нагрузкой ошибки возвращаются |
| `pool_mode = session` (глобально, в `[databases]`, с `query_wait_timeout = 0`, `client_idle_timeout = 1` или с убийством флота) | Idle-клиенты и параллельные подключения забирают все серверные слоты, остальные падают по таймауту ожидания пула |
| `pool_mode = session` + `default_pool_size = 100` | Превышает 27 слотов роли `app` при `max_connections = 30` (`remaining connection slots are reserved for roles with the SUPERUSER attribute`) |
| `pool_mode = session` + увеличение `max_connections` в PostgreSQL | Нарушает ресурсный лимит базы, ради которого поставили пулер |
| `pool_mode = statement` | Ломает многооператорные транзакции (`FATAL: transaction blocks not allowed in statement pooling mode`) |
| `server_reset_query = DISCARD ALL` / `DEALLOCATE ALL` / `always = 1` при `max_prepared_statements = 0` | Не восстанавливает клиентские prepared statements на другом бэкенде; при `always = 1` стирает их после каждой транзакции |
| `default_pool_size = 1` или `25`, `server_lifetime = 1` без `max_prepared_statements` | Даже на одном серверном слоте два клиента с именем `"1"` дают `already exists`; короткий `server_lifetime` ускоряет `does not exist` |
| `SET max_prepared_statements = 100;` в админ-консоли | Действует только в памяти до перезапуска PgBouncer |
| `max_client_conn = 20` даже при `max_prepared_statements = 100` | Режет новые клиентские подключения ошибкой `no more connections allowed` |
| Подключение `shop` напрямую к PostgreSQL `:5432` | Обходит пулер; под полным парком клиентов упрётся в `max_connections` |
| Правка `pgbouncer.ini` без `RELOAD;` / перезапуска | Работающий PgBouncer не перечитал файл |

</details>

<details>
<summary>Как устроена проверка починки</summary>

1. **Проба 35 клиентов (`pool-probe`):** проверяет, что админ-консоль PgBouncer отвечает, `max_connections <= 30`, одиночная многооператорная транзакция `BEGIN ... COMMIT` проходит, а 35 одновременных клиентских соединений (больше 27 доступных слотов базы) успешно выполняют транзакции и 3 именованных prepared statements вперемешку.
2. **Контракт и целостность:** создаёт 3 заказа через `POST /orders`, проверяет изменение остатков в PostgreSQL и рост счётчика транзакций `SHOW STATS` в PgBouncer.
3. **Нагрузка с параллельным флотом:** фон `30 req/s` с залпами по `20` запросов в секунду в `shop` одновременно с `35` активными клиентами в PgBouncer (`ErrorRate <= 0.5%`, `p95 <= 250 мс`).
4. **Холодный перезапуск:** перезапускает PgBouncer с нуля (`SIGQUIT`) из `/srv/app/pgbouncer.ini` и `shop`, затем повторяет пробу и нагрузку.

</details>

<details>
<summary>Как не допустить в проде</summary>

- **Конфигурация:** не переносить вслепую старые шаблоны `pgbouncer.ini` между версиями; явно задавать `max_prepared_statements` с запасом на число уникальных запросов (ориентир `100–500`, учитывая память каждого бэкенда PostgreSQL).
- **Kubernetes и облачные БД:** в Amazon RDS, Google Cloud SQL и Managed PostgreSQL `max_connections` жёстко привязан к тарифу, а при автоскейлинге подов в Kubernetes число клиентских соединений легко переваливает за сотни. PgBouncer (как sidecar или отдельный Deployment перед БД) обязан работать в `transaction` mode — и его Helm-чарт/ConfigMap стоит проверять на актуальность `max_prepared_statements` и `default_pool_size`.
- **Нагрузочный тест на стейджинге:** тестировать PgBouncer не одиночными запросами (где 1 клиент сидит на 1 бэкенде и проблема невидима), а с конкурентностью выше `default_pool_size`.
- **Метрики и алерты:** следить за `cl_waiting` и `maxwait` в `SHOW POOLS`, долей ошибок SQLSTATE `26000` / `42P05` в логах PostgreSQL и числом бэкендов против `max_connections`.

</details>
