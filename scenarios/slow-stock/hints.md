## Какой адрес тормозит

Посмотри логи сервиса:

```bash
svc logs
```

Обрати внимание, какой адрес отвечает дольше всего и сколько миллисекунд занимает один запрос.

## Сколько страниц читает запрос

Посмотри план медленного запроса с буферами:

```bash
psql -U postgres -d shop -c "EXPLAIN (ANALYZE, BUFFERS) SELECT category, count(*), coalesce(sum(qty), 0) FROM stock GROUP BY category ORDER BY category"
```

Сравни количество живых строк в таблице `stock` (2 000 товаров) с числом прочитанных 8-килобайтных страниц (`Buffers: shared hit=... read=...`).

## Размер таблицы и мёртвые строки

Посмотри физический размер таблицы `stock`, число живых/мёртвых строк и работает ли автовакуум:

```bash
psql -U postgres -d shop -c "SELECT relname, pg_size_pretty(pg_relation_size(relid)) AS size, n_live_tup, n_dead_tup, autovacuum_count FROM pg_stat_user_tables WHERE relname = 'stock'"
```

В таблице всего 2 000 живых строк (около 3 МБ), но файл занимает десятки мегабайт, а `n_dead_tup` растёт, даже несмотря на ненулевой `autovacuum_count`.

## Почему вакуум не чистит

Запусти ручной `VACUUM` с подробным выводом:

```bash
psql -U postgres -d shop -c "VACUUM (VERBOSE) stock"
```

Обрати внимание на строки `are dead but not yet removable` и `removable cutoff: ...` — кто-то удерживает старый снимок транзакции (`xmin`), поэтому ни `autovacuum`, ни ручной `VACUUM` не имеют права удалить мёртвые версии строк.

## Кто держит старый xmin

Найди сессию с самым старым `xact_start` и непустым `backend_xmin`:

```bash
psql -U postgres -d shop -c "SELECT pid, usename, application_name, state, backend_xmin, now() - xact_start AS xact_age FROM pg_stat_activity WHERE datname = 'shop' ORDER BY xact_start"
```

Увидишь соединение `bi_reader` (`bi-exporter`) в состоянии `idle in transaction`. Оно открыло транзакцию, прочитало `stock` и зависло, не закрыв её.

## Почему недостаточно просто убить сессию

Если просто выполнить `pg_terminate_backend(pid)`, внешний `bi-exporter` через несколько секунд переподключится и снова зависнет в `idle in transaction`.

Нужно настроить таймаут `idle_in_transaction_session_timeout` (например, `5s`–`10s`) в PostgreSQL — на роль `bi_reader` (`ALTER ROLE bi_reader SET ...`) или глобально (`ALTER SYSTEM SET ...` + `SELECT pg_reload_conf()`). После этого обязательно заверши **уже зависшую** сессию: смена настройки роли действует только на новые подключения, а `pg_reload_conf()` не взводит таймер на сессии, которая уже спит.

## Почему обычного VACUUM недостаточно

Обычный `VACUUM` помечает мёртвые строки свободными для будущих записей, но почти не сжимает уже раздутый файл и не возвращает страницы из середины файла ОС — `Seq Scan` продолжит обходить тысячи пустых страниц. Чтобы вернуть таблице нормальный размер (~3 МБ), сожми её через `VACUUM FULL stock` (или `CLUSTER`).

Важно: запускай `VACUUM FULL stock` только **после** обрыва зависшей транзакции `bi_reader` — иначе она будет держать блокировку чтения (`AccessShareLock`) на `stock`, и `VACUUM FULL` встанет в очередь, заблокировав весь сервис.

## Готовая правка

Настрой таймаут для роли аналитики, заверши зависшую транзакцию и сожми таблицу:

```bash
psql -U postgres -d shop -v ON_ERROR_STOP=1 \
  -c "ALTER ROLE bi_reader SET idle_in_transaction_session_timeout = '5s'" \
  -c "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = 'bi-exporter' AND state = 'idle in transaction'" \
  -c "VACUUM FULL stock"
```

*(Можно также задать `idle_in_transaction_session_timeout` глобально через `ALTER SYSTEM` + `SELECT pg_reload_conf();` или использовать `transaction_timeout` в PostgreSQL 17.)*
