# Архитектура

Детали — [plan.md](plan.md), решения — [adr/](adr/).

## Зоны

- **Каркас, `platform/`** (меняется редко): шлюз, стенды, песочницы, нагрузка, проверяющий, агент в госте.
- **Прикладной код, `scenarios/`** (меняется часто): сюжеты инцидентов и их список `scenarios.All()`. Сюжет — папка, см. ниже. Сервис — либо отдельный Go-модуль с `vendor` (сети в песочнице нет), либо конфигурационный сюжет без исходников Go в `/srv/app` ([ADR 0018](adr/0018-config-scenarios-and-reverse-proxy.md)).
- **Веб, `web/`:** TypeScript, Vite, xterm.js, Monaco. Графики — свой SVG. Markdown текстов сюжета — `marked` и `DOMPurify` (`dom.ts`); разбор — вкладка над редактором (`debrief.ts`, [ADR 0012](adr/0012-debrief.md)).

Сюжет задаёт нагрузку, алерт, проверки и тексты. Лимиты и жизненный цикл у каркаса.

## Папка сюжета

Новый сюжет — папка `scenarios/<id>/` и строка в `scenarios.All()`, см. [ADR 0005](adr/0005-scenario-is-a-folder.md).

```text
scenarios/<id>/
  scenario.go             декларация: ID, тексты, алерт, нагрузка
  checks.go               проверки починки
  repairs.go              верные и ложные починки для e2e
  reference.go            эталонный путь, команды из подсказок
  briefing.md debrief.md hints.md
  image/  Dockerfile boot service.env schema.sql postgresql.lab.conf actions/
  service/                учебный сервис с vendor
```

Общая обвязка лежит в `platform/guest` и попадает в базовый образ: `svc`, `lab-pg-start`, `lab-service-start` (супервизор: строка о выходе, счётчик перезапусков, cgroup по `MEMORY_MAX`), `lab-service-run` (с `MEMORY_MAX` — запуск с копии в tmpfs), `lab-setup`, действия `restart-service`, `service-restarts`, а для сюжетов с `MEMORY_MAX` — `memory-limit` и `oom-events`. Агент защищён от OOM killer, см. [ADR 0007](adr/0007-service-crash-and-memory-limit.md). Вход стенда всегда `127.0.0.1:8080`, код всегда в `/srv/app`.

Сборка: `scripts/build-images.sh [id]`. Проверка: `TestContract` без виртуалок, на настоящих — `scripts/e2e.sh changed`, после пуша — `.github/workflows/e2e.yml` ([ADR 0011](adr/0011-e2e-in-ci.md)), уровни в [ADR 0008](adr/0008-e2e-levels.md). Контракт каркаса — e2e, кроме `TestScenario`, на сюжетах `fwPlain` и `fwMemory`: `TestServiceExit`, `TestSvcRestart`, `TestSvcDeploy`, `TestServiceOOM`, `TestServiceCgroup`, `TestSandboxResources`, `TestTerminalSignals`, `TestOrphansReaped`, `TestLogColors`, `TestPipeline`. Сервер и e2e берут конфигурацию песочницы из `firecracker.Defaults` (тиры ресурсов `small`/`standard`/`large` задаёт каркас, сюжет выбирает `Scenario.Tier`, см. [ADR 0014](adr/0014-resource-profiles.md)). `lab-setup` не даёт сюжету подменить общее действие.

