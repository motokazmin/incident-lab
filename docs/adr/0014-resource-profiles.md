# 0014. Профили ресурсов песочницы в каркасе

**Статус:** принято.

**Контекст.** Все песочницы получали одинаковые ресурсы из `firecracker.Defaults`: 2 vCPU, 1024 МиБ RAM и 1024 МиБ диска стенда (`/dev/vdb`). Единый размер мешает в обе стороны: лёгкие сюжеты держат лишний потолок памяти на сервере без swap и лишнее ядро, а тяжёлым классам из каталога (`docs/scenarios.md`) не хватает 1 ГБ — Kafka (`docs/scenarios.md:115`), Redis с `bgsave`/`fork` на большой памяти (№42), репликация PostgreSQL (№32, 33), большие БД и временные файлы (№6, 55). При этом существующие сюжеты чувствительны к ресурсам: `slow-orders` требует >550 МиБ диска под overlay-копирование и индексы и откалиброван на 2 vCPU; `keeps-restarting` держит `MEMORY_MAX=256M`, копию бинарника в `tmpfs`, второй сервис и `go build`; `failing-orders` откалиброван на 2 vCPU по порогу дедлоков и бюджету проверки 2 мин.

Рассмотрены:
- **Числовые поля `VCPUs`/`MemMiB`/`LabDiskMiB` в `Scenario` с обрезкой в `firecracker`:** раскрывает устройство ВМ контракту `Scenario`, мешает будущим прогретым пулам и даёт риск тихого несоответствия — `scenarios_test.go` не видит `platform/internal/`, поэтому тихий clamp вниз незаметно ломал бы тяжёлый сюжет в рантайме.
- **Чтение ресурсов из `image/service.env`:** переносит управление ресурсами хоста в файлы гостевого образа.
- **Диск 256 МиБ для лёгкого профиля:** отвергнут ревью `sandbox-reviewer` — при размере меньше 512 МиБ `mkfs.ext4` включает профиль `small` (блоки 1 КиБ, 4× таблица inode, ~215 МиБ полезного места, 4× нагрузка на IOPS).

**Решение.** Ввести в каркас три именованных тира; конкретные размеры и жёсткие рамки принадлежат только провайдеру песочниц:
- `platform/scenario`: тип `Tier` (`TierSmall = "small"`, `TierStandard = "standard"`, `TierLarge = "large"`) и поле `Scenario.Tier`. Пустое значение означает `TierStandard`.
- `platform/internal/ports`: `SandboxProvider.Create(ctx, image, tier string)`. `Lab.boot` передаёт `string(l.sc.Tier)`.
- `platform/internal/sandbox/firecracker`: `Profile{VCPUs, MemMiB, LabDiskMiB}` и таблица `Config.Tiers` в `Defaults`:
  - `small`: 1 vCPU, 512 МиБ RAM, 512 МиБ диск;
  - `standard`: 2 vCPU, 1024 МиБ RAM, 1024 МиБ диск;
  - `large`: 2 vCPU, 2048 МиБ RAM, 2048 МиБ диск.
- `firecracker.New` проверяет наличие `standard`, ненулевые IO-лимиты, валидность `vcpu_count` (`1` или чётное `2..4`) и жёсткие рамки каркаса (`MemMiB` 256..4096, `LabDiskMiB` 512..4096). `Create` отклоняет неизвестный тир ошибкой до создания диска. `makeDisk` передаёт `-b 4096` в `mkfs.ext4`.
- `platform/guest/lab-init`: монтирует `/run` и `/dev/shm` с явным `-o size=15%` вместо дефолтных 50% RAM, чтобы заполнение `tmpfs` в маленькой ВМ не уводило гостя в `Kernel panic: Out of memory and no killable processes` (так как `labagent` и супервизор защищены `oom_score_adj = -1000`).
- Перевод сюжета на `TierSmall` допускается только после полного прогона его случаев в CI (включая `svc deploy` и самые тяжёлые ложные починки). Сюжеты с `MEMORY_MAX` в `service.env` не могут использовать `TierSmall` — держит `TestContract`. Сюжеты, чьи проверки разыгрывают конкурентную гонку TOCTOU (например, `pool-exhausted` — `checkLastUnit` против «предпроверки»), требуют ≥ 2 vCPU (`TierStandard`), иначе на `1 vCPU` (`GOMAXPROCS=1`) быстрый хост может сериализовать запросы и пропустить ложную починку.
- Инвариант держат: `TestContract` в `scenarios/scenarios_test.go`, `firecracker_test.go` (профили, потолки, `vmConfig` без сети и MMDS), `tiers_test.go` (все `scenarios.All()` есть в `firecracker.Defaults`) и e2e-тест `TestSandboxResources` (внутри гостя сверяет `nproc`, `MemTotal`, `/sys/block/vdb/size` и лимит `tmpfs`).

**Последствия.**
- Сюжет остаётся папкой (`ADR 0005`) и не знает чисел железа; прогретый пул ВМ в Поставке 3 работает с тремя фиксированными размерами.
- На локальной машине (`MaxLabs = 2`, e2e `-parallel 1`) экономия умеренная; основной выигрыш — плотность лёгких стендов на сервере без swap и безопасный задел под `large`-сюжеты.
- **Обязательно до Поставки 3 (многопользовательский сервер и закрытый тест):** заменить скалярный `MaxLabs` в `lab.Manager` на многомерный ресурсный бюджет (`ActiveLabs`, `VCPUs`, `MemMiB`, `DiskMiB`) + квоту на долю `large`-стендов, привязать `DiskBytesPerSec`/`DiskOpsPerSec` к профилю и закрыть host cgroups/jailer по [ADR 0003](0003-firecracker-local-without-jailer.md).
- Изменение `platform/guest/lab-init` затрагивает базовый образ: для `e2e.sh` пересобираются образы, а при правке каркаса CI гоняет контракт и smoke всех сюжетов (`ADR 0011`).
