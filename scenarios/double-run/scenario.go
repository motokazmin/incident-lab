// Package doublerun — инцидент «ночной расчёт прошёл дважды»: периодический расчёт
// выплат продавцам защищён только локальным sync.Mutex внутри процесса, поэтому после
// масштабирования до двух реплик оба экземпляра одновременно отправляют одни и те же
// переводы в банковский шлюз.
package doublerun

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
	baseRate   = 6
	scaleAfter = 25 * time.Second
)

func trafficLoad() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: baseRate,
		Requests: []scenario.Request{
			{
				Weight: 40,
				Method: http.MethodPost,
				Path:   "/orders",
				Body:   `{"seller_id":{id},"amount_cents":1500}`,
				Headers: map[string]string{
					"Content-Type": "application/json",
				},
				IDs: scenario.IDs(1, 6),
			},
			{
				Weight: 40,
				Method: http.MethodGet,
				Path:   "/sellers/{id}/payouts",
				IDs:    scenario.IDs(1, 6),
			},
			{
				Weight: 20,
				Method: http.MethodGet,
				Path:   "/runs",
			},
		},
	}
}

// New возвращает сценарий.
func New() scenario.Scenario {
	return scenario.Scenario{
		ID:       "double-run",
		Tier:     scenario.TierStandard,
		Title:    "Ночной расчёт прошёл дважды",
		Summary:  "После планового масштабирования сервиса биллинга продавцам начали приходить двойные выплаты за одни и те же заказы. HTTP API отвечает быстро и без ошибок. Найди причину в живой системе и защити периодический расчёт от одновременного запуска на нескольких репликах.",
		Stack:    "Go, PostgreSQL, HTTP, терминал · на задачу до 60 минут",
		Briefing: briefing,
		Debrief:  debrief,
		Hints:    scenario.ParseHints(hintsText),
		FixHow: []string{
			"Исправь код сервиса в редакторе и нажми «Сохранить файл».",
			"Выполни `svc deploy` в терминале, чтобы пересобрать и перезапустить реплики.",
		},
		Alert: scenario.Alert{
			MaxMetric: 5,
			Text:      "Банковский шлюз зафиксировал 5 и больше повторно оплаченных заказов за последние 30 секунд. Ошибок HTTP нет, время ответа в норме. Начни с `svc status`, `svc logs` и таблицы `settlement_runs` в PostgreSQL.",
		},
		Metric: &scenario.Metric{
			Action: "bank-dups",
			Kind:   scenario.MetricCount,
			Title:  "Двойные выплаты",
			Hint:   "Заказы, оплаченные банковским шлюзом повторно за последние 30 секунд",
			Unit:   "шт",
			Alert:  "повторных выплат за 30 с:",
		},
		Load:      trafficLoad(),
		Fault:     &scenario.Fault{After: scaleAfter, Action: "scale-up"},
		Repairs:   repairs,
		Reference: reference,
		Checks: []scenario.Check{
			{Name: "При двух репликах каждый заказ выплачивается ровно один раз", Run: checkTwoReplicas},
			{Name: "Медленный банк и три реплики не дают наложений и не блокируют приём заказов", Run: checkSlowThreeReplicas},
			{Name: "Блокировка освобождается в пуле соединений и переживает отказ реплики", Run: checkPoolAndFailover},
			{Name: "После внезапного падения реплики (SIGKILL) расчёт восстанавливается", Run: checkLeaderCrash},
		},
	}
}
