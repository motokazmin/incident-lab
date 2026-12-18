// Package wontrecover — инцидент «после короткого сбоя сервис не встаёт»: после
// 3,5-секундного подвисания сервиса доставки агрессивные повторы без backoff и jitter
// удерживают зависимость в перегрузке (шторм повторов, метастабильный отказ).
package wontrecover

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
	baseRate   = 24
	faultAfter = 35 * time.Second
)

func trafficLoad(rate int) scenario.LoadProfile {
	return trafficLoadZones(rate, scenario.IDs(1, 10))
}

func trafficLoadZones(rate int, zones []int) scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: rate,
		Requests: []scenario.Request{
			{Weight: 4, Method: http.MethodGet, Path: "/shipping/quote?zone={id}&weight=2", IDs: zones},
			{Weight: 4, Method: http.MethodGet, Path: "/shipping/quote?zone={id}&weight=5", IDs: zones},
			{Weight: 2, Method: http.MethodGet, Path: "/shipping/quote?zone={id}&weight=8", IDs: zones},
		},
	}
}

// New возвращает сценарий.
func New() scenario.Scenario {
	return scenario.Scenario{
		ID:       "wont-recover",
		Tier:     scenario.TierStandard,
		Title:    "После короткого сбоя сервис не встаёт",
		Summary:  "В сервисе доставки случилось кратковременное подвисание на несколько секунд, но после его окончания расчёт доставки на витрине так и не восстановился. Найди причину и исправь сервис так, чтобы он сам возвращался в строй и при этом скрывал единичные сбои.",
		Stack:    "Go, HTTP, терминал · на задачу до 60 минут",
		Briefing: briefing,
		Debrief:  debrief,
		Hints:    scenario.ParseHints(hintsText),
		FixHow: []string{
			"Исправь код в редакторе и нажми «Сохранить файл».",
			"Сети в песочнице нет: доступна только стандартная библиотека Go.",
			"Выполни `svc deploy` в терминале, иначе сервис останется на старом коде.",
		},
		Alert: scenario.Alert{
			MinErrorRate: 0.20,
			Text:         "Больше 20% запросов расчёта доставки заканчиваются ошибкой и график не восстанавливается. Начни с `svc status` и `svc logs` в терминале.",
		},
		Load:      trafficLoad(baseRate),
		Fault:     &scenario.Fault{After: faultAfter, Action: "delivery-stall-3500"},
		Repairs:   repairs,
		Reference: reference,
		Checks: []scenario.Check{
			{Name: "В штатном режиме расчёт доставки быстрый и без ошибок", Run: checkBaseline},
			{Name: "После короткого сбоя сервис восстанавливается сам", Run: checkRecovery},
			{Name: "Единичные сбои доставки скрываются повторами", Run: checkTransient},
			{Name: "Витрина отдаёт актуальные тарифы доставки", Run: checkFunctional},
			{Name: "Починка переживает перезапуск сервиса", Run: checkDurable},
		},
	}
}
