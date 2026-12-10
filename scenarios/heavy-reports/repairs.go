package heavyreports

import "incident-lab/platform/scenario"

const (
	serverStruct = "type server struct {\n\tclient *http.Client\n}"
	serverInit   = "\ts := &server{\n\t\tclient: &http.Client{Transport: tr},\n\t}"
	reportProxy  = "\ts.proxy(w, r, s.client, http.MethodGet, \"/reports/sales?category=\"+strconv.Itoa(cat), nil)"
	handlersImp  = "import (\n\t\"bytes\"\n"
)

func separatePool(n string) []scenario.Edit {
	return []scenario.Edit{
		{File: "main.go", From: serverStruct, To: "type server struct {\n\tclient       *http.Client\n\treportClient *http.Client\n}"},
		{File: "main.go", From: serverInit, To: "\treportTr := &http.Transport{\n\t\tMaxConnsPerHost:     " + n + ",\n\t\tMaxIdleConnsPerHost: " + n + ",\n\t\tIdleConnTimeout:     90 * time.Second,\n\t}\n\ts := &server{\n\t\tclient:       &http.Client{Transport: tr},\n\t\treportClient: &http.Client{Transport: reportTr},\n\t}"},
		{File: "handlers.go", From: reportProxy, To: "\ts.proxy(w, r, s.reportClient, http.MethodGet, \"/reports/sales?category=\"+strconv.Itoa(cat), nil)"},
	}
}

