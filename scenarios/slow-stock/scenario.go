// Package slowstock — инцидент «долгая транзакция аналитики мешает автовакууму, таблица распухла и тормозит».
package slowstock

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
	// Тихая фаза (0..50 с): интенсивная пакетная синхронизация остатков (~1 680 обновлённых строк/с)
	// быстро раздувает таблицу stock до ~120-130 МБ при удержании xmin, пока p95 остаётся низким.
	quietRate = 35
	quietTime = 50 * time.Second

	// Пиковая фаза (с 50-й с): частые чтения сводки насыщают 2 vCPU на распухшей таблице,
	// а фоновые записи снижаются (~100 строк/с ≈ 9 МБ/мин), чтобы диск не кончился за час.
	peakRate = 170

	// Проверочная нагрузка: с запасом по чтениям и ~375 обновлений строк/с (~15 МБ за 25 с без вакуума).
	verifyRate = 140
	verifyTime = 25 * time.Second
	coldTime   = 6 * time.Second

	maxErrorRate   = 0.005
	maxVerifyP95   = 150 * time.Millisecond
	maxRelBytes    = 24 << 20 // 24 MiB: чистая таблица ~3,2 МБ (с fillfactor=70 ~4,5 МБ), без VACUUM FULL > 60 МБ
	maxDeadTuples  = 8000     // запас на пилу при 10-секундном таймауте и autovacuum_naptime=5s (~5700 макс)
	maxProbeWaitMs = 10500
)

func quietLoad() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: quietRate,
		Requests: []scenario.Request{
			{Weight: 28, Method: http.MethodPost, Path: "/stock/sync", Body: `{"start_id":{id},"count":60,"delta":1}`, IDs: scenario.IDs(1, 1999)},
			{Weight: 5, Method: http.MethodGet, Path: "/stock/summary"},
			{Weight: 2, Method: http.MethodPost, Path: "/orders", Body: `{"stock_id":{id},"qty":1}`, IDs: scenario.IDs(1, 1999)},
		},
	}
}

func peakLoad() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: peakRate,
		Requests: []scenario.Request{
			{Weight: 150, Method: http.MethodGet, Path: "/stock/summary"},
			{Weight: 5, Method: http.MethodPost, Path: "/stock/sync", Body: `{"start_id":{id},"count":20,"delta":1}`, IDs: scenario.IDs(1, 1999)},
			{Weight: 5, Method: http.MethodPost, Path: "/orders", Body: `{"stock_id":{id},"qty":1}`, IDs: scenario.IDs(1, 1999)},
			{Weight: 10, Method: http.MethodGet, Path: "/stock/{id}", IDs: scenario.IDs(1, 1999)},
		},
	}
}

func verifyLoad() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: verifyRate,
		Requests: []scenario.Request{
			{Weight: 115, Method: http.MethodGet, Path: "/stock/summary"},
			{Weight: 15, Method: http.MethodPost, Path: "/stock/sync", Body: `{"start_id":{id},"count":25,"delta":1}`, IDs: scenario.IDs(1, 1999)},
			{Weight: 5, Method: http.MethodPost, Path: "/orders", Body: `{"stock_id":{id},"qty":1}`, IDs: scenario.IDs(1, 1999)},
			{Weight: 5, Method: http.MethodGet, Path: "/stock/{id}", IDs: scenario.IDs(1, 1999)},
		},
	}
}

// New возвращает сценарий.
func New() scenario.Scenario {
	return scenario.Scenario{
		ID:       "slow-stock",
		Title:    "Остатки всё медленнее",
		Summary:  "После утренней синхронизации остатков витрина магазина начала сильно тормозить, а размер таблицы в базе растёт на глазах. Найди причину и устрани её так, чтобы база не распухала и держала нагрузку.",
		Stack:    "Go, PostgreSQL 17, терминал · на задачу до 60 минут",
		Tier:     scenario.TierLarge,
		Briefing: briefing,
		Debrief:  debrief,
		Hints:    scenario.ParseHints(hintsText),
		FixHow: []string{
			"Меняй настройки и обслуживай базу через `psql` или `/var/lib/postgresql/data/postgresql.conf`.",
			"Изменения в базе действуют без `svc deploy` (для параметров конфига нужен `pg_reload_conf()` или перезапуск PostgreSQL).",
		},
		Alert: scenario.Alert{
			MaxP95: 300 * time.Millisecond,
			Text:   "Сводка остатков тормозит: типичное время ответа выше 300 мс. Начни с `svc logs` в терминале.",
		},
		Load:      quietLoad(),
		Rise:      &scenario.Rise{After: quietTime, Load: peakLoad()},
		Repairs:   repairs,
		Reference: reference,
		Checks: []scenario.Check{
			{Name: "Аналитика читает базу, а зависшие транзакции обрываются", Run: checkBIProbe},
			{Name: "Сводка и товары отдают полные и свежие данные", Run: checkFreshness},
			{Name: "Сервис держит нагрузку, а таблица не распухает", Run: checkLoadAndBloat},
			{Name: "Сервис держит нагрузку сразу после перезапуска", Run: checkRestart},
		},
	}
}
