// Package doublecharge — инцидент «клиенту списали деньги дважды»: сервис проверяет
// Idempotency-Key через SELECT до вызова шлюза и записывает ключ только после списания,
// поэтому одновременные повторы проскакивают гонку и списывают деньги несколько раз.
package doublecharge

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
	quietRate = 10
	riseRate  = 20
	quietTime = 35 * time.Second
)

// inFlightExpected — допустимые статусы fail-fast при одновременном дубле в нагрузке,
// чтобы после верной починки график HTTP-ошибок оставался чистым.
var inFlightExpected = []int{
	http.StatusConflict,
	http.StatusLocked,
	http.StatusTooEarly,
	http.StatusTooManyRequests,
}

func quietLoad() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: quietRate,
		Requests: []scenario.Request{
			{Weight: 60, Method: http.MethodGet, Path: "/accounts/{id}", IDs: scenario.IDs(1, 200)},
			{Weight: 20, Method: http.MethodGet, Path: "/payments/{id}", IDs: scenario.IDs(1, 200)},
			{
				Weight: 20,
				Method: http.MethodPost,
				Path:   "/payments",
				Body:   `{"account_id":{id},"customer_id":{id},"amount_cents":500}`,
				Headers: map[string]string{
					"Idempotency-Key": "pay-q-{seq}",
					"Content-Type":    "application/json",
				},
				IDs: scenario.IDs(1, 200),
			},
		},
	}
}

func retryLoad() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: riseRate,
		Requests: []scenario.Request{
			{Weight: 30, Method: http.MethodGet, Path: "/accounts/{id}", IDs: scenario.IDs(1, 200)},
			{
				Weight: 45,
				Method: http.MethodPost,
				Path:   "/payments",
				Body:   `{"account_id":{id},"customer_id":{id},"amount_cents":500}`,
				Headers: map[string]string{
					"Idempotency-Key": "pay-live-{seq}",
					"Content-Type":    "application/json",
				},
				IDs: scenario.IDs(1, 200),
			},
			{
				Weight: 25,
				Method: http.MethodPost,
				Path:   "/payments",
				Body:   `{"account_id":{id},"customer_id":{id},"amount_cents":1500}`,
				Headers: map[string]string{
					"Idempotency-Key": "pay-retry-{id}",
					"Content-Type":    "application/json",
				},
				IDs:      scenario.IDs(1, 40),
				Expected: inFlightExpected,
			},
		},
		Burst: &scenario.Burst{
			Every:       3 * time.Second,
			Size:        6,
			SameRequest: true,
			Requests: []scenario.Request{{
				Weight: 1,
				Method: http.MethodPost,
				Path:   "/payments",
				Body:   `{"account_id":{id},"customer_id":{id},"amount_cents":2500}`,
				Headers: map[string]string{
					"Idempotency-Key": "pay-burst-{seq}",
					"Content-Type":    "application/json",
				},
				IDs:      scenario.IDs(1, 200),
				Expected: inFlightExpected,
			}},
		},
	}
}

// New возвращает сценарий.
func New() scenario.Scenario {
	return scenario.Scenario{
		ID:       "double-charge",
		Tier:     scenario.TierStandard,
		Title:    "Клиенту списали деньги дважды",
		Summary:  "После обновления мобильного клиента поддержка получает жалобы: за одно пополнение кошелька с карты списывается двойная сумма. Сайт отвечает быстро и без ошибок. Найди причину в живой системе и исправь сервис так, чтобы повторные запросы не приводили к повторным списаниям.",
		Stack:    "Go, PostgreSQL, HTTP, терминал · на задачу до 60 минут",
		Briefing: briefing,
		Debrief:  debrief,
		Hints:    scenario.ParseHints(hintsText),
		FixHow: []string{
			"Исправь код в редакторе и нажми «Сохранить файл».",
			"Выполни `svc deploy` в терминале, иначе сервис останется на старом коде.",
		},
		Alert: scenario.Alert{
			MaxMetric: 5,
			Text:      "Платёжный шлюз зафиксировал 5 и больше повторных списаний за последние 30 секунд. Ошибок HTTP нет, время ответа в норме. Найди причину: начни с `svc logs` и таблицы `payments` в PostgreSQL.",
		},
		Metric: &scenario.Metric{
			Action: "psp-dups",
			Kind:   scenario.MetricCount,
			Title:  "Повторные списания",
			Hint:   "Повторные списания с тем же ключом за последние 30 секунд",
			Unit:   "шт",
			Alert:  "повторных списаний за 30 с:",
		},
		Load:      quietLoad(),
		Rise:      &scenario.Rise{After: quietTime, Load: retryLoad()},
		Repairs:   repairs,
		Reference: reference,
		Checks: []scenario.Check{
			{Name: "Повтор с тем же ключом не списывает деньги повторно", Run: checkSequential},
			{Name: "Разные ключи для одного счёта и суммы проводятся раздельно", Run: checkDistinctSameAmount},
			{Name: "Одновременные повторы с одним ключом списывают деньги один раз", Run: checkConcurrent},
			{Name: "Уникальные платежи идут параллельно без очередей", Run: checkThroughput},
			{Name: "После сбоя шлюза 503 повтор с тем же ключом проходит", Run: checkPSPFailure},
			{Name: "Защита от повторов переживает перезапуск сервиса", Run: checkDurable},
		},
	}
}
