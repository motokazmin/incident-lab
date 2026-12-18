# Разбор: «Остатки всё медленнее»

## Что случилось

В базе `shop` таблица `stock` хранит всего 2 000 живых товаров — в чистом виде это около 3,2 МБ (примерно 400 страниц по 8 КБ). Во время утренней синхронизации остатков и оформления заказов строки в `stock` часто обновляются (`UPDATE`).

В PostgreSQL работает многоверсионность (`MVCC` — Multi-Version Concurrency Control): `UPDATE` не перезаписывает строку на месте, а помечает старую версию мёртвой (записывает в поле `xmax`) и добавляет новую. Обычно эти мёртвые версии быстро вычищает фоновый процесс очистки (`autovacuum`), и освобождённые страницы переиспользуются.

Но одновременно к базе подключился внешний экспортёр аналитики (`bi_reader` / `bi-exporter`). Чтобы выгрузить согласованный срез данных, он открыл транзакцию с уровнем изоляции `REPEATABLE READ`, прочитал таблицу и завис в состоянии `idle in transaction` (транзакция открыта, но клиент ничего не делает). Первый запрос зафиксировал горизонт видимости этой транзакции (`backend_xmin`). Пока она открыта, PostgreSQL обязан хранить **все** версии строк, изменённые после этого момента — иначе снимок данных для транзакции нарушится.

В результате `autovacuum` регулярно запускался, но не мог удалить ни одной мёртвой версии новее `backend_xmin`. За время утренней синхронизации таблица `stock` испытала сильное раздувание (`bloat` — десятки мегабайт мёртвых версий при 2 000 живых строк). Когда пошёл дневной трафик витрины `GET /stock/summary`, последовательное чтение всей таблицы (`Seq Scan`) перестало помещаться в буферный кеш базы (`shared_buffers = 32MB`), загрузило оба ядра процессора и увело 95-й перцентиль времени ответа (`p95`) за 300 мс.

Чтобы устранить проблему, нужно ограничить время простоя в транзакции на стороне PostgreSQL (`idle_in_transaction_session_timeout`), оборвать уже зависшую сессию и сжать раздутый файл таблицы (`VACUUM FULL stock`).

## Что сломано в коде

Код сервиса `shop` в `/srv/app` исправен: запросы короткие, транзакция `POST /orders` закрывается сразу, а пакетные `UPDATE` в `POST /stock/sync` сортируют `id` и не создают взаимных блокировок.

Поломка возникает на стыке чужого экспортёра и конфигурации PostgreSQL:

```go
// Внешний процесс /opt/bi/exporter (код чужой команды, вне /srv/app)
simpleQuery(conn, "BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ; SELECT count(*), sum(qty) FROM stock;", 5*time.Second) // ①
// Дальше клиент ждёт ответа от внешней BI-системы и не шлёт COMMIT/ROLLBACK                                                  // ②
```

```ini
# /var/lib/postgresql/data/postgresql.conf (значение по умолчанию)
# idle_in_transaction_session_timeout = 0                                        # ③
```

- **①** Запрос внутри `BEGIN` фиксирует снимок транзакции (`backend_xmin`).
- **②** Клиент зависает в состоянии `idle in transaction`, а при обрыве соединения через 3 секунды переподключается и снова открывает такую же транзакцию.
- **③** По умолчанию в PostgreSQL таймаут простоя в транзакции выключен (`0`), поэтому база позволяет одной забытой сессии неограниченно долго блокировать очистку всей базы.

## Как это находится

**1. Какой адрес тормозит?** (подсказка «Какой адрес тормозит»)
```bash
svc logs
```
Ищи строки с большим `dur=`. Видно, что тормозит `GET /stock/summary`, а точечные `GET /stock/{id}` отвечают быстро.

**2. Сколько страниц читает запрос?** (подсказка «Сколько страниц читает запрос»)
```bash
psql -U postgres -d shop -c "EXPLAIN (ANALYZE, BUFFERS) SELECT category, count(*), coalesce(sum(qty), 0) FROM stock GROUP BY category ORDER BY category"
```
Ищи `Seq Scan on stock` и строку `Buffers: shared hit=... read=...`. В таблице всего 2 000 живых строк (~400 страниц), но запрос читает тысячи страниц — значит, файл таблицы сильно раздут.

