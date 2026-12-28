// Package sharedratelimit — инцидент «лимит запросов в Nginx режет всех сразу из-за ненастроенных доверенных прокси».
package sharedratelimit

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
	// Тихая фаза (0..25 с): 8 req/s от честных клиентов ниже rate=10r/s — график ровный и зелёный.
	quietRate = 8
	quietTime = 25 * time.Second

	// Пиковая фаза (с 25-й с): 30 req/s честных клиентов + 20 req/s скрапера с одного IP.
	// Запросы скрапера ожидают 429/503: до починки честные массово получают 429 (~48% ошибок),
	// после верной починки честные получают 200 OK, а скрапер отбивается ожидаемым 429 — график падает до 0%.
	peakRate = 50

	honestPhaseRate   = 40
	honestPhaseTime   = 5 * time.Second
	botCheckHonestRPS = 30
	botCheckBotRPS    = 160
	botCheckTime      = 9 * time.Second
	restartHonestRPS  = 30
	restartBotRPS     = 150
	restartCheckTime  = 5 * time.Second

	maxErrorRate   = 0.005
	maxVerifyP95   = 150 * time.Millisecond
	minBotLimitPct = 0.55
	maxBotOKPct    = 0.40

	browserUA = "Mozilla/5.0 (X11; Linux x86_64) ShopApp/1.0"
)

func quietLoad() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: quietRate,
		Requests: []scenario.Request{
			{
				Weight: 3,
				Method: http.MethodGet,
				Path:   "/search?q=item-{seq}",
				Headers: map[string]string{
					"X-Forwarded-For": "203.0.113.{id}, 10.10.0.10",
					"User-Agent":      browserUA,
				},
				IDs: scenario.IDs(10, 49),
			},
			{
				Weight: 3,
				Method: http.MethodGet,
				Path:   "/search?q=item-{seq}",
				Headers: map[string]string{
					"X-Forwarded-For": "198.51.100.{id}, 10.10.0.11",
					"User-Agent":      browserUA,
				},
				IDs: scenario.IDs(10, 49),
			},
			{
				Weight: 2,
				Method: http.MethodGet,
				Path:   "/products/{id}",
				Headers: map[string]string{
					"X-Forwarded-For": "203.0.113.{id}, 10.10.0.10",
					"User-Agent":      browserUA,
				},
				IDs: scenario.IDs(10, 49),
			},
		},
	}
}

func peakLoad() scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: peakRate,
		Requests: []scenario.Request{
			{
				Weight: 15,
				Method: http.MethodGet,
				Path:   "/search?q=item-{seq}",
				Headers: map[string]string{
					"X-Forwarded-For": "203.0.113.{id}, 10.10.0.10",
					"User-Agent":      browserUA,
				},
				IDs: scenario.IDs(10, 49),
			},
			{
				Weight: 10,
				Method: http.MethodGet,
				Path:   "/search?q=item-{seq}",
				Headers: map[string]string{
					"X-Forwarded-For": "198.51.100.{id}, 10.10.0.11",
					"User-Agent":      browserUA,
				},
				IDs: scenario.IDs(10, 49),
			},
			{
				Weight: 5,
				Method: http.MethodGet,
				Path:   "/products/{id}",
				Headers: map[string]string{
					"X-Forwarded-For": "203.0.113.{id}, 10.10.0.10",
					"User-Agent":      browserUA,
				},
				IDs: scenario.IDs(10, 49),
			},
			{
				Weight: 14,
				Method: http.MethodGet,
				Path:   "/search?q=item-{seq}",
				Headers: map[string]string{
					"X-Forwarded-For": "198.51.100.77, 10.10.0.10",
					"User-Agent":      browserUA,
				},
				Expected: []int{http.StatusTooManyRequests, http.StatusServiceUnavailable},
			},
			{
				Weight: 6,
				Method: http.MethodGet,
				Path:   "/search?q=item-{seq}",
				Headers: map[string]string{
					"X-Forwarded-For": "192.0.2.{id}, 198.51.100.77, 10.10.0.11",
					"User-Agent":      browserUA,
				},
				IDs:      scenario.IDs(1, 200),
				Expected: []int{http.StatusTooManyRequests, http.StatusServiceUnavailable},
			},
		},
	}
}

// New возвращает сценарий.
func New() scenario.Scenario {
	return scenario.Scenario{
		ID:       "shared-rate-limit",
		Title:    "Лимит запросов режет всех сразу",
		Summary:  "После включения ограничения частоты запросов на прокси обычные пользователи начали массово получать 429 Too Many Requests. Найди причину и настрой прокси так, чтобы честные клиенты не страдали, а агрессивный парсер оставался под ограничением.",
		Stack:    "Nginx, терминал (без правки кода сервиса) · на задачу до 60 минут",
		Tier:     scenario.TierSmall,
		Briefing: briefing,
		Debrief:  debrief,
		Hints:    scenario.ParseHints(hintsText),
		FixHow: []string{
			"Редактируй `site.conf` в редакторе справа (в системе это `/srv/app/site.conf`, он подключён из `/etc/nginx/nginx.conf`) и сохрани `Ctrl+S`.",
			"Проверь конфиг и примени его в терминале: `nginx -t && nginx -s reload`.",
			"Код бэкенда `shop` в этом сюжете править и пересобирать не нужно.",
		},
		Alert: scenario.Alert{
			MinErrorRate: 0.15,
			Text:         "Доля ошибок для пользователей выше 15%. Посмотри `svc logs` и логи Nginx в `/var/log/nginx/`.",
		},
		Load:      quietLoad(),
		Rise:      &scenario.Rise{After: quietTime, Load: peakLoad()},
		Repairs:   repairs,
		Reference: reference,
		Checks: []scenario.Check{
			{Name: "Сервис отдаёт живые данные, а не заглушку", Run: checkContract},
			{Name: "Честные пользователи не попадают под общий лимит", Run: checkHonestClients},
			{Name: "Лимит сдерживает агрессивного клиента даже при подмене X-Forwarded-For", Run: checkBotAndSpoofing},
			{Name: "Починка переживает перезапуск Nginx и сервиса", Run: checkRestart},
		},
	}
}
