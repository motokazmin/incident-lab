// Package heavyreports — инцидент «магазин падает в часы пик»: тяжёлые отчёты и
// критичные заказы делят один пул HTTP-соединений к внутреннему ядру ERP (Bulkhead).
package heavyreports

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
	numProducts   = 200
	numCategories = 20
	initOrders    = 1000

	quietRate = 15
	peakRate  = 45
	quietTime = 60 * time.Second
	burstStep = 2 * time.Second
	burstSize = 10
)

// reportReq — запрос аналитического отчёта. В живой нагрузке 429 и 503 считаются допустимым
// ответом для лишних отчётов, чтобы честная переборка (Bulkhead) успокаивала график ошибок.
func reportReq(weight int) scenario.Request {
	return scenario.Request{
		Weight:   weight,
		Method:   http.MethodGet,
		Path:     "/reports/sales?category={id}",
		IDs:      scenario.IDs(1, numCategories),
		Expected: []int{http.StatusTooManyRequests, http.StatusServiceUnavailable},
	}
}

func quietLoad() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: quietRate,
		Requests: []scenario.Request{
			{Weight: 50, Method: http.MethodGet, Path: "/products/{id}", IDs: scenario.IDs(1, numProducts)},
			{Weight: 25, Method: http.MethodPost, Path: "/orders", Body: `{"product_id":{id},"qty":1}`, IDs: scenario.IDs(1, numProducts)},
			{Weight: 18, Method: http.MethodGet, Path: "/orders/{id}", IDs: scenario.IDs(1, initOrders)},
			reportReq(7),
		},
	}
}

// peakLoad — конец рабочего дня: аналитики и фоновые выгрузки массово запускают отчёты,
// забивая общий пул из 10 соединений к ERP. Падают критичные заказы и каталог.
func peakLoad() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: peakRate,
		Requests: []scenario.Request{
			{Weight: 25, Method: http.MethodGet, Path: "/products/{id}", IDs: scenario.IDs(1, numProducts)},
			{Weight: 20, Method: http.MethodPost, Path: "/orders", Body: `{"product_id":{id},"qty":1}`, IDs: scenario.IDs(1, numProducts)},
			{Weight: 10, Method: http.MethodGet, Path: "/orders/{id}", IDs: scenario.IDs(1, initOrders)},
			reportReq(45),
		},
		Burst: &scenario.Burst{
			Every:    burstStep,
			Size:     burstSize,
			Requests: []scenario.Request{reportReq(1)},
		},
	}
}

// New возвращает сценарий.
func New() scenario.Scenario {
	return scenario.Scenario{
		ID:       "heavy-reports",
		Tier:     scenario.TierSmall,
		Title:    "Магазин падает в часы пик",
		Summary:  "В конце рабочего дня клиенты стали жаловаться, что сайт тормозит и не оформляет заказы. Найди причину в живой системе и исправь код так, чтобы оформление заказов работало без сбоев.",
		Stack:    "Go, HTTP-пулы, pprof, терминал · на задачу до 60 минут",
		Briefing: briefing,
		Debrief:  debrief,
		Hints:    scenario.ParseHints(hintsText),
		FixHow: []string{
			"Исправь код в редакторе и нажми «Сохранить файл».",
			"Выполни `svc deploy` в терминале, иначе сервис останется на старом коде.",
		},
		Alert: scenario.Alert{
			MinErrorRate: 0.05,
			Text:         "Больше 5% запросов клиентов заканчиваются ошибкой. Найди причину, начни с `svc logs` в терминале.",
		},
		Load:      quietLoad(),
		Rise:      &scenario.Rise{After: quietTime, Load: peakLoad()},
		Repairs:   repairs,
		Reference: reference,
		Checks: []scenario.Check{
			{Name: "Заказы и каталог работают без сбоев под потоком отчётов", Run: checkOrdersUnderFlood},
			{Name: "Отчёты работают и показывают свежие продажи", Run: checkReportsWork},
			{Name: "Заказы оформляются и списывают остаток", Run: checkOrdersFunctional},
			{Name: "Починка переживает перезапуск сервиса", Run: checkDurable},
		},
	}
}