**3. Работает ли автовакуум и сколько мёртвых строк?** (подсказка «Размер таблицы и мёртвые строки»)
```bash
psql -U postgres -d shop -c "SELECT relname, pg_size_pretty(pg_relation_size(relid)) AS size, n_live_tup, n_dead_tup, autovacuum_count FROM pg_stat_user_tables WHERE relname = 'stock'"
```
`n_live_tup` около 2 000, размер таблицы — десятки мегабайт, `n_dead_tup` растёт, и при этом `autovacuum_count > 0`. Автовакуум не выключен — ему что-то мешает удалять старые версии.

**4. Почему вакуум не может их удалить?** (подсказка «Почему вакуум не чистит»)
```bash
psql -U postgres -d shop -c "VACUUM (VERBOSE) stock"
```
В выводе будут строки `are dead but not yet removable` и `removable cutoff: ...`. Значит, в базе есть старая транзакция, удерживающая горизонт видимости (`xmin`).

**5. Кто держит старый `xmin`?** (подсказка «Кто держит старый xmin»)
```bash
psql -U postgres -d shop -c "SELECT pid, usename, application_name, state, backend_xmin, now() - xact_start AS xact_age FROM pg_stat_activity WHERE datname = 'shop' ORDER BY xact_start"
```
Верхняя строка — сессия `bi_reader` (`bi-exporter`) в состоянии `idle in transaction` с тем самым `backend_xmin`. На утренней синхронизации это не было заметно, пока чтений сводки было мало, но дневной трафик сразу упёрся в процессор на сканировании раздутого файла. Примеры реального вывода — в разделе «Подробнее».

## Как чинить

**Быстро (точечно на роль аналитики):**
Задать `idle_in_transaction_session_timeout` для роли `bi_reader` (не больше 10 с), завершить уже зависшую сессию и сжать таблицу:

```bash
psql -U postgres -d shop -v ON_ERROR_STOP=1 \
  -c "ALTER ROLE bi_reader SET idle_in_transaction_session_timeout = '5s'" \
  -c "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = 'bi-exporter' AND state = 'idle in transaction'" \
  -c "VACUUM FULL stock"
```

**Эталон (защита всего кластера):**
Выставить разумный глобальный `idle_in_transaction_session_timeout` через `ALTER SYSTEM` + `SELECT pg_reload_conf();` (или в `postgresql.conf`) и более строгий лимит для роли аналитики (либо `transaction_timeout` в PostgreSQL 17, если нужно ограничить и долгие активные запросы).

Три важных детали для продакшена:
1. `ALTER ROLE ... SET` действует только на **новые** подключения, а `pg_reload_conf()` не взводит таймер на уже спящей сессии — текущую зависшую транзакцию нужно завершить вручную через `pg_terminate_backend(pid)`.
2. `VACUUM FULL` берёт полную блокировку таблицы (`AccessExclusiveLock`) и требует свободного места на диске под новую копию таблицы и всех индексов. Если запустить `VACUUM FULL` **до** обрыва `bi_reader`, он встанет в очередь за её блокировкой чтения (`AccessShareLock`), а все новые `SELECT` и `UPDATE` сервиса встанут в очередь за ним — сайт встанет намертво.
3. На таблице в 2 000 живых строк (~3,2 МБ) `VACUUM FULL` занимает десятки миллисекунд и безопасен. На многогигабайтных таблицах под трафиком в проде вместо `VACUUM FULL` используют `pg_repack` или `pg_squeeze` (и всегда проверяют `n_live_tup` и ставят `lock_timeout`).

## Почему очевидные «починки» не работают

Проверка смотрит на поведение системы, а не на текст правки.