Сюжеты сейчас: `pool-exhausted`, `slow-orders`, `keeps-restarting`, `failing-orders`, `late-emails`, `heavy-reports`, `periodic-spikes`, `slow-stock`, `wont-recover`, `dependency-down`, `double-charge`, `everything-freezes`, `shared-rate-limit`, `lost-messages`, `pgbouncer-errors`, `five-second-delay`, `double-run`. У `keeps-restarting` есть второй процесс — заглушка чужого сервиса рекомендаций в `recs/`, бинарник `/opt/ml/recs` вне `/srv/app`, его запускает `boot` сюжета. У `late-emails` так же устроен почтовый шлюз в `mail/`: бинарник `/opt/mail/mail` на `127.0.0.1:9025` с журналом отправок; по нему судит проверка (`mail-stats`) и считается отставание (`mail-lag`). У `heavy-reports` есть внутреннее ядро `/opt/erp/erp` на `127.0.0.1:9090`. У `periodic-spikes` работают Redis (`127.0.0.1:6379`) и сервис прайсинга `/opt/pricing/pricing` на `127.0.0.1:9090` (без PostgreSQL). У `slow-stock` работает внешний экспортёр аналитики `/opt/bi/exporter` под ролью `bi_reader` (и его копия `/usr/local/bin/bi-probe` для проверки). У `wont-recover` работает внешний сервис доставки `/opt/delivery/delivery` на `127.0.0.1:9090` (без PostgreSQL). У `dependency-down` работает сервис бонусов `/opt/loyalty/loyalty` на `127.0.0.1:9090` (без PostgreSQL). У `double-charge` работает legacy платёжный шлюз `/opt/psp/psp` на `127.0.0.1:9090` с журналом списаний `/var/log/psp/charges.log`. У `everything-freezes` работает Redis (`127.0.0.1:6379`) с предзагруженным `dump.rdb` на 800 020 ключей (без PostgreSQL и внешних сервисов). У `shared-rate-limit` вход на `127.0.0.1:8080` обслуживает Nginx с конфигом в `/srv/app/site.conf` (без Go-исходников в редакторе, [ADR 0018](adr/0018-config-scenarios-and-reverse-proxy.md)), а бэкенд `shop` работает за ним на `127.0.0.1:8081` (`PROBE_ADDR=127.0.0.1:8081`). У `lost-messages` ([ADR 0019](adr/0019-message-broker-scenarios.md)) работают брокер NATS JetStream (`127.0.0.1:4222`, HTTP-мониторинг `:8222`), внешний продюсер `/opt/orders/orders` на `127.0.0.1:8080`, учебный воркер `fulfillment` в `/srv/app` (`PROBE_ADDR=127.0.0.1:8081`) и внешний идемпотентный склад `/opt/warehouse/warehouse` на `127.0.0.1:9090` (без PostgreSQL). У `pgbouncer-errors` (конфигурационный сюжет по [ADR 0018](adr/0018-config-scenarios-and-reverse-proxy.md) с `/srv/app/pgbouncer.ini`) работают PostgreSQL 17 (`127.0.0.1:5432`, `max_connections = 30`), пулер PgBouncer 1.24 (`127.0.0.1:6432`, `pool_mode = transaction`, `max_prepared_statements = 0`), бинарник `shop` на `127.0.0.1:8080` и внешний флот `/opt/fleet/fleet` (40 idle-соединений + `/usr/local/bin/pool-probe` на 35 параллельных клиентов для проверок). У `five-second-delay` (первый сюжет раздела «Операционная система», [ADR 0020](adr/0020-os-scenarios-and-system-configs.md), обратный симлинк `/srv/app/resolv.conf -> /etc/resolv.conf` в `boot`) на `TierSmall` без БД работают скомпилированный бинарник `shop` (`CGO_ENABLED=0`, `:8080`), локальный DNS `/opt/dns/dns` на `127.0.0.53:53`, старый DNS `10.10.0.53:53` за `veth`-парой в скрытом `netns` (режим `drop` через `Scenario.Fault`, зонд `/usr/local/bin/dns-probe`) и ротируемый сервис цен `/opt/pricing/pricing` (`127.0.0.11:9090` → динамический IP из `127.0.0.20..99`). У `double-run` (первый сюжет раздела «Выкатка и конфигурация» и первый мульти-репличный Go-сюжет, [ADR 0021](adr/0021-multi-replica-scenarios.md)) на `TierStandard` работают PostgreSQL 17 (`0.0.0.0:5432`), внешний банковский шлюз `/opt/bank/bank` (`0.0.0.0:9090`, админ-сокет `/run/bank/admin.sock`) и сервис `billing` в 1–3 репликах (`billing-1` под `lab-service-start`, `billing-2`/`billing-3` через `/usr/local/bin/lab-replica` в изолированных `netns` с `veth` `10.20.2.2`/`10.20.3.2`, `unshare --mount --ipc`, `tmpfs` и `nobody`, запуск `billing-2` на 25-й с через `Scenario.Fault`). `Scenario.Rise` поднимает нагрузку по расписанию, см. [ADR 0006](adr/0006-traffic-reveals-the-fault.md). `Scenario.Fault` вызывает действие сбоя по расписанию во время нагрузки и отменяется на время проверки, см. [ADR 0015](adr/0015-scheduled-fault.md). `LoadProfile.Burst` добавляет поверх фона залпы одновременных запросов (с необязательным `SameRequest` для копий одного запроса), пределы размера и частоты у каркаса, см. [ADR 0010](adr/0010-load-bursts.md) и [ADR 0017](adr/0017-request-headers.md); пользуются `failing-orders`, `double-charge` и `everything-freezes`. `Scenario.Metric` даёт алерт и третий график по прикладной метрике, которой не видно в HTTP (отставание фоновой работы, повторные списания): каркас раз в 2 с вызывает действие сюжета, оно печатает число в пределах `MetricKind.Max()`, порог — `Alert.MaxMetric`, см. [ADR 0016](adr/0016-alert-metric.md) (обобщает [ADR 0013](adr/0013-lag-metric.md)). Заголовки запросов и монотонный `{seq}` — см. [ADR 0017](adr/0017-request-headers.md).

