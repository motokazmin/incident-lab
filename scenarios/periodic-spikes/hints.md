## Сервис падает или отвечает ошибками?

Проверь, жив ли процесс и не перезапускается ли он:

```sh
svc status
```

Если перезапусков `0` и процесс работает — проблема не в падении процесса. Посмотри ошибки в журнале витрины:

```sh
grep -m5 'status=503 dur=' /var/log/shop.log
```

Обрати внимание на путь запросов (`/categories/1`) и короткое время ответа `dur=...` — сервис не висит на таймауте, а быстро получает `503`. Периодичность всплесков хорошо видна в живом `svc logs`.

## Кто возвращает 503?

Витрина `shop` ходит за актуальными ценами во внутренний сервис прайсинга на `:9090`. Загляни в его журнал:

```sh
tail -n 10 /var/log/pricing.log
```

И посмотри текущую статистику прайсинга:

```sh
curl -s http://127.0.0.1:9090/internal/stats
```

Сравни `overloads` и `calls` по категориям: какая категория и почему пробивает предел прайсинга?

## Почему пики повторяются каждые ~10 секунд?

Витрина кеширует ответы категорий в Redis. Посмотри сводку по ключам и среднему времени жизни:

```sh
redis-cli INFO keyspace
```

И проверь обратный отсчёт горячего ключа несколько раз подряд:

```sh
redis-cli TTL cat:1
```

Понаблюдай, что происходит в `svc logs` ровно в тот момент, когда `TTL` доходит до `0` (а после удаления ключа `TTL` возвращает `-2`).

## Что происходит в коде при промахе кеша?

Открой `handlers.go` и посмотри функцию `loadCategory`. Когда `s.rdb.Get` возвращает `redis.Nil`, каждый входящий запрос самостоятельно идёт в `s.fetchCategory(ctx, id)`.

На распродаже на `/categories/1` идёт около 90 запросов в секунду. Пока первые запросы считают категорию в прайсинге, ключ в Redis пуст, и десятки новых запросов тоже промахиваются и бьют в прайсинг одновременно. Это **кеш-стампид** (cache stampede / thundering herd).

## Почему нельзя просто увеличить TTL или ограничить пул?

- Увеличение `cacheTTL` до минуты или часа нарушит требование бизнеса: обновления цен перестанут попадать на витрину за 15 секунд.
- Ограничение `MaxConnsPerHost` или семафор без дедупликации уберут `503`, но всё равно отправят в прайсинг десятки одинаковых запросов на одно истечение ключа.
- Добавление случайного разброса (jitter) к TTL разводит разные ключи, но один горячий ключ `cat:1` всё равно истекает в конкретную секунду под шквалом запросов.

Нужно, чтобы при промахе по одному ключу в прайсинг уходил **один** запрос, а остальные ждали его результат (или обновлять ключ заранее в фоне до истечения TTL).

## Готовая правка

Схлопни одновременные промахи по одному ключу с помощью самописного `singleflight` (коалесинга) на стандартной библиотеке, мьютекса на ключ с повторным чтением Redis, `SET NX` в Redis или `stale-while-revalidate`.

Пример самописного коалесинга.

В `main.go` добавь `"sync"` в импорты, опиши `flight` и обнови `server`:

```go
type flight struct {
	done   chan struct{}
	data   []byte
	status int
	err    error
}

type server struct {
	rdb     *redis.Client
	client  *http.Client
	mu      sync.Mutex
	flights map[string]*flight
}
```

И инициализируй карту при создании `server`:

```go
	s := &server{
		rdb:     rdb,
		client:  &http.Client{Transport: tr},
		flights: map[string]*flight{},
	}
```

В `handlers.go` замени `loadCategory`:

```go
func (s *server) loadCategory(ctx context.Context, id int) ([]byte, int, error) {
	key := fmt.Sprintf("cat:%d", id)
	data, err := s.rdb.Get(ctx, key).Bytes()
	if err == nil {
		return data, http.StatusOK, nil
	}
	if !errors.Is(err, redis.Nil) {
		log.Printf("redis GET %s: %v", key, err)
	}

	s.mu.Lock()
	if f, ok := s.flights[key]; ok {
		s.mu.Unlock()
		select {
		case <-f.done:
			return f.data, f.status, f.err
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
	f := &flight{done: make(chan struct{})}
	s.flights[key] = f
	s.mu.Unlock()

	// Независимый контекст, чтобы отмена первого клиента не уронила остальных ожидающих.
	bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 1200*time.Millisecond)
	defer cancel()

	f.data, f.status, f.err = s.fetchCategory(bgCtx, id)
	if f.err == nil && f.status == http.StatusOK {
		if err := s.rdb.Set(bgCtx, key, f.data, cacheTTL).Err(); err != nil {
			log.Printf("redis SET %s: %v", key, err)
		}
	}

	s.mu.Lock()
	delete(s.flights, key)
	s.mu.Unlock()
	close(f.done)

	return f.data, f.status, f.err
}
```

Сохрани оба файла и выполни `svc deploy` в терминале.