- **Перезапуск `shop` или PostgreSQL.** Внешний экспортёр аналитики через 3 секунды переподключается и снова вешает `idle in transaction`, а раздутый файл таблицы остаётся на диске.
- **Только `pg_terminate_backend` и `VACUUM FULL` (без таймаута).** Таблица сжимается на несколько секунд, после чего экспортёр переподключается и снова блокирует `autovacuum` — раздувание начинается заново.
- **Таймаут + обычный `VACUUM` (без `VACUUM FULL`).** Обычный `VACUUM` помечает свободные слоты в карте свободного места (`FSM` — Free Space Map) для будущих записей, но почти не сжимает уже раздутый файл и не возвращает страницы из середины файла ОС. Последовательное чтение продолжает обходить тысячи страниц.
- **Покрывающий индекс `(category, qty)` без сжатия таблицы.** Индекс маскирует замедление сводки, но сама таблица `stock` остаётся раздутой на десятки мегабайт и продолжает занимать диск и буферы.
- **`statement_timeout` или `idle_session_timeout` вместо `idle_in_transaction_session_timeout`.** `SELECT` у аналитики выполняется за миллисекунды (`statement_timeout` не срабатывает), а `idle_session_timeout` по дизайну PostgreSQL не обрывает сессии внутри открытой транзакции.
- **Отключить `bi_reader` или убить процесс экспортёра.** В проде аналитика работает на другой машине и нужна бизнесу: база должна сама ограничивать время простоя в транзакции, не ломая быстрые чтения.

## Правило на будущее

> `autovacuum_count` растёт ≠ автовакуум чистит: `EXPLAIN (ANALYZE, BUFFERS)` → `n_dead_tup` → `VACUUM (VERBOSE)` (`oldest xmin`) → `pg_stat_activity` (`backend_xmin`). Помни: `pg_reload_conf()` не разбудит спящую сессию, а обычный `VACUUM` не сожмёт раздутый файл.

## Подробнее

<details>
<summary>Как устроена система и что происходило по времени</summary>

```text
Нагрузка (хост) ─> shop (:8080, пул 15) ─> PostgreSQL 17 (shared_buffers 32MB, autovacuum_naptime 5s)
                                                 ^
                          /opt/bi/exporter ──────┘ (роль bi_reader, idle in transaction)
```

| Фаза | Время | Что происходит |
|---|---|---|
| Старт (`boot`) | 0 с | Запускается PostgreSQL и `/opt/bi/exporter`, фиксируя `backend_xmin` до начала трафика. |
| Утренняя синхронизация (`Load`) | 0..50 с | Пакетные `POST /stock/sync` (~875 обновлённых строк/с) и редкие чтения сводки (5 req/s). Таблица `stock` раздувается с ~3,2 МБ до ~70 МБ, но `p95` остаётся низким. |
| Дневной трафик (`Rise`) | с 50 с | Чтения `GET /stock/summary` растут до 130 req/s, записи снижаются до ~100 строк/с (~9 МБ/мин). Сканирование раздутой таблицы насыщает 2 vCPU, `p95` уходит за 300 мс. |

</details>

<details>
<summary>Механика по звеньям</summary>

1. Каждая строка `stock` весит ~1,5 КБ (ниже порога сжатия `TOAST` 2032 Б), на 8 КБ страницу влезает 5 строк.
2. `UPDATE` создаёт новую версию строки и помечает старую (`xmax`). Пока `bi-exporter` держит старый `backend_xmin`, ни внутристраничная очистка, ни `autovacuum` не имеют права удалить версии новее этого `xmin`.
3. Страницы переполняются, PostgreSQL выделяет новые — файл таблицы растёт линейно со скоростью обновлений.
4. Как только размер `stock` превышает четверть `shared_buffers` (> 8 МБ), `Seq Scan` переключается на кольцевой буфер 256 КБ и начинает делать тысячи системных вызовов чтения из кеша ОС, сжигая процессор на проверке видимости десятков тысяч мёртвых кортежей.
5. Очередь запросов копится в пуле `sql.DB` (15 соединений), и время ответа уходит за 300 мс (а часть запросов — в таймаут 1,5 с).

