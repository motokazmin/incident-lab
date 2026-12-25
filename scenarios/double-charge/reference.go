package doublecharge

import "incident-lab/platform/scenario"

// Эталонный путь: только реальные инструменты дежурного (svc logs, psql под ролью приложения,
// curl и код в /srv/app). Каждая команда дословно присутствует в hints.md.
var reference = []scenario.Step{
	{
		Title:  "Проверить повторы ключей и статусы в логах сервиса",
		Cmd:    `svc logs`,
		Expect: `key=pay-`,
	},
	{
		Title:  "Найти дубли по idempotency_key в таблице payments",
		Cmd:    `psql -U payments -d payments -c "SELECT idempotency_key, count(*), array_agg(charge_id) FROM payments WHERE idempotency_key <> '' GROUP BY idempotency_key HAVING count(*) > 1 ORDER BY count(*) DESC LIMIT 10"`,
		Expect: `pay-burst-`,
	},
	{
		Title:  "Посмотреть таблицы схемы и устройство idempotency_keys",
		Cmd:    `psql -U payments -d payments -c "\d idempotency_keys"`,
		Expect: `idempotency_keys_pkey`,
	},
	{
		Title:  "Воспроизвести гонку двумя одновременными запросами с одним Idempotency-Key",
		Cmd:    `for i in 1 2; do curl -sS -X POST http://127.0.0.1:8080/payments -H 'Idempotency-Key: diag-race-1' -d '{"account_id":1,"customer_id":1,"amount_cents":100}' & done; wait; echo`,
		Expect: `"charge_id"`,
	},
}
