package periodicspikes

import "incident-lab/platform/scenario"

const (
	serverStruct = "type server struct {\n\trdb    *redis.Client\n\tclient *http.Client\n}"
	serverInit   = "\ts := &server{\n\t\trdb:    rdb,\n\t\tclient: &http.Client{Transport: tr},\n\t}"
	loadBody     = `func (s *server) loadCategory(ctx context.Context, id int) ([]byte, int, error) {
	key := fmt.Sprintf("cat:%d", id)
	data, err := s.rdb.Get(ctx, key).Bytes()
	if err == nil {
		return data, http.StatusOK, nil
	}
	if !errors.Is(err, redis.Nil) {
		log.Printf("redis GET %s: %v", key, err)
	}

	data, status, err := s.fetchCategory(ctx, id)
	if err != nil || status != http.StatusOK {
		return nil, status, err
	}
	if err := s.rdb.Set(ctx, key, data, cacheTTL).Err(); err != nil {
		log.Printf("redis SET %s: %v", key, err)
	}
	return data, http.StatusOK, nil
}`
	mainImp     = "import (\n\t\"encoding/json\"\n"
	handlersImp = "import (\n\t\"context\"\n"
)

func coalesceEdits(ttl string) []scenario.Edit {
	edits := []scenario.Edit{
		{File: "main.go", From: mainImp, To: mainImp + "\t\"sync\"\n"},
		{File: "main.go", From: serverStruct, To: `type flight struct {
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
}`},
		{File: "main.go", From: serverInit, To: "\ts := &server{\n\t\trdb:     rdb,\n\t\tclient:  &http.Client{Transport: tr},\n\t\tflights: map[string]*flight{},\n\t}"},
		{File: "handlers.go", From: loadBody, To: `func (s *server) loadCategory(ctx context.Context, id int) ([]byte, int, error) {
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
}`},
	}
	if ttl != "" {
		edits = append(edits, scenario.Edit{File: "handlers.go", From: "const cacheTTL = 10 * time.Second", To: "const cacheTTL = " + ttl})
	}
	return edits
}

