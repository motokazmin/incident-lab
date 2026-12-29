# Разборы сюжета `lost-messages` (№52 «Сообщения исчезают»)

Дата: 29.12.2026. Ветка: `lost-messages`.

## 1. Архитектурный разбор (`scenario-architect`, `Gemini Neon (High)`)

- **Каркас (`platform/`):** правок не требуется. Класс сюжетов «Брокер сообщений» (№49–52) целиком реализуется поверх `PROBE_ADDR` (ADR 0018), `Scenario.Metric` (ADR 0016) и `Scenario.Fault` (ADR 0015). Оформлен [ADR 0019](../adr/0019-message-broker-scenarios.md).
- **Выбор брокера:** для №52 (а также №49, №50, №21) выбран **NATS JetStream** (`nats-server` из Alpine 3.22 `community`): ~30–40 МиБ RAM, старт < 0,5 с, мгновенный HTTP-мониторинг `:8222/jsz` под 2–3 с лимиты каркаса. RabbitMQ оставлен точечно для №51 (`connection.blocked`).
- **Разделение процессов:** внешний продюсер `/opt/orders/orders` (`:8080`) → NATS JetStream → учебный воркер `fulfillment` (`/srv/app`, `PROBE_ADDR=127.0.0.1:8081/health`) → внешний идемпотентный склад `/opt/warehouse/warehouse` (`:9090`). Исключает конфликт `SIGKILL` воркера с `LoadFailed == 0` и обход брокера правкой API.

## 2. Разбор до кода (`incident-engineer`, `Gemini Neon (High)`)

- **Неизменяемость `AckPolicy` в NATS:** баг нельзя сажать в `AckNonePolicy` (обновление до `AckExplicitPolicy` падает с ошибкой). Консьюмер изначально создаётся с `AckExplicitPolicy`, `AckWait: 5s`, `MaxDeliver: -1`, `PullMaxMessages(16)`, а баг в коде — ранний `msg.Ack()` в начале `handle()`.
- **`SIGKILL` только в проверках, не в `Scenario.Fault`:** убийство воркера в фоновом `Fault` пишет «сигнал KILL, код 137» и уводит дежурного искать OOM Killer. В фоновом `Fault` — только 3-секундные волны `503` от склада каждые 15 с; требование переживать `SIGKILL` зафиксировано в `briefing.md` и проверяется в `checks.go`.
- **Точная метрика без шума:** `orders-lost` (окно 45 с, порог алерта 5) считает заказы, отсутствующие на складе, для которых `stream_seq <= ack_floor` (или `AckNone`/нет pending) — даёт ровно `0` на любой верной починке, включая ожидание `AckWait = 5s`.

## 3. Разбор после готовых проверок (`incident-engineer`, `Gemini Neon (High)`)

Внесены все 6 находок:
1. **(P0) Полный обход проверок «удалить `msg.Ack()` совсем»:** в `checkBaseline` добавлено ожидание сдвига `ack_floor >= maxSeq` (с `hintNoAck` и новым 15-м ложным кейсом в `repairs.go`).
2. **(P0) Переполнение `MaxActionOut` (64 КБ) через 12,4 минуты:** в `image/actions/warehouse-accepted` добавлен `?prefix=chk-`, в `warehouse/main.go` введён лимит `maxPrefixOut = 1000` самых свежих записей.
3. **(P0) Флак `FailAt` у `NakWithDelay + AckWait 10m`:** `checkCrashInFlight` переставлена перед `checkCrashDuringOutage` (4-й проверкой), где `SIGKILL` детерминированно бьёт до вызова `Nak`.
4. **(P1) `AckNonePolicy` при `ack_floor == 0` и `MaxDeliver: 2`:** в `checkWarehouseFailure` проверяется закрытие пачки через `closedDuringOutage` (`ack_floor >= minSeq || (ack_pending == 0 && pending == 0)`), а в `checkBaseline` `AckNone` пропускается дальше по `config.ack_policy == "none"`.
5. **(P1) Гонка `slowDelay = 600ms` на медленном CI:** `slowDelay` поднят до `1500ms`, `inFlightTarget = 3`, пачка из 12 заказов шлётся одним залпом.
6. **(P1) Слепое пятно `orders-lost` при создании нового консьюмера:** `hasPending` считается только по активному консьюмеру с максимальным `delivered.stream_seq`, учитывается `AckNone`.

## 4. Методический разбор (`methodist`, `Gemini Hydrogen (Medium)`)

- Подтверждены симптоматичность названия, отсутствие спойлеров в ранних ступенях, 100% совпадение 5 команд в `hints.md`, `reference.go` и `debrief.md`, размер правки (удаление 4 строк, добавление 7 без новых импортов), привязка подсказок `checks.go` к признакам системы.
- Внесены 5 стилистических правок: пояснены `durable-консьюмер`, `ack_floor`, `ack_pending`, убрано «просто» в `debrief.md`, заменены `poison pill` → «отравленное сообщение» и `RTT` → «дополнительный сетевой запрос-ответ до брокера».
