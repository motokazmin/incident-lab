// Package periodicspikes — инцидент «каталог падает каждые 10 секунд»: при истечении
// TTL горячего ключа в Redis все одновременные промахи бьют в прайсинг (кеш-стампид).
package periodicspikes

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

// Идут от «куда смотреть» к готовой правке. Ранние не называют причину.
//
//go:embed hints.md
var hintsText string

const (
	quietRate = 5
	peakRate  = 110
	quietTime = 45 * time.Second
)

func quietLoad() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: quietRate,
		Requests: []scenario.Request{
			{Weight: 1, Method: http.MethodGet, Path: "/categories/{id}", IDs: scenario.IDs(1, 10)},
		},
	}
}

// peakLoad — старт распродажи: 82% трафика (~90 RPS) бьёт в главную акционную категорию 1,
// остальные ~20 RPS распределены по категориям 2..10. Каждые ~10 с истекает TTL ключа cat:1,
// и толпа промахов перегружает сервис прайсинга.
func peakLoad() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: peakRate,
		Requests: []scenario.Request{
			{Weight: 82, Method: http.MethodGet, Path: "/categories/{id}", IDs: []int{1}},
			{Weight: 18, Method: http.MethodGet, Path: "/categories/{id}", IDs: scenario.IDs(2, 10)},
		},
	}
}

// New возвращает сценарий.
func New() scenario.Scenario {
	return scenario.Scenario{
		ID:       "periodic-spikes",
		Tier:     scenario.TierStandard,
		Title:    "Каталог падает каждые 10 секунд",
		Summary:  "После старта распродажи витрина каталога начала регулярно отдавать ошибки всплесками, а между ними работает быстро. Найди причину и исправь сервис так, чтобы пики исчезли, а цены оставались актуальными.",
		Stack:    "Go, Redis, HTTP, терминал · на задачу до 60 минут",
		Briefing: briefing,
		Debrief:  debrief,
		Hints:    scenario.ParseHints(hintsText),
		FixHow: []string{
			"Исправь код в редакторе и нажми «Сохранить файл».",
			"Сети в песочнице нет: доступны только стандартная библиотека Go и `go-redis/v9` из `vendor`.",
			"Выполни `svc deploy` в терминале, иначе сервис останется на старом коде.",
		},
		Alert: scenario.Alert{
			MinErrorRate: 0.04,
			Text:         "Больше 4% запросов каталога заканчиваются ошибкой, сбои идут регулярными всплесками. Начни с `svc status` и `svc logs` в терминале.",
		},
		Load:      quietLoad(),
		Rise:      &scenario.Rise{After: quietTime, Load: peakLoad()},
		Repairs:   repairs,
		Reference: reference,
		Checks: []scenario.Check{
			{Name: "Истечение кеша под нагрузкой не валит сервис", Run: checkStampede},
			{Name: "Обновления цен доходят до витрины за 15 секунд", Run: checkFreshness},
			{Name: "Кеш снижает нагрузку на прайсинг", Run: checkCacheUsed},
			{Name: "Починка переживает перезапуск сервиса", Run: checkDurable},
		},
	}
}