var repairs = []scenario.Repair{
	// === Ложные починки ===
	{Name: "рестарт", Shell: "svc restart", FailAt: "Истечение кеша", Hint: "503 overloaded"},
	{Name: "сброс Redis (FLUSHDB)", Shell: "redis-cli FLUSHDB", FailAt: "Истечение кеша", Hint: "503 overloaded"},
	{Name: "увеличен TTL до 60 с", Shell: "svc deploy", FailAt: "Обновления цен", Hint: "17 секунд",
		Edits: []scenario.Edit{{File: "handlers.go", From: "const cacheTTL = 10 * time.Second", To: "const cacheTTL = 60 * time.Second"}}},
	{Name: "увеличен TTL до 5 минут", Shell: "svc deploy", FailAt: "Обновления цен", Hint: "17 секунд",
		Edits: []scenario.Edit{{File: "handlers.go", From: "const cacheTTL = 10 * time.Second", To: "const cacheTTL = 5 * time.Minute"}}},
	// Jitter в TTL разводит разные ключи, но не спасает один горячий ключ при его истечении.
	{Name: "TTL jitter без дедупликации", Shell: "svc deploy", FailAt: "Истечение кеша", Hint: "503 overloaded",
		Edits: []scenario.Edit{
			{File: "handlers.go", From: handlersImp, To: handlersImp + "\t\"math/rand/v2\"\n"},
			{File: "handlers.go",
				From: "s.rdb.Set(ctx, key, data, cacheTTL)",
				To:   "s.rdb.Set(ctx, key, data, cacheTTL+time.Duration(rand.IntN(4000))*time.Millisecond)"},
		}},
	// Лимит пула к pricing убирает 503, но не схлопывает промахи: очередь уходит в pricing пачками по 4.
	{Name: "лимит пула MaxConnsPerHost: 4", Shell: "svc deploy", FailAt: "Истечение кеша", Hint: "одинаковых запросов",
		Edits: []scenario.Edit{{File: "main.go", From: "MaxConnsPerHost:     32,", To: "MaxConnsPerHost:     4,"}}},
	// Семафор на 4 слота перед pricing ведёт себя так же: 0 перегрузок, но серия лишних вызовов.
	{Name: "семафор на 4 слота перед pricing", Shell: "svc deploy", FailAt: "Истечение кеша", Hint: "одинаковых запросов",
		Edits: []scenario.Edit{
			{File: "main.go", From: serverStruct, To: "type server struct {\n\trdb    *redis.Client\n\tclient *http.Client\n\tsem    chan struct{}\n}"},
			{File: "main.go", From: serverInit, To: "\ts := &server{\n\t\trdb:    rdb,\n\t\tclient: &http.Client{Transport: tr},\n\t\tsem:    make(chan struct{}, 4),\n\t}"},
			{File: "handlers.go", From: "data, status, err := s.fetchCategory(ctx, id)",
				To: "select {\n\tcase s.sem <- struct{}{}:\n\t\tdefer func() { <-s.sem }()\n\tcase <-ctx.Done():\n\t\treturn nil, 0, ctx.Err()\n\t}\n\tdata, status, err := s.fetchCategory(ctx, id)"},
		}},
	// Мьютекс на ключ без повторного чтения из Redis выстраивает промахи в последовательную очередь.
	{Name: "мьютекс на ключ без перечитывания Redis", Shell: "svc deploy", FailAt: "Истечение кеша", Hint: "одинаковых запросов",
		Edits: []scenario.Edit{
			{File: "main.go", From: mainImp, To: mainImp + "\t\"sync\"\n"},
			{File: "main.go", From: serverStruct, To: "type server struct {\n\trdb    *redis.Client\n\tclient *http.Client\n\tkeyMu  [21]sync.Mutex\n}"},
			{File: "handlers.go", From: "data, status, err := s.fetchCategory(ctx, id)",
				To: "s.keyMu[id].Lock()\n\tdefer s.keyMu[id].Unlock()\n\tdata, status, err := s.fetchCategory(ctx, id)"},
		}},
	{Name: "снят TimeoutHandler", Shell: "svc deploy", FailAt: "Истечение кеша", Hint: "503 overloaded",
		Edits: []scenario.Edit{{File: "main.go",
			From: `mux.Handle("/", http.TimeoutHandler(apiMux, 1400*time.Millisecond, "timeout\n"))`,
			To:   `mux.Handle("/", apiMux)`}}},
	// Повторы при 503 без дедупликации только усиливают шквал на pricing.
	{Name: "повтор при 503 без дедупликации", Shell: "svc deploy", FailAt: "Истечение кеша", Hint: "503 overloaded",
		Edits: []scenario.Edit{{File: "handlers.go",
			From: "data, status, err := s.fetchCategory(ctx, id)",
			To: `var data2 []byte
	var status int
	for range 3 {
		data2, status, err = s.fetchCategory(ctx, id)
		if err == nil && status == http.StatusOK {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	data = data2`}}},
	// Отключение кеша: каждый запрос бьёт в pricing.
	{Name: "кеш отключён", Shell: "svc deploy", FailAt: "Истечение кеша", Hint: "503 overloaded",
		Edits: []scenario.Edit{
			{File: "handlers.go", From: "\t\"errors\"\n", To: ""},
			{File: "handlers.go", From: "\n\t\"github.com/redis/go-redis/v9\"\n", To: ""},
			{File: "handlers.go", From: loadBody,
				To: `func (s *server) loadCategory(ctx context.Context, id int) ([]byte, int, error) {
	return s.fetchCategory(ctx, id)
}`},
		}},
	// Короткий TTL с коалесингом: перегрузок нет, но прайсинг дёргается каждую секунду.
	{Name: "коалесинг с TTL 1 с", Shell: "svc deploy", FailAt: "Истечение кеша", Hint: "одинаковых запросов",
		Edits: coalesceEdits("1 * time.Second")},
	// Фоллбек на старую копию при 503: клиент видит 200 OK, но стампид в pricing продолжается.
	{Name: "фоллбек на старое значение при 503", Shell: "svc deploy", FailAt: "Истечение кеша", Hint: "503 overloaded",
		Edits: []scenario.Edit{
			{File: "main.go", From: mainImp, To: mainImp + "\t\"sync\"\n"},
			{File: "main.go", From: serverStruct, To: "type server struct {\n\trdb     *redis.Client\n\tclient  *http.Client\n\tstaleMu sync.RWMutex\n\tstale   map[int][]byte\n}"},
			{File: "main.go", From: serverInit, To: "\ts := &server{\n\t\trdb:    rdb,\n\t\tclient: &http.Client{Transport: tr},\n\t\tstale:  map[int][]byte{},\n\t}"},
			{File: "handlers.go", From: loadBody, To: `func (s *server) loadCategory(ctx context.Context, id int) ([]byte, int, error) {
	key := fmt.Sprintf("cat:%d", id)
	data, err := s.rdb.Get(ctx, key).Bytes()
	if err == nil {
		return data, http.StatusOK, nil
	}
	if !errors.Is(err, redis.Nil) {
		log.Printf("redis GET %s: %v", key, err)
	}
	data, status, err := s.fetchCategory(ctx, id)
	if err != nil || status != http.StatusOK {
		s.staleMu.RLock()
		old, ok := s.stale[id]
		s.staleMu.RUnlock()
		if ok {
			return old, http.StatusOK, nil
		}
		return nil, status, err
	}
	s.staleMu.Lock()
	s.stale[id] = data
	s.staleMu.Unlock()
	_ = s.rdb.Set(ctx, key, data, cacheTTL).Err()
	return data, http.StatusOK, nil
}`},
		}},
	// Починка только для горячей категории 1 из фона.
	{Name: "дедупликация только для cat:1", Shell: "svc deploy", FailAt: "Истечение кеша", Hint: "503 overloaded",
		Edits: []scenario.Edit{
			{File: "main.go", From: mainImp, To: mainImp + "\t\"sync\"\n"},
			{File: "main.go", From: serverStruct, To: "type server struct {\n\trdb    *redis.Client\n\tclient *http.Client\n\tcat1Mu sync.Mutex\n}"},
			{File: "handlers.go", From: loadBody, To: `func (s *server) loadCategory(ctx context.Context, id int) ([]byte, int, error) {
	key := fmt.Sprintf("cat:%d", id)
	if data, err := s.rdb.Get(ctx, key).Bytes(); err == nil {
		return data, http.StatusOK, nil
	} else if !errors.Is(err, redis.Nil) {
		log.Printf("redis GET %s: %v", key, err)
	}
	if id == 1 {
		s.cat1Mu.Lock()
		defer s.cat1Mu.Unlock()
		if data, err := s.rdb.Get(ctx, key).Bytes(); err == nil {
			return data, http.StatusOK, nil
		}
	}
	data, status, err := s.fetchCategory(ctx, id)
	if err != nil || status != http.StatusOK {
		return nil, status, err
	}
	_ = s.rdb.Set(ctx, key, data, cacheTTL).Err()
	return data, http.StatusOK, nil
}`},
		}},
	// Статичная заглушка ответа категории.
	{Name: "заглушка ответа категории", Shell: "svc deploy", FailAt: "Обновления цен", Hint: "17 секунд",
		Edits: []scenario.Edit{
			{File: "handlers.go", From: "\t\"errors\"\n", To: ""},
			{File: "handlers.go", From: "\n\t\"github.com/redis/go-redis/v9\"\n", To: ""},
			{File: "handlers.go", From: loadBody,
				To: `func (s *server) loadCategory(_ context.Context, id int) ([]byte, int, error) {
	body := fmt.Sprintf("{\"id\":%d,\"name\":\"Категория %d\",\"version\":1,\"items\":[{\"id\":1,\"name\":\"Товар\",\"price\":1000}]}", id, id)
	return []byte(body), http.StatusOK, nil
}`},
		}},

	// === Верные починки ===
	// Первый Pass-случай — эталонный, его применяет e2e в «эталонный путь».
	{Name: "singleflight из vendor (golang.org/x/sync/singleflight)", Pass: true, Shell: "svc deploy",
		Edits: []scenario.Edit{
			{File: "main.go", From: "\t\"github.com/redis/go-redis/v9\"\n", To: "\t\"github.com/redis/go-redis/v9\"\n\t\"golang.org/x/sync/singleflight\"\n"},
			{File: "main.go", From: serverStruct, To: "type server struct {\n\trdb    *redis.Client\n\tclient *http.Client\n\tsf     singleflight.Group\n}"},
			{File: "handlers.go", From: `	data, status, err := s.fetchCategory(ctx, id)
	if err != nil || status != http.StatusOK {
		return nil, status, err
	}
	if err := s.rdb.Set(ctx, key, data, cacheTTL).Err(); err != nil {
		log.Printf("redis SET %s: %v", key, err)
	}
	return data, http.StatusOK, nil`, To: `	type res struct {
		data   []byte
		status int
	}
	v, err, _ := s.sf.Do(key, func() (any, error) {
		bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 1200*time.Millisecond)
		defer cancel()
		d, st, err := s.fetchCategory(bgCtx, id)
		if err == nil && st == http.StatusOK {
			_ = s.rdb.Set(bgCtx, key, d, cacheTTL).Err()
		}
		return res{d, st}, err
	})
	if err != nil {
		return nil, 0, err
	}
	r := v.(res)
	return r.data, r.status, nil`},
		}},
	{Name: "коалесинг промахов (самописный singleflight)", Pass: true, Shell: "svc deploy", Edits: coalesceEdits("")},
	{Name: "коалесинг промахов после алерта", Pass: true, AfterAlert: true, Shell: "svc deploy", Edits: coalesceEdits("")},
	{Name: "мьютекс на ключ с перечитыванием Redis", Pass: true, AfterAlert: true, Shell: "svc deploy",
		Edits: []scenario.Edit{
			{File: "main.go", From: mainImp, To: mainImp + "\t\"sync\"\n"},
			{File: "main.go", From: serverStruct, To: "type server struct {\n\trdb   *redis.Client\n\tclient *http.Client\n\tkeyMu [21]sync.Mutex\n}"},
			{File: "handlers.go", From: loadBody, To: `func (s *server) loadCategory(ctx context.Context, id int) ([]byte, int, error) {
	key := fmt.Sprintf("cat:%d", id)
	if data, err := s.rdb.Get(ctx, key).Bytes(); err == nil {
		return data, http.StatusOK, nil
	} else if !errors.Is(err, redis.Nil) {
		log.Printf("redis GET %s: %v", key, err)
	}
	s.keyMu[id].Lock()
	defer s.keyMu[id].Unlock()
	if data, err := s.rdb.Get(ctx, key).Bytes(); err == nil {
		return data, http.StatusOK, nil
	}
	data, status, err := s.fetchCategory(ctx, id)
	if err != nil || status != http.StatusOK {
		return nil, status, err
	}
	if err := s.rdb.Set(ctx, key, data, cacheTTL).Err(); err != nil {
		log.Printf("redis SET %s: %v", key, err)
	}
	return data, http.StatusOK, nil
}`},
		}},
	{Name: "блокировка в Redis (SET NX) с ожиданием", Pass: true, Shell: "svc deploy",
		Edits: []scenario.Edit{
			{File: "handlers.go", From: loadBody, To: `func (s *server) loadCategory(ctx context.Context, id int) ([]byte, int, error) {
	key := fmt.Sprintf("cat:%d", id)
	if data, err := s.rdb.Get(ctx, key).Bytes(); err == nil {
		return data, http.StatusOK, nil
	} else if !errors.Is(err, redis.Nil) {
		log.Printf("redis GET %s: %v", key, err)
	}
	lockKey := "lock:" + key
	for {
		ok, err := s.rdb.SetNX(ctx, lockKey, "1", 2*time.Second).Result()
		if err != nil || ok {
			if ok {
				defer func() { _ = s.rdb.Del(context.WithoutCancel(ctx), lockKey).Err() }()
			}
			if data, err := s.rdb.Get(ctx, key).Bytes(); err == nil {
				return data, http.StatusOK, nil
			}
			data, status, err := s.fetchCategory(ctx, id)
			if err != nil || status != http.StatusOK {
				return nil, status, err
			}
			_ = s.rdb.Set(ctx, key, data, cacheTTL).Err()
			return data, http.StatusOK, nil
		}
		t := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, 0, ctx.Err()
		case <-t.C:
		}
		if data, err := s.rdb.Get(ctx, key).Bytes(); err == nil {
			return data, http.StatusOK, nil
		}
	}
}`},
		}},
	{Name: "stale-while-revalidate (фоновое обновление)", Pass: true, Shell: "svc deploy",
		Edits: []scenario.Edit{
			{File: "main.go", From: mainImp, To: mainImp + "\t\"sync\"\n"},
			{File: "main.go", From: serverStruct, To: "type server struct {\n\trdb       *redis.Client\n\tclient    *http.Client\n\trefMu     sync.Mutex\n\trefreshing map[string]bool\n}"},
			{File: "main.go", From: serverInit, To: "\ts := &server{\n\t\trdb:        rdb,\n\t\tclient:     &http.Client{Transport: tr},\n\t\trefreshing: map[string]bool{},\n\t}"},
			{File: "handlers.go", From: handlersImp, To: handlersImp + "\t\"encoding/json\"\n"},
			{File: "handlers.go", From: loadBody, To: `type swrEntry struct {
	FreshUntil int64           ` + "`json:\"fresh_until\"`" + `
	Body       json.RawMessage ` + "`json:\"body\"`" + `
}

func (s *server) storeSWR(ctx context.Context, key string, data []byte) {
	raw, err := json.Marshal(swrEntry{
		FreshUntil: time.Now().Add(7 * time.Second).UnixMilli(),
		Body:       json.RawMessage(data),
	})
	if err == nil {
		_ = s.rdb.Set(ctx, key, raw, 15*time.Second).Err()
	}
}

func (s *server) triggerRefresh(key string, id int) {
	s.refMu.Lock()
	if s.refreshing[key] {
		s.refMu.Unlock()
		return
	}
	s.refreshing[key] = true
	s.refMu.Unlock()

	go func() {
		defer func() {
			s.refMu.Lock()
			delete(s.refreshing, key)
			s.refMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
		defer cancel()
		data, status, err := s.fetchCategory(ctx, id)
		if err == nil && status == http.StatusOK {
			s.storeSWR(ctx, key, data)
		}
	}()
}

func (s *server) loadCategory(ctx context.Context, id int) ([]byte, int, error) {
	key := fmt.Sprintf("cat:%d", id)
	if raw, err := s.rdb.Get(ctx, key).Bytes(); err == nil {
		var e swrEntry
		if json.Unmarshal(raw, &e) == nil && len(e.Body) > 0 {
			if time.Now().UnixMilli() >= e.FreshUntil {
				s.triggerRefresh(key, id)
			}
			return e.Body, http.StatusOK, nil
		}
	} else if !errors.Is(err, redis.Nil) {
		log.Printf("redis GET %s: %v", key, err)
	}
	data, status, err := s.fetchCategory(ctx, id)
	if err != nil || status != http.StatusOK {
		return nil, status, err
	}
	s.storeSWR(ctx, key, data)
	return data, http.StatusOK, nil
}`},
		}},
}
