# 0017. HTTP-заголовки запросов и монотонный `{seq}` в нагрузке и проверках

**Контекст.** `scenario.Request` и `scenario.Env.Do` не поддерживали пользовательские HTTP-заголовки, а `load.Plan` подставлял только случайный `{id}` из конечного среза `IDs`. Для сюжета №34 (`double-charge`, ключи идемпотентности) и класса сюжетов с заголовками (№46 `X-Forwarded-For`, №37 `Cookie`, №59 дедлайн) нужны:
- передача HTTP-заголовков (`Idempotency-Key`) в фоновой нагрузке и в проверках;
- гарантированно уникальные ключи в потоке обычных платежей (без случайных коллизий парадокса дней рождения в тихой фазе и без пересечения между фазами и повторными проверками).

**Рассмотрены (для `Env`):**
- **Боковой интерфейс `HeaderDoer` с рантайм-приведением:** не трогает тестовые моки в старых сюжетах, но переносит ошибку неполной реализации из compile-time в runtime и ломает единство интерфейса `Env`.
- **Вариадик `Do(..., headers ...Header)` в `scenario.Env`:** сохраняет 3 метода в `Env` и compile-time контроль, не требует правок ни в одном `checks.go`, требует однострочной правки сигнатуры в 11 моках `scenario_test.go`.

**Решение.**
- В `platform/scenario`: `type Header struct { Name, Value string }`, функция `ValidateHeader(name, value string) error` (имя `^[A-Za-z0-9-]+$`, запрет `\r\n` в значении и служебных `Host`/`Content-Length`/`Transfer-Encoding`), поле `Request.Headers map[string]string` и расширение `Env.Do(ctx, method, path, body string, headers ...Header)`.
- В `platform/internal/load`: `Plan` получает `NewPlanRun(seed, run uint64, p LoadProfile)` с раздельными счётчиками `seq` (фон: `run*100_000_000 + seq`) и `burstSeq` (залп: `run*100_000_000 + 50_000_000 + burstSeq`). `pick` копирует `r.Headers` без мутации профиля и подставляет `{id}` (если заданы `IDs`) и `{seq}` (всегда, одним значением во всех полях запроса) в `Path`, `Body` и значения `Headers`. `rng` и `burstRng` по-прежнему зависят только от `seed`, поэтому все существующие сюжеты побитово не меняются.
- В `platform/internal/lab`: `Lab.runs atomic.Uint64` выдаёт уникальный номер прогона каждому `load.Run` (`calm`, `Rise`, каждый `env.RunLoad`, возобновление фона после `Verify`). `env.Do` валидирует заголовки через `scenario.ValidateHeader` до `RoundTrip`, чтобы ошибка заголовка не маскировалась под `errNoAnswer`.
- `TestContract` проверяет все `Request.Headers` через `scenario.ValidateHeader`.

**Последствия.** Сюжеты с заголовками и уникальными ключами (№34, №46, №37) полностью помещаются в свою папку. Формат `{seq}` — положительное целое в диапазоне `int64` и `Number.MAX_SAFE_INTEGER`, годное и для строк заголовков, и для числовых полей JSON.
