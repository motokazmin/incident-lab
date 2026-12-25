## Сервис жив или падает?

Проверь состояние процесса `shop`:

```sh
svc status
```

Если `shop` запущен и перезапусков `0`, процесс не падает и не уходит в цикл рестартов.

## Что в логах магазина?

Посмотри последние ошибки в `/var/log/shop.log`:

```sh
grep -m5 'status=502' /var/log/shop.log
```

И карточки товаров (`GET /products/...`), и создание заказов (`POST /orders`) отдают `502` примерно через `600ms`.

## Что не успевает за 600 мс?

Посмотри строки с причиной ошибки рядом в логе:

```sh
grep -m5 'loyalty request:' /var/log/shop.log
```

Запросы к `http://127.0.0.1:9090/bonus` обрываются с `context deadline exceeded` (или `Client.Timeout exceeded`).

## Что показывает статистика loyalty?

Проверь текущие счётчики внешнего сервиса лояльности:

```sh
curl -s http://127.0.0.1:9090/internal/stats
```

Счётчик `canceled` растёт с каждым запросом, а в поле `mode` указан режим `hang`: `loyalty` зависает, и `shop` каждые 600 мс рвёт соединение.

## Что в логах loyalty?

Посмотри последние строки лога внешнего сервиса:

```sh
tail -n 5 /var/log/loyalty.log
```

Лог подтверждает, что `loyalty` перешёл в режим `hang`. Это сервис соседней команды, починить его из `/srv/app` нельзя.

## Что происходит в коде магазина?

Открой `/srv/app/handlers.go` и `/srv/app/loyalty.go`. В `loyalty.go` у HTTP-клиента стоит `Timeout: 600 * time.Millisecond`. В `handlers.go` оба эндпоинта (`getProduct` и `createOrder`) при ошибке `EstimateBonus` возвращают `502 Bad Gateway` и обрывают запрос.

## Почему одной деградации мало

Если убрать возврат `502` и подставлять `bonus = 0`, ошибки исчезнут, но **каждый запрос всё равно будет ждать `600ms` таймаута** и продолжать бить в лежащий `loyalty`. Задержка `p95` (95-й перцентиль времени ответа) останется `600ms`, а зависимость не сможет разгрузиться.

Укорачивать таймаут клиента до 50–60 мс тоже нельзя: у здорового `loyalty` 5% ответов занимают `90ms`, и в штатном режиме часть бонусов начнёт пропадать.

## Как починить

Нужны две вещи вместе:

1. **Плавная деградация (graceful degradation)** в `handlers.go`: при ошибке `EstimateBonus` не возвращать `502`, а отдавать товар или создавать заказ с `bonus_points: 0` (или последним известным значением).
2. **Размыкатель цепи (circuit breaker)** в `loyalty.go`:
   - `Closed` (замкнут) — обычный режим, все запросы идут в `loyalty`;
   - после серии ошибок (сетевой сбой, таймаут или HTTP `5xx`, например 5 подряд) переход в `Open` (разомкнут) на 3–10 секунд: новые запросы сразу возвращают ошибку без сетевого вызова;
   - по истечении паузы переход в `Half-Open` (полуоткрыт): пропускается **один** пробный запрос (или ограниченное число проб, с защитой от параллельной толпы). Успех — возврат в `Closed`, ошибка — снова `Open`.

## Готовая правка

В `/srv/app/handlers.go` в `getProduct` и `createOrder` вместо `writeError(..., http.StatusBadGateway, ...)` оставь `bonus = 0` и продолжи обработку:

```go
	bonus, err := s.loyalty.EstimateBonus(r.Context(), p.ID, p.Price)
	if err != nil {
		log.Printf("GET /products/%d: %v (degraded)", p.ID, err)
		bonus = 0
	}
```

Аналогично в `createOrder`:

```go
	bonus, err := s.loyalty.EstimateBonus(r.Context(), p.ID, total)
	if err != nil {
		log.Printf("POST /orders product=%d: %v (degraded)", p.ID, err)
		bonus = 0
	}
```

В `/srv/app/loyalty.go` подключи готовый пакет `"resilience/breaker"` из `vendor` (или напиши свой размыкатель):

```go
type loyaltyClient struct {
	client *http.Client
	cb     *breaker.Breaker
}
// В newLoyaltyClient(): cb: breaker.New(5, 5*time.Second)

// В EstimateBonus до http.NewRequestWithContext:
if !c.cb.Allow() {
	return 0, breaker.ErrOpen
}
// При ошибке клиента, resp.StatusCode >= 500 или ошибке декодирования JSON вызови c.cb.Failure();
// при ответе < 500 (включая 200 OK) — c.cb.Success().
```

Сохрани оба файла и выполни `svc deploy`.
