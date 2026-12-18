# Разбор сюжета `slow-stock` (каталог №6)

## 1. Разбор `incident-engineer` до кода (18.12)

### Главные физические ограничения
1. **Одиночный `Seq Scan` на 100–200 МБ bloat в page cache не даст `p95 > 300 мс`:**
   - В `slow-orders` 230 МБ (`orders`, 4 млн строк) сканируются за ~90 мс на быстром CI-раннере (`EPYC 9V45`) и ~100–200 мс на ноутбуке.
   - У `stock` на 100 МБ (~65 тыс. кортежей по ~1,5 КБ) одиночный `Seq Scan` в page cache займёт ~15–40 мс.
   - Решение: двухфазный профиль — `Rise` поднимает частоту `GET /stock/summary` до ~120–150 RPS, чтобы насытить 2 vCPU очередью в пуле `sql.DB` (калибруется на ВМ).
2. **Риск `ENOSPC` на диске при непрерывной записи 500–1000 строк/с:**
   - На `TierStandard` (1 GiB диск, минус 5% ext4 и `pg_wal`) рост ~1,5–2 МБ/с забьёт диск за 6–8 минут.
   - Решение: `TierLarge` (2 GiB диск, как заложено в ADR 0014 для №6) + двухфазная нагрузка: тихая фаза `Load` (0..50 с) быстро накапливает ~65–75 МБ bloat пакетными `POST /stock/sync`, а в `Rise` запись снижается до ~100 строк/с (~9 МБ/мин). За 60 минут расследования запас диска остаётся с большим резервом.

### Нюансы PostgreSQL 17
- `TOAST_TUPLE_THRESHOLD = 2032` Б: `details` держим ASCII ~1300–1500 Б, чтобы кортеж жил inline в heap и не уезжал в TOAST.
- `max_wal_size = 128MB`, `min_wal_size = 32MB`, `max_parallel_workers_per_gather = 0`, `shared_buffers = 32MB`, `autovacuum = on`, `autovacuum_naptime = 5s`, `autovacuum_vacuum_scale_factor = 0.05`.
- `pg_reload_conf()` не взводит таймер `idle_in_transaction_session_timeout` для уже спящей сессии `bi_reader` — её нужно добить через `pg_terminate_backend`.
- Пока `bi_reader` держит транзакцию после `SELECT`, на `stock` висит `AccessShareLock` — запуск `VACUUM FULL stock` до обрыва `bi_reader` заблокирует весь сервис.
- `n_dead_tup` при валидном `idle_in_transaction_session_timeout = '10s'` скачет пилой (копится за окно до 10 с + `naptime = 5s`), поэтому порог по `n_dead_tup` должен это учитывать, а стабильность контролируется по `pg_relation_size('stock') <= 24 MiB`.

### Требования к проверкам (поведенческим)
- **`bi-probe`:** подключается под `bi_reader` (`application_name=bi-exporter`), проверяет быстрый `SELECT` (ловит `DROP ROLE`/`REVOKE`/`statement_timeout = 1ms`), затем ждёт в `BEGIN; SELECT ...` до 15 с и проверяет именно SQLSTATE `25P03` (`idle_in_transaction_session_timeout`) или `25P04` (`transaction_timeout`), отвергая `57P01` (`pg_terminate_backend` в фоне) и таймаут. Автоматически принимает `ALTER SYSTEM`, `postgresql.conf`, `ALTER ROLE bi_reader`, `ALTER DATABASE` и `transaction_timeout`.
- **Порог `pg_relation_size('stock') <= 24 MiB`:** отсекает отсутствие `VACUUM FULL`, «покрывающий индекс + обычный `VACUUM`», «таблицу-счётчик на триггере» и `autovacuum = off`.
- **`direct-stock-update` + проверка `count(*) = 2000` и непустого `details`:** отсекает кеш в Go, материализованное представление, `TRUNCATE` и обнуление `details`.
- **`track_counts = on`:** отсекает сокрытие `n_dead_tup` и отключение autovacuum через `track_counts = off`.
- **Короткая многооператорная транзакция `POST /orders`:** ловит слишком короткий глобальный таймаут (например `5ms`).
- **Сортировка `id` в `POST /stock/sync`:** исключает случайные дедлоки между параллельными батчами.

## 2. Решения пользователя (18.12)
- ID сюжета: `slow-stock` («Остатки всё медленнее»).
- Тир ресурсов: `TierLarge` (2 vCPU / 2 GiB RAM / 2 GiB диск).

## 3. Ревью проверок и текстов (18.12)
- **`methodist`:** убран спойлер «зависшие транзакции дольше 10–15 с» из `briefing.md`; ступень 6 в `hints.md` разбита на две (таймаут vs `VACUUM FULL`); `debrief.md` полностью приведён к `docs/debrief-guide.md` (фрагмент кода `①②③`, шаги с командами, «Быстро/Эталон», честные оговорки про `VACUUM FULL` в проде, цитата `>`, 7 блоков `<details>`).
- **`incident-engineer`:** закрыт обход `autovacuum_enabled = false + fillfactor = 50` (проверка `autovacuum` в `stock-stats` и `checkLoadAndBloat`); закрыта частичная порча `details` через `min(length(details))`; устранено противоречие 15s vs `maxDeadTuples` (порог `bi-probe` сужен до 10 с, `maxDeadTuples = 8000`); `RelBytes > maxRelBytes` проверяется раньше `ErrorRate`; поправлен самоубийственный `pkill -9 -f` на `pkill -9 -x exporter`; добавлены 5 новых случаев в `repairs.go` (итого 25 случаев: 7 верных, 18 ложных); `stock-stats` защищён от пустой строки после `pg_stat_reset()`; `boot` защищён `|| echo 0` под `set -e`.
