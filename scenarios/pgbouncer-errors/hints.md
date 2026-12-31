## 1. Что в логах сервиса

Посмотри, какие именно ошибки возвращает `shop` при `500` (сообщение базы пишется строкой перед `status=500`):

```bash
grep -B 1 "status=500" /var/log/shop.log | tail -n 15
```

Обрати внимание на текст ошибок базы — они противоречат друг другу: то одного и того же имени «не существует», то оно «уже существует».

## 2. Что видит сам PostgreSQL

Сверься с журналом PostgreSQL:

```bash
grep "prepared statement" /var/log/postgresql.log | tail -n 10
```

PostgreSQL жалуется на протокольные подготовленные выражения (`prepared statement "1"` / `"2"`), которые привязаны к конкретному серверному соединению.

## 3. Почему нельзя просто увеличить соединения базы

Проверь лимит подключений в PostgreSQL:

```bash
psql -X -h 127.0.0.1 -p 5432 -U postgres -d shop -c "SHOW max_connections;"
```

В базе всего `30` слотов (из них `3` зарезервированы под суперпользователя). Именно поэтому перед ней стоит PgBouncer.

## 4. Как работает пул PgBouncer

Зайди в админ-консоль PgBouncer и посмотри на активные пулы:

```bash
psql -X -h 127.0.0.1 -p 6432 -U postgres pgbouncer -c "SHOW POOLS;"
```

Посмотри на `pool_mode` (`transaction`) и на число клиентов `cl_active` (активных клиентских подключений — их больше 50: `shop` плюс соседние воркеры) против серверных соединений `sv_active + sv_idle` (до 15).
В режиме `transaction` PgBouncer после каждой транзакции может выдать клиенту другое серверное соединение PostgreSQL — а в режиме `session` 50+ клиентов не поместятся в 30 слотов базы.

## 5. Версия и настройки подготовленных выражений в PgBouncer

Проверь версию PgBouncer и текущие настройки:

```bash
psql -X -h 127.0.0.1 -p 6432 -U postgres pgbouncer -c "SHOW VERSION;" -c "SHOW CONFIG;" | grep -E "PgBouncer|max_prepared_statements|pool_mode"
```

С версии 1.21 PgBouncer сам поддерживает протокольные подготовленные выражения в режиме `transaction`, если включён параметр `max_prepared_statements` (в 1.24 дефолт уже `200`, но в `/srv/app/pgbouncer.ini` явно оставлен `0` со старого шаблона).

## 6. Готовая правка

В редакторе справа в `/srv/app/pgbouncer.ini` замени `max_prepared_statements = 0` на `max_prepared_statements = 100` (или удали/закомментируй эту строку, чтобы заработал дефолт `200`) и сохрани (`Ctrl+S`).

Затем перечитай конфиг и переподключи старые соединения сервиса (один `RELOAD;` в PgBouncer 1.24 тоже сработает, но на уже открытых соединениях `shop` ещё 1–2 секунды промелькнут единичные ошибки, пока пул их не переоткроет; с `svc restart` ошибки уходят сразу):

```bash
psql -X -h 127.0.0.1 -p 6432 -U postgres pgbouncer -c "RELOAD;" && svc restart
```

Либо перезапусти PgBouncer целиком (в PgBouncer 1.23+ для немедленного останова нужен `SIGQUIT`, так как `SIGTERM` ждёт закрытия всех клиентских соединений):

```bash
pkill -QUIT -x pgbouncer && sleep 0.3 && pgbouncer -d /srv/app/pgbouncer.ini
```
