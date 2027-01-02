package doublerun

import "incident-lab/platform/scenario"

var reference = []scenario.Step{
	{
		Title:  "Проверить запущенные процессы сервиса",
		Cmd:    "svc status",
		Expect: "/srv/app/bin/billing",
	},
	{
		Title:  "Посмотреть журнал расчётов",
		Cmd:    "grep 'settlement start' /var/log/billing.log | tail -n 10",
		Expect: "instance=billing-2",
	},
	{
		Title:  "Сверить последние расчётные циклы в PostgreSQL",
		Cmd:    `psql -U billing -d billing -c "SELECT id, instance_id, orders_count, total_cents, to_char(started_at, 'HH24:MI:SS.MS') AS started FROM settlement_runs ORDER BY id DESC LIMIT 8;"`,
		Expect: "billing-2",
	},
	{
		Title:  "Посмотреть активные подключения к базе",
		Cmd:    `psql -U billing -d billing -c "SELECT client_addr, count(*) FROM pg_stat_activity WHERE datname = 'billing' GROUP BY client_addr ORDER BY client_addr;"`,
		Expect: "10.20.2.2",
	},
	{
		Title:  "Проверить защиту от повторного запуска в коде",
		Cmd:    "grep -n 'settleMu' /srv/app/settlement.go",
		Expect: "TryLock",
	},
}
