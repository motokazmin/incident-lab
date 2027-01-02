// Package fiveseconddelay — инцидент «каждый запрос медленнее на 5 секунд из-за недоступного первого DNS-сервера».
package fiveseconddelay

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
	// Тихая фаза (0..25 с): оба DNS отвечают за <1 мс, график зелёный (0.0% ошибок, p95 ~2–5 мс).
	// На 25-й с Fault переводит первый nameserver (10.10.0.53) в режим молчаливого отбрасывания пакетов:
	// каждый запрос shop к pricing.svc.internal ждёт 5 с перед переключением на 127.0.0.53,
	// а входной шлюз нагрузки с таймаутом 1,5 с начинает массово фиксировать отказы.
	bgRate    = 8
	faultTime = 25 * time.Second

	verifyRate       = 20
	verifyLoadTime   = 8 * time.Second
	restartLoadTime  = 5 * time.Second
	rotateTTLWait    = 1200 * time.Millisecond
	maxErrorRate     = 0.005
	maxVerifyP95     = 150 * time.Millisecond
)

func backgroundLoad() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: bgRate,
		Requests: []scenario.Request{
			{Weight: 3, Method: http.MethodGet, Path: "/products/{id}", IDs: scenario.IDs(1, 50)},
			{
				Weight: 1,
				Method: http.MethodPost,
				Path:   "/orders",
				Body:   `{"product_id": {id}, "qty": 1}`,
				IDs:    scenario.IDs(1, 50),
			},
		},
	}
}

func verifyLoad() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: verifyRate,
		Requests: []scenario.Request{
			{Weight: 3, Method: http.MethodGet, Path: "/products/{id}", IDs: scenario.IDs(1, 100)},
			{
				Weight: 1,
				Method: http.MethodPost,
				Path:   "/orders",
				Body:   `{"product_id": {id}, "qty": 2}`,
				IDs:    scenario.IDs(1, 100),
			},
		},
	}
}

// New возвращает сценарий.
func New() scenario.Scenario {
	return scenario.Scenario{
		ID:       "five-second-delay",
		Title:    "Каждый запрос медленнее на 5 секунд",
		Summary:  "Входной шлюз магазина внезапно начал массово отбивать запросы по таймауту 1,5 с, хотя сам сервис не падает и при прямом обращении отвечает 200 OK — но ровно на 5 секунд медленнее нормы. Найди, на какой стадии теряются 5 секунд, и верни нормальное время ответа.",
		Stack:    "Linux, системные утилиты (curl, dig, tcpdump, ss), терминал (без правки кода сервиса) · на задачу до 60 минут",
		Tier:     scenario.TierSmall,
		Briefing: briefing,
		Debrief:  debrief,
		Hints:    scenario.ParseHints(hintsText),
		FixHow: []string{
			"Редактируй системный конфиг в редакторе справа (файл подключён на свой системный путь в `/etc/`) и сохрани `Ctrl+S` — или правь файл напрямую в терминале.",
			"Сервис подхватит изменения сам в течение 5 секунд, либо примени их сразу: `svc restart`.",
			"Код сервиса `shop` в этом сюжете править и пересобирать не нужно.",
		},
		Alert: scenario.Alert{
			MinErrorRate: 0.65,
			Text:         "Клиенты массово отваливаются по таймауту шлюза (1,5 с). Посмотри `svc logs` и замерь прямой запрос к `http://127.0.0.1:8080/products/1`.",
		},
		Load:      backgroundLoad(),
		Fault:     &scenario.Fault{After: faultTime, Action: "fault-legacy-dns"},
		Repairs:   repairs,
		Reference: reference,
		Checks: []scenario.Check{
			{Name: "Внешний сбой сохраняется, а сервис отдаёт живые цены без задержки", Run: checkContractAndFault},
			{Name: "Нагрузка проходит быстро и без обращений к недоступному DNS", Run: checkLoad},
			{Name: "Смена IP зависимости в DNS подхватывается без ошибок", Run: checkRotateDNS},
			{Name: "Починка переживает перезапуск сервиса и повторную смену IP", Run: checkRestart},
		},
	}
}