</details>

<details>
<summary>Примеры вывода и как их читать</summary>

*(Числа ниже — ориентировочные значения до калибровки; на живом стенде конкретные цифры зависят от времени простоя.)*

`EXPLAIN (ANALYZE, BUFFERS)` на раздутой таблице:
```text
Sort  (actual time=38.4..38.4 rows=10 loops=1)
  Buffers: shared hit=120 read=9400
  ->  HashAggregate  (actual time=38.2..38.2 rows=10 loops=1)
        ->  Seq Scan on stock  (actual time=0.05..36.1 rows=2000 loops=1)
              Buffers: shared hit=120 read=9400
```
9 520 страниц по 8 КБ ≈ 74 МБ прочитано ради 2 000 живых строк.

`VACUUM (VERBOSE) stock` (снимок с живого стенда сразу после алерта):
```text
INFO:  vacuuming "shop.public.stock"
INFO:  finished vacuuming "shop.public.stock": index scans: 0
pages: 0 removed, 17196 remain, 17196 scanned (100.00% of total)
tuples: 0 removed, 85976 remain, 83993 are dead but not yet removable
removable cutoff: 754, which was 1551 XIDs old when operation ended
```
Ключевые строки — `83993 are dead but not yet removable` (17 196 страниц ≈ 134 МБ при 2 000 живых строк) и `removable cutoff: 754`.

</details>

<details>
<summary>Теория: MVCC, раздувание, таймауты и другие держатели xmin</summary>

- **Обычный `VACUUM` vs `VACUUM FULL` vs `pg_repack`:**
  - `VACUUM` работает онлайн, не блокирует `SELECT`/`UPDATE`, помечает место свободным в `FSM` и может обрезать только полностью пустые страницы с самого конца файла.
  - `VACUUM FULL` (и `CLUSTER`) переписывает таблицу в новый компактный файл под `AccessExclusiveLock`, требуя свободного места на диске под копию.
  - `pg_repack` пересобирает таблицу в фоне через триггер и меняет файлы с короткой блокировкой.
- **Таймауты PostgreSQL 17:**
  - `statement_timeout` — прерывает один долгий запрос (`active`).
  - `idle_in_transaction_session_timeout` — прерывает простой внутри открытой транзакции (`idle in transaction`, код `25P03`).
  - `transaction_timeout` (появился в PostgreSQL 17) — ограничивает суммарную длительность транзакции целиком (`25P04`).
  - `idle_session_timeout` — прерывает простой **вне** транзакции (`idle`, `57P05`).
- **Что ещё удерживает `xmin` кроме `idle in transaction`:**
  1. Долгая активная транзакция (`state = 'active'`).
  2. Забытая подготовленная транзакция двухфазного коммита (`pg_prepared_xacts`) — держит `xmin` даже после рестарта PostgreSQL.
  3. Брошенный слот репликации (`pg_replication_slots`) с `hot_standby_feedback = on`.

</details>

<details>
<summary>Все починки: верные и ложные</summary>

**Верные починки (проходят проверку):**

| Починка | Комментарий |
|---|---|
| `ALTER ROLE bi_reader SET idle_in_transaction_session_timeout = '5s'` + `pg_terminate_backend` + `VACUUM FULL stock` | Точечная настройка на роль аналитики. |
| `ALTER SYSTEM SET idle_in_transaction_session_timeout = '5s'` + `pg_reload_conf()` + `pg_terminate_backend` + `VACUUM FULL stock` | Глобальная настройка, переживает рестарт PG. |
| Правка `postgresql.conf` + `pg_reload_conf()` + `pg_terminate_backend` + `VACUUM FULL stock` | Эквивалент `ALTER SYSTEM`. |
| `ALTER DATABASE shop SET idle_in_transaction_session_timeout = '5s'` + `pg_terminate_backend` + `VACUUM FULL stock` | Настройка на уровне базы `shop`. |
| `ALTER ROLE bi_reader SET transaction_timeout = '5s'` (PG 17) + `pg_terminate_backend` + `VACUUM FULL stock` | Ограничение полного времени транзакции. |
| `CLUSTER stock USING stock_pkey` вместо `VACUUM FULL` | Переписывает таблицу в компактный файл. |
| `ALTER TABLE stock SET (fillfactor = 70)` + таймаут + `VACUUM FULL` | Оставляет место на страницах под HOT-обновления. |

