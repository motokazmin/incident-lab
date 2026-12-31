// Package pgbouncererrors — инцидент «после подключения PgBouncer в режиме транзакций посыпались странные ошибки подготовленных выражений».
package pgbouncererrors

import (
	_ "embed"
	"net/http"
	"time"

	"incident-lab/platform/scenario"
)

//go:embed briefing.md
var briefing string

//go:embed debrief.md
var debrief string

//go:embed hints.md
var hintsText string

const (
	// Тихая фаза (0..25 с): 2 req/s (интервал 500 мс при запросе ~2 мс) —
	// shop держит 1 активное соединение на 1 серверном слоте PgBouncer, график зелёный (0.0% ошибок).
	quietRate = 2
	quietTime = 25 * time.Second

	// Пиковая фаза (с 25-й с): фон 30 req/s + залпы по 24 одновременных запроса каждую секунду.
	// Равномерные 40 req/s при p95 ~3 мс (L = 40 * 0.003 = 0.12) идут через 1 слот LIFO-пула без ошибок;
	// залпы гарантируют 20+ одновременных соединений shop поверх 15 слотов PgBouncer →
	// вспышка ошибок prepared statement does not exist / already exists.
	peakRate      = 30
	peakBurstSize = 24

	verifyRate       = 30
	verifyBurstSize  = 20
	verifyLoadTime   = 9 * time.Second
	restartLoadTime  = 9 * time.Second
	maxPGConnections = 30
	maxErrorRate     = 0.005
	maxVerifyP95     = 250 * time.Millisecond
)

func quietLoad() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: quietRate,
		Requests: []scenario.Request{
			{Weight: 2, Method: http.MethodGet, Path: "/products/{id}", IDs: scenario.IDs(1, 50)},
			{Weight: 1, Method: http.MethodGet, Path: "/orders?customer_id={id}", IDs: scenario.IDs(1, 50)},
		},
	}
}

func peakRequests() []scenario.Request {
	return []scenario.Request{
		{Weight: 18, Method: http.MethodGet, Path: "/products/{id}", IDs: scenario.IDs(1, 50)},
		{Weight: 10, Method: http.MethodGet, Path: "/orders?customer_id={id}", IDs: scenario.IDs(1, 50)},
		{
			Weight: 12,
			Method: http.MethodPost,
			Path:   "/orders",
			Body:   `{"customer_id": {id}, "product_id": {id}, "qty": 1}`,
			IDs:    scenario.IDs(1, 50),
		},
	}
}

func peakLoad() scenario.LoadProfile {
	reqs := peakRequests()
	return scenario.LoadProfile{
		RatePerSec: peakRate,
		Requests:   reqs,
		Burst: &scenario.Burst{
			Every:    time.Second,
			Size:     peakBurstSize,
			Requests: reqs,
		},
	}
}

func verifyLoad() scenario.LoadProfile {
	reqs := []scenario.Request{
		{Weight: 18, Method: http.MethodGet, Path: "/products/{id}", IDs: scenario.IDs(1, 80)},
		{Weight: 10, Method: http.MethodGet, Path: "/orders?customer_id={id}", IDs: scenario.IDs(1, 50)},
		{
			Weight: 12,
			Method: http.MethodPost,
			Path:   "/orders",
			Body:   `{"customer_id": {id}, "product_id": {id}, "qty": 1}`,
			IDs:    scenario.IDs(1, 80),
		},
	}
	return scenario.LoadProfile{
		RatePerSec: verifyRate,
		Requests:   reqs,
		Burst: &scenario.Burst{
			Every:    time.Second,
			Size:     verifyBurstSize,
			Requests: reqs,
		},
	}
}

// New возвращает сценарий.
func New() scenario.Scenario {
	return scenario.Scenario{
		ID:       "pgbouncer-errors",
		Title:    "После подключения PgBouncer странные ошибки",
		Summary:  "Перед PostgreSQL с жёстким лимитом соединений поставили PgBouncer. На тихом трафике всё работало чисто, а с ростом нагрузки сервис начал массово отдавать 500 со странными ошибками базы. Найди причину и настрой пулер так, чтобы ошибки исчезли без потери мультиплексирования — разделения малого числа соединений базы между десятками клиентов.",
		Stack:    "PgBouncer, PostgreSQL, терминал (без правки кода сервиса) · на задачу до 60 минут",
		Tier:     scenario.TierStandard,
		Briefing: briefing,
		Debrief:  debrief,
		Hints:    scenario.ParseHints(hintsText),
		FixHow: []string{
			"Редактируй `pgbouncer.ini` в редакторе справа (в системе это `/srv/app/pgbouncer.ini`) и сохрани `Ctrl+S`.",
			"Примени конфигурацию и переподключи сервис: `psql -X -h 127.0.0.1 -p 6432 -U postgres pgbouncer -c \"RELOAD;\" && svc restart` (либо перезапусти пулер: `pkill -QUIT -x pgbouncer && sleep 0.3 && pgbouncer -d /srv/app/pgbouncer.ini`).",
			"Код сервиса `shop` в этом сюжете править и пересобирать не нужно.",
		},
		Alert: scenario.Alert{
			MinErrorRate: 0.10,
			Text:         "Доля ошибок выше 10%. Посмотри `svc logs`, `/var/log/postgresql.log` и состояние пула в PgBouncer.",
		},
		Load:      quietLoad(),
		Rise:      &scenario.Rise{After: quietTime, Load: peakLoad()},
		Repairs:   repairs,
		Reference: reference,
		Checks: []scenario.Check{
			{Name: "Пул PgBouncer выдерживает 35 клиентов с транзакциями и подготовленными выражениями", Run: checkPoolProbe},
			{Name: "Сервис работает через PgBouncer и сохраняет заказы", Run: checkContract},
			{Name: "Нагрузка проходит без ошибок под параллельной работой флота", Run: checkLoad},
			{Name: "Починка переживает перезапуск PgBouncer и сервиса", Run: checkRestart},
		},
	}
}
