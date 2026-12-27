// Package everythingfreezes — инцидент «всё замирает на секунды»:
// операция массового выхода вызывает KEYS по всей базе Redis из 800 тысяч ключей
// и на сотни миллисекунд блокирует единственный рабочий поток.
package everythingfreezes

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
	quietRate = 15
	peakRate  = 80
	quietTime = 45 * time.Second
)

func quietLoad() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: quietRate,
		Requests: []scenario.Request{
			{Weight: 1, Method: http.MethodGet, Path: "/sessions/u{id}-01", IDs: scenario.IDs(1, 2000)},
		},
	}
}

// peakLoad — кампания принудительной смены паролей: на фоне 80 RPS обычных проверок
// сессий каждые 2 с прилетает POST /users/{id}/logout-all. Каждый вызов KEYS блокирует
// единственный поток Redis и обрывает десятки обычных запросов по таймауту 100 мс.
func peakLoad() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: peakRate,
		Requests: []scenario.Request{
			{Weight: 80, Method: http.MethodGet, Path: "/sessions/u{id}-01", IDs: scenario.IDs(1, 2000)},
			{Weight: 15, Method: http.MethodGet, Path: "/refresh/u{id}-01", IDs: scenario.IDs(1, 2000)},
			{Weight: 5, Method: http.MethodPost, Path: "/sessions", Body: `{"user_id":{id},"device":"app"}`, IDs: scenario.IDs(800001, 805000)},
		},
		Burst: &scenario.Burst{
			Every: 2 * time.Second,
			Size:  1,
			Requests: []scenario.Request{
				{Weight: 1, Method: http.MethodPost, Path: "/users/{id}/logout-all", IDs: scenario.IDs(5001, 5500)},
			},
		},
	}
}

// New возвращает сценарий.
func New() scenario.Scenario {
	return scenario.Scenario{
		ID:       "everything-freezes",
		Tier:     scenario.TierStandard,
		Title:    "Всё замирает на секунды",
		Summary:  "После запуска массовой смены паролей проверки сессий начали регулярно замирать и падать по таймауту, а между всплесками сервис отвечает мгновенно. Найди причину и исправь сервис так, чтобы выход со всех устройств не замораживал витрину.",
		Stack:    "Go, Redis, HTTP, терминал · на задачу до 60 минут",
		Briefing: briefing,
		Debrief:  debrief,
		Hints:    scenario.ParseHints(hintsText),
		FixHow: []string{
			"Исправь код в редакторе и нажми «Сохранить файл».",
			"Сети в песочнице нет: стандартная библиотека Go и зависимости проекта уже лежат в `vendor`.",
			"Выполни `svc deploy` в терминале, иначе сервис останется на старом коде.",
		},
		Alert: scenario.Alert{
			MinErrorRate: 0.04,
			Text:         "Больше 4% запросов сервиса сессий падают по таймауту регулярными всплесками, хотя между ними сервис отвечает быстро. Начни с `svc status` и `svc logs` в терминале.",
		},
		Load:      quietLoad(),
		Rise:      &scenario.Rise{After: quietTime, Load: peakLoad()},
		Repairs:   repairs,
		Reference: reference,
		Checks: []scenario.Check{
			{Name: "Витрина сессий не замирает при массовом выходе", Run: checkNoFreeze},
			{Name: "Выход со всех устройств отзывает старые и новые сессии", Run: checkLogout},
			{Name: "Чужие сессии сохраняются и читаются напрямую из Redis", Run: checkStoreIntegrity},
			{Name: "Починка переживает перезапуск сервиса", Run: checkDurable},
		},
	}
}