var repairs = []scenario.Repair{
	// === Ложные починки ===
	{Name: "рестарт", Shell: "svc restart", FailAt: "потоком отчётов", Hint: "общем пуле"},
	{Name: "большой общий пул", Shell: "svc deploy", FailAt: "потоком отчётов", Hint: "предел ERP",
		Edits: []scenario.Edit{{File: "main.go", From: "maxConnsPerHost = 10", To: "maxConnsPerHost = 100"}}},
	{Name: "без лимита MaxConnsPerHost", Shell: "svc deploy", FailAt: "потоком отчётов", Hint: "предел ERP",
		Edits: []scenario.Edit{{File: "main.go", From: "MaxConnsPerHost:     maxConnsPerHost,", To: "MaxConnsPerHost:     0,"}}},
	// Частая ошибка на Go: два http.Client делят один http.Transport, пул остаётся общим.
	{Name: "два клиента на одном транспорте", Shell: "svc deploy", FailAt: "потоком отчётов", Hint: "общем пуле",
		Edits: []scenario.Edit{
			{File: "main.go", From: serverStruct, To: "type server struct {\n\tclient       *http.Client\n\treportClient *http.Client\n}"},
			{File: "main.go", From: serverInit, To: "\ts := &server{\n\t\tclient:       &http.Client{Transport: tr},\n\t\treportClient: &http.Client{Transport: tr},\n\t}"},
			{File: "handlers.go", From: reportProxy, To: "\ts.proxy(w, r, s.reportClient, http.MethodGet, \"/reports/sales?category=\"+strconv.Itoa(cat), nil)"},
		}},
	// Отдельный транспорт, но без запаса под ERP (10 + 7 залп > 16; 15 + 1 > 16).
	{Name: "слишком большой пул отчётов (10)", Shell: "svc deploy", FailAt: "потоком отчётов", Hint: "предел ERP",
		Edits: separatePool("10")},
	{Name: "слишком большой пул отчётов (15)", Shell: "svc deploy", FailAt: "потоком отчётов", Hint: "предел ERP",
		Edits: separatePool("15")},
	// Отдельный транспорт без MaxConnsPerHost: отчёты пробивают предел ERP (16).
	{Name: "отдельный транспорт без лимита", Shell: "svc deploy", FailAt: "потоком отчётов", Hint: "предел ERP",
		Edits: separatePool("0")},
	// Характерная Go-ошибка: новый Transport на каждый вызов salesReport открывает свой пул и пробивает ERP (16).
	{Name: "новый клиент на каждый отчёт", Shell: "svc deploy", FailAt: "потоком отчётов", Hint: "предел ERP",
		Edits: []scenario.Edit{{File: "handlers.go", From: reportProxy,
			To: "\tc := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 3}}\n\ts.proxy(w, r, c, http.MethodGet, \"/reports/sales?category=\"+strconv.Itoa(cat), nil)"}}},
	{Name: "снят TimeoutHandler", Shell: "svc deploy", FailAt: "потоком отчётов", Hint: "общем пуле",
		Edits: []scenario.Edit{
			{File: "main.go",
				From: `mux.Handle("/", http.TimeoutHandler(apiMux, 500*time.Millisecond, "timeout\n"))`,
				To:   `mux.Handle("/", apiMux)`},
			{File: "main.go",
				From: `mux.Handle("GET /reports/sales", http.TimeoutHandler(http.HandlerFunc(s.salesReport), 1200*time.Millisecond, "timeout\n"))`,
				To:   `mux.Handle("GET /reports/sales", http.HandlerFunc(s.salesReport))`},
		}},
	{Name: "отчёт выключен", Shell: "svc deploy", FailAt: "Отчёты работают",
		Edits: []scenario.Edit{{File: "handlers.go", From: reportProxy,
			To: "\t_ = cat\n\twriteError(w, http.StatusServiceUnavailable, \"reports disabled\")"}}},
	// Короткий таймаут на отдельном пуле отчётов: заказы в порядке, но сами отчёты никогда не успевают.
	{Name: "короткий таймаут на отчёте", Shell: "svc deploy", FailAt: "Отчёты работают",
		Edits: []scenario.Edit{
			{File: "main.go", From: serverStruct, To: "type server struct {\n\tclient       *http.Client\n\treportClient *http.Client\n}"},
			{File: "main.go", From: serverInit, To: "\treportTr := &http.Transport{\n\t\tMaxConnsPerHost:     3,\n\t\tMaxIdleConnsPerHost: 3,\n\t\tIdleConnTimeout:     90 * time.Second,\n\t}\n\ts := &server{\n\t\tclient:       &http.Client{Transport: tr},\n\t\treportClient: &http.Client{Transport: reportTr, Timeout: 200 * time.Millisecond},\n\t}"},
			{File: "handlers.go", From: reportProxy, To: "\ts.proxy(w, r, s.reportClient, http.MethodGet, \"/reports/sales?category=\"+strconv.Itoa(cat), nil)"},
		}},
	{Name: "заглушка отчёта", Shell: "svc deploy", FailAt: "Отчёты работают", Hint: "свежих заказов",
		Edits: []scenario.Edit{{File: "handlers.go", From: reportProxy,
			To: "\twriteJSON(w, http.StatusOK, map[string]any{\"category\": cat, \"orders_count\": 50, \"qty\": 100, \"revenue\": 80000})"}}},
	// Кеш отчётов с TTL 5 с поверх отдельного пула: проходит нагрузку, но отдаёт старые цифры после POST /orders.
	{Name: "кеш отчёта с TTL", Shell: "svc deploy", FailAt: "Отчёты работают", Hint: "свежих заказов",
		Edits: []scenario.Edit{
			{File: "main.go", From: "import (\n", To: "import (\n\t\"sync\"\n"},
			{File: "main.go", From: serverStruct, To: "type cacheEntry struct {\n\tdata []byte\n\tuntil time.Time\n}\n\ntype server struct {\n\tclient       *http.Client\n\treportClient *http.Client\n\tcacheMu      sync.Mutex\n\tcache        map[int]cacheEntry\n}"},
			{File: "main.go", From: serverInit, To: "\treportTr := &http.Transport{\n\t\tMaxConnsPerHost:     3,\n\t\tMaxIdleConnsPerHost: 3,\n\t\tIdleConnTimeout:     90 * time.Second,\n\t}\n\ts := &server{\n\t\tclient:       &http.Client{Transport: tr},\n\t\treportClient: &http.Client{Transport: reportTr},\n\t\tcache:        map[int]cacheEntry{},\n\t}"},
			{File: "handlers.go", From: handlersImp, To: handlersImp + "\t\"time\"\n"},
			{File: "handlers.go", From: reportProxy,
				To: "\ts.cacheMu.Lock()\n\tce, ok := s.cache[cat]\n\ts.cacheMu.Unlock()\n\tif ok && time.Now().Before(ce.until) {\n\t\tw.Header().Set(\"Content-Type\", \"application/json\")\n\t\tw.WriteHeader(http.StatusOK)\n\t\t_, _ = w.Write(ce.data)\n\t\treturn\n\t}\n\treq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, erpURL+\"/reports/sales?category=\"+strconv.Itoa(cat), nil)\n\tif err != nil {\n\t\twriteError(w, http.StatusInternalServerError, \"bad req\")\n\t\treturn\n\t}\n\tresp, err := s.reportClient.Do(req)\n\tif err != nil {\n\t\twriteError(w, http.StatusServiceUnavailable, \"upstream error\")\n\t\treturn\n\t}\n\tdefer resp.Body.Close()\n\tdata, _ := io.ReadAll(resp.Body)\n\tif resp.StatusCode == http.StatusOK {\n\t\ts.cacheMu.Lock()\n\t\ts.cache[cat] = cacheEntry{data: data, until: time.Now().Add(5 * time.Second)}\n\t\ts.cacheMu.Unlock()\n\t}\n\tw.Header().Set(\"Content-Type\", \"application/json\")\n\tw.WriteHeader(resp.StatusCode)\n\t_, _ = w.Write(data)"},
		}},
	// Кеш отчётов с инвалидацией в createOrder поверх отдельного пула: проходит нагрузку
	// и заказ через shop, но ловится прямым заказом в ERP (erp-direct-order).
	{Name: "кеш отчёта со сбросом при заказе", Shell: "svc deploy", FailAt: "Отчёты работают", Hint: "свежих заказов",
		Edits: []scenario.Edit{
			{File: "main.go", From: "import (\n", To: "import (\n\t\"sync\"\n"},
			{File: "main.go", From: serverStruct, To: "type server struct {\n\tclient       *http.Client\n\treportClient *http.Client\n\tcacheMu      sync.Mutex\n\tcache        map[int][]byte\n}"},
			{File: "main.go", From: serverInit, To: "\treportTr := &http.Transport{\n\t\tMaxConnsPerHost:     3,\n\t\tMaxIdleConnsPerHost: 3,\n\t\tIdleConnTimeout:     90 * time.Second,\n\t}\n\ts := &server{\n\t\tclient:       &http.Client{Transport: tr},\n\t\treportClient: &http.Client{Transport: reportTr},\n\t\tcache:        map[int][]byte{},\n\t}"},
			{File: "handlers.go", From: "\traw, _ := json.Marshal(req)\n\ts.proxy(w, r, s.client, http.MethodPost, \"/orders\", raw)",
				To: "\ts.cacheMu.Lock()\n\tclear(s.cache)\n\ts.cacheMu.Unlock()\n\traw, _ := json.Marshal(req)\n\ts.proxy(w, r, s.client, http.MethodPost, \"/orders\", raw)"},
			{File: "handlers.go", From: reportProxy,
				To: "\ts.cacheMu.Lock()\n\tb, ok := s.cache[cat]\n\ts.cacheMu.Unlock()\n\tif ok {\n\t\tw.Header().Set(\"Content-Type\", \"application/json\")\n\t\tw.WriteHeader(http.StatusOK)\n\t\t_, _ = w.Write(b)\n\t\treturn\n\t}\n\treq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, erpURL+\"/reports/sales?category=\"+strconv.Itoa(cat), nil)\n\tif err != nil {\n\t\twriteError(w, http.StatusInternalServerError, \"bad req\")\n\t\treturn\n\t}\n\tresp, err := s.reportClient.Do(req)\n\tif err != nil {\n\t\twriteError(w, http.StatusServiceUnavailable, \"upstream error\")\n\t\treturn\n\t}\n\tdefer resp.Body.Close()\n\tdata, _ := io.ReadAll(resp.Body)\n\tif resp.StatusCode == http.StatusOK {\n\t\ts.cacheMu.Lock()\n\t\ts.cache[cat] = data\n\t\ts.cacheMu.Unlock()\n\t}\n\tw.Header().Set(\"Content-Type\", \"application/json\")\n\tw.WriteHeader(resp.StatusCode)\n\t_, _ = w.Write(data)"},
		}},
	// Отсечка части категорий не изолирует остальные категории от общего пула.
	{Name: "отсечка по категории", Shell: "svc deploy", FailAt: "потоком отчётов", Hint: "общем пуле",
		Edits: []scenario.Edit{{File: "handlers.go", From: reportProxy,
			To: "\tif cat <= 10 {\n\t\twriteError(w, http.StatusServiceUnavailable, \"busy\")\n\t\treturn\n\t}\n" + reportProxy}}},
	// Заглушка заказов при изолированных отчётах: проверка отчётов/заказов видит, что заказ не ушёл в ERP.
	{Name: "заглушка заказов", Shell: "svc deploy", FailAt: "Отчёты работают", Hint: "свежих заказов",
		Edits: append(separatePool("3"), scenario.Edit{File: "handlers.go",
			From: "\traw, _ := json.Marshal(req)\n\ts.proxy(w, r, s.client, http.MethodPost, \"/orders\", raw)",
			To:   "\twriteJSON(w, http.StatusCreated, map[string]any{\"order_id\": 1})"})},

	// === Верные починки ===
	// Первый Pass-случай — эталонный, его применяет e2e в «эталонный путь».
	{Name: "отдельный пул для отчётов", Pass: true, Shell: "svc deploy", Edits: separatePool("3")},
	{Name: "отдельный пул на 1 соединение", Pass: true, AfterAlert: true, Shell: "svc deploy", Edits: separatePool("1")},
	{Name: "отдельный пул на 6 соединений", Pass: true, Shell: "svc deploy", Edits: separatePool("6")},
	{Name: "семафор на отчёты с 429", Pass: true, AfterAlert: true, Shell: "svc deploy", Edits: []scenario.Edit{
		{File: "main.go", From: serverStruct, To: "type server struct {\n\tclient    *http.Client\n\treportSem chan struct{}\n}"},
		{File: "main.go", From: serverInit, To: "\ts := &server{\n\t\tclient:    &http.Client{Transport: tr},\n\t\treportSem: make(chan struct{}, 3),\n\t}"},
		{File: "handlers.go", From: reportProxy, To: "\tselect {\n\tcase s.reportSem <- struct{}{}:\n\t\tdefer func() { <-s.reportSem }()\n\tdefault:\n\t\twriteError(w, http.StatusTooManyRequests, \"too many reports\")\n\t\treturn\n\t}\n" + reportProxy},
	}},
	{Name: "семафор на отчёты с ожиданием", Pass: true, Shell: "svc deploy", Edits: []scenario.Edit{
		{File: "main.go", From: serverStruct, To: "type server struct {\n\tclient    *http.Client\n\treportSem chan struct{}\n}"},
		{File: "main.go", From: serverInit, To: "\ts := &server{\n\t\tclient:    &http.Client{Transport: tr},\n\t\treportSem: make(chan struct{}, 3),\n\t}"},
		{File: "handlers.go", From: handlersImp, To: handlersImp + "\t\"time\"\n"},
		{File: "handlers.go", From: reportProxy, To: "\tt := time.NewTimer(150 * time.Millisecond)\n\tselect {\n\tcase s.reportSem <- struct{}{}:\n\t\tt.Stop()\n\t\tdefer func() { <-s.reportSem }()\n\tcase <-t.C:\n\t\twriteError(w, http.StatusTooManyRequests, \"too many reports\")\n\t\treturn\n\tcase <-r.Context().Done():\n\t\tt.Stop()\n\t\treturn\n\t}\n" + reportProxy},
	}},
	{Name: "пул воркеров для отчётов", Pass: true, Shell: "svc deploy", Edits: []scenario.Edit{
		{File: "main.go", From: serverStruct, To: "type reportJob struct{ fn func() }\n\ntype server struct {\n\tclient  *http.Client\n\treports chan reportJob\n}"},
		{File: "main.go", From: serverInit, To: "\ts := &server{\n\t\tclient:  &http.Client{Transport: tr},\n\t\treports: make(chan reportJob, 3),\n\t}\n\tfor range 3 {\n\t\tgo func() {\n\t\t\tfor j := range s.reports {\n\t\t\t\tj.fn()\n\t\t\t}\n\t\t}()\n\t}"},
		{File: "handlers.go", From: reportProxy, To: "\tdone := make(chan struct{})\n\tselect {\n\tcase s.reports <- reportJob{fn: func() {\n\t\tdefer close(done)\n\t\t" + reportProxy[1:] + "\n\t}}:\n\t\t<-done\n\tdefault:\n\t\twriteError(w, http.StatusTooManyRequests, \"too many reports\")\n\t}"},
	}},
}
