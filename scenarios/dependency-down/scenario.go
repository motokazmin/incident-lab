// Package dependencydown — инцидент «весь магазин отдаёт 502»: некритичный
// сервис бонусов (loyalty) зависает, а витрина и оформление заказов (shop)
// синхронно ждут его таймаута и отдают 502 без деградации и размыкателя (circuit breaker).
package dependencydown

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
	baseRate   = 25
	faultAfter = 35 * time.Second
)

func trafficLoad(rate int) scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: rate,
		Requests: []scenario.Request{
			{Weight: 7, Method: http.MethodGet, Path: "/products/{id}", IDs: scenario.IDs(1, 20)},
			{Weight: 3, Method: http.MethodPost, Path: "/orders", Body: `{"product_id":{id},"qty":2}`, IDs: scenario.IDs(1, 20)},
		},
	}
}

// New возвращает сценарий.
func New() scenario.Scenario {
	return scenario.Scenario{
		ID:       "dependency-down",
		Tier:     scenario.TierStandard,
		Title:    "Весь магазин отдаёт 502",
		Summary:  "Карточки товаров и оформление заказов одновременно перестали работать: клиенты получают ошибки 502. Найди причину и исправь сервис так, чтобы магазин оставался быстрым при сбоях внешних сервисов и сам возвращал полную функциональность после их восстановления.",
		Stack:    "Go, HTTP, терминал · на задачу до 60 минут",
		Briefing: briefing,
		Debrief:  debrief,
		Hints:    scenario.ParseHints(hintsText),
		FixHow: []string{
			"Исправь код в редакторе и нажми «Сохранить файл».",
			"Сети в песочнице нет: стандартная библиотека Go и зависимости проекта уже лежат в `vendor`.",
			"Выполни `svc deploy` в терминале, иначе сервис останется на старом коде.",
		},
		Alert: scenario.Alert{
			MinErrorRate: 0.20,
			Text:         "Больше 20% запросов в магазин (карточки товаров и заказы) заканчиваются ошибкой 502. Начни с `svc status` и логов `/var/log/shop.log` в терминале.",
		},
		Load:      trafficLoad(baseRate),
		Fault:     &scenario.Fault{After: faultAfter, Action: "loyalty-hang"},
		Repairs:   repairs,
		Reference: reference,
		Checks: []scenario.Check{
			{Name: "В штатном режиме витрина и заказы работают с бонусами", Run: checkBaseline},
			{Name: "При зависании сервиса лояльности магазин остаётся быстрым", Run: checkSlowOutage},
			{Name: "После восстановления зависимости бонусы возвращаются и обновляются", Run: checkRecovery},
			{Name: "При массовых 503 магазин снимает нагрузку с зависимости", Run: checkFastErrors},
			{Name: "Починка переживает перезапуск сервиса", Run: checkDurable},
		},
	}
}
