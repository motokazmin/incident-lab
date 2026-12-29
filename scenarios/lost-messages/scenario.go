// Package lostmessages — инцидент «сообщения исчезают»: воркер подтверждает сообщение
// брокеру (NATS JetStream) до отправки заказа на склад, поэтому при кратковременных 503
// склада и внезапном падении воркера оплаченные заказы пропадают навсегда.
package lostmessages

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
	baseRate   = 10
	faultAfter = 35 * time.Second
	faultEvery = 15 * time.Second
)

func trafficLoad() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: baseRate,
		Requests: []scenario.Request{
			{
				Weight: 80,
				Method: http.MethodPost,
				Path:   "/orders",
				Body:   `{"customer_id":{id},"item_id":{id},"amount":1990}`,
				Headers: map[string]string{
					"Content-Type": "application/json",
				},
				IDs: scenario.IDs(1, 200),
			},
			{
				Weight: 20,
				Method: http.MethodGet,
				Path:   "/stats",
			},
		},
	}
}

// New возвращает сценарий.
func New() scenario.Scenario {
	return scenario.Scenario{
		ID:       "lost-messages",
		Tier:     scenario.TierStandard,
		Title:    "Сообщения исчезают",
		Summary:  "Покупатели оплачивают заказы, API отвечает 202 без ошибок, но часть оплаченных заказов вообще не доходит до склада и исчезает из очереди брокера. Найди причину в живой системе и исправь обработчик так, чтобы заказы не терялись ни при сбоях склада, ни при внезапном падении процесса.",
		Stack:    "Go, NATS JetStream, HTTP, терминал · на задачу до 60 минут",
		Briefing: briefing,
		Debrief:  debrief,
		Hints:    scenario.ParseHints(hintsText),
		FixHow: []string{
			"Исправь код обработчика в редакторе и нажми «Сохранить файл».",
			"Выполни `svc deploy` в терминале, иначе сервис останется на старом коде.",
		},
		Alert: scenario.Alert{
			MaxMetric: 5,
			Text:      "За последние 45 секунд пропало 5 и больше оплаченных заказов: API принял их и отправил в брокер, но до склада они не дошли и в очереди их нет. Ошибок HTTP нет. Начни с `svc logs` и статистики брокера.",
		},
		Metric: &scenario.Metric{
			Action: "orders-lost",
			Kind:   scenario.MetricCount,
			Title:  "Пропавшие заказы",
			Hint:   "Заказы за последние 45 секунд, подтверждённые брокером, но не дошедшие до склада",
			Unit:   "шт",
			Alert:  "пропавших заказов за 45 с:",
		},
		Load:      trafficLoad(),
		Fault:     &scenario.Fault{After: faultAfter, Every: faultEvery, Action: "warehouse-fault-3s"},
		Repairs:   repairs,
		Reference: reference,
		Checks: []scenario.Check{
			{Name: "В штатном режиме все новые заказы доходят до склада", Run: checkBaseline},
			{Name: "При кратковременном отказе склада заказы не теряются", Run: checkWarehouseFailure},
			{Name: "Частичные сбои склада не стирают соседние заказы", Run: checkPartialFailure},
			{Name: "Внезапное падение воркера в момент отправки на склад не теряет заказы", Run: checkCrashInFlight},
			{Name: "Внезапное падение воркера во время сбоя склада не теряет заказы", Run: checkCrashDuringOutage},
		},
	}
}