## Основные сущности

| Сущность | Где | Роль |
|---|---|---|
| Scenario | `platform/scenario` | Контракт: нагрузка, алерт, проверки, тексты, для тестов — починки и эталонный путь |
| Env | `platform/scenario` | Всё, что разрешено проверке: запрос, нагрузка, именованное действие |
| Manager, Lab | `platform/internal/lab` | Лимиты мест и времени, состояния стенда, алерт, лента событий |
| Sandbox, SandboxProvider | `platform/internal/ports` | Узкие интерфейсы песочницы; единственный путь внутрь — `Dial` |
| Provider | `platform/internal/sandbox/firecracker` | Запуск виртуалок, лимиты, одноразовые диски |
| Load | `platform/internal/load` | Нагрузка снаружи песочницы, план по сиду, посекундные метрики |
| Verifier | `platform/internal/verifier` | Идёт по проверкам до первого провала |
| Gateway | `platform/internal/gateway` | Единственный путь из браузера: API, терминал, статика, защита Host и Origin |
| labagent | `platform/cmd/labagent` | Агент в госте. Не доверенный: пользователь там root |

## Поток данных

```text
Браузер ─ HTTP/WS ─> Gateway ─> Lab ─> Sandbox.Dial ─ vsock ─> labagent ─┬─ 1024 управление
                                 │                                       ├─ 1025 ретранслятор к сервису
                                 └─ Load, Verifier (снаружи)             └─ 1026 терминал
```

Графики и алерт строятся из того, что нагрузка измерила снаружи; исключение — прикладная метрика `Scenario.Metric`, её печатает действие в госте, и она годится только для алерта и графика. Из песочницы в браузер попадают только текст терминала и файлы в редакторе, оба показываются как текст. Проверка — обратная связь, а не доказательство, см. [ADR 0004](adr/0004-verification-is-feedback.md).

## Запуск стенда

Firecracker → `/sbin/lab-init` (overlay на диск стенда) → `labagent` → `/etc/lab/boot` сюжета (`lab-pg-start`, `lab-service-start`) → нагрузка, с `Rise` сперва тихая часть → наблюдение за алертом. Агент завершился — виртуалка выключается, стенд заканчивается.

## Composition root

`platform/cmd/server/main.go`: конфиг → провайдер песочниц → `scenarios.All()` → менеджер стендов → шлюз. Других мест сборки зависимостей нет.

## Граф зависимостей

`cmd/server → gateway → lab → (verifier, load, agentclient) → (ports, agentproto, scenario)`; `cmd/server → sandbox/firecracker → ports`; `cmd/server → scenarios → scenarios/* → scenario`.

`ports`, `agentproto`, `scenario` — leaf-пакеты, циклов нет. Отдельного пакета `api` нет: HTTP живёт в шлюзе, разделять пока нечего. Управляющая база не нужна: стенды одноразовые и живут в памяти сервера.