**Ложные починки (отвергаются проверкой):**

| Попытка | Почему не работает |
|---|---|
| `svc restart` / рестарт PostgreSQL | `bi-exporter` переподключается, файл таблицы остаётся раздутым. |
| `pg_terminate_backend` + `VACUUM FULL` без таймаута | Следующее подключение `bi-exporter` снова зависает. |
| Таймаут + обычный `VACUUM ANALYZE` без `VACUUM FULL` | Размер таблицы остаётся > 24 МиБ. |
| Покрывающий индекс `(category, qty)` + таймаут + обычный `VACUUM` | Маскирует `GROUP BY`, но таблица остаётся раздутой. |
| Обычный индекс по `category` без починки | Не останавливает рост таблицы и зависание `bi_reader`. |
| `REVOKE CONNECT` / `DROP ROLE bi_reader` | Ломает обязательное чтение для аналитики. |
| Остановка `/opt/bi/exporter` | База остаётся без таймаута для новых сессий `bi_reader`. |
| `statement_timeout` или `idle_session_timeout` | Не срабатывают на `idle in transaction`. |
| Слишком длинный таймаут (`20s`) | Зависшая транзакция держит `xmin` дольше допустимого лимита 10 с. |
| `ALTER SYSTEM` без `pg_reload_conf()` | Параметр не применён к работающему серверу. |
| `autovacuum_enabled = false` (даже с `fillfactor = 50`) | Автовакуум выключен. |
| `track_counts = off` | Прячет статистику и выключает автовакуум. |
| Слишком короткий глобальный `transaction_timeout = '1ms'` | Рвёт живые заказы `POST /orders`. |
| Обнуление `details` + `VACUUM FULL` | Порча данных ради уменьшения размера. |
| Кеш сводки в памяти Go (с починкой базы или без) | Отдаёт устаревшие остатки после прямого `UPDATE` в БД. |

</details>

<details>
<summary>Как устроена проверка починки</summary>

1. **Проба аналитики:** отдельная утилита подключается под `bi_reader`, проверяет быстрый `SELECT`, затем открывает `BEGIN; SELECT ...` и ждёт до 11 с — PostgreSQL должен сам разорвать соединение кодом `25P03` (`idle_in_transaction_session_timeout`) или `25P04` (`transaction_timeout`), а не `57P01` (`pg_terminate_backend`) и не по таймауту ожидания.
2. **Целостность и свежесть:** проверяются 10 категорий, 2 000 товаров, длина `details >= 1000` байт по всей таблице, обновление через `POST /stock/sync` и прямой `UPDATE` в БД в обход сервиса.
3. **Нагрузка и отсутствие раздувания (25 с):** проверяются `track_counts = on`, включённый `autovacuum`, `pg_relation_size('stock') <= 24 MiB`, `n_dead_tup <= 8000`, доля ошибок `<= 0,5%` и `p95 <= 150 мс`.
4. **Перезапуск сервиса:** `restart-service` и короткая проверочная нагрузка.

</details>

<details>
<summary>Как не допустить в продакшене</summary>

- Выставляй `idle_in_transaction_session_timeout` (например, `30s`–`60s` для OLTP-ролей и `10s`–`30s` для аналитики) прямо в шаблоне конфигурации кластера (Patroni, RDS Parameter Group, CloudNativePG).
- Выноси BI и тяжёлые отчёты на отдельную read-реплику (с выключенным `hot_standby_feedback`, если реплика может держать долгие запросы).
- Настрой алерты на возраст самой старой открытой транзакции (`max(now() - xact_start)` в `pg_stat_activity`), долю `n_dead_tup / n_live_tup` и отношение размера таблицы к её ожидаемому объёму.

</details>
