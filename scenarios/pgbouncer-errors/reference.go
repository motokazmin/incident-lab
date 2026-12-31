package pgbouncererrors

import "incident-lab/platform/scenario"

// Эталонный путь: команды из подсказок, которые должны сработать на сломанном стенде.
var reference = []scenario.Step{
	{
		Title:  "Ошибки в логах сервиса shop",
		Cmd:    `grep -B 1 "status=500" /var/log/shop.log | tail -n 15`,
		Expect: "prepared statement",
	},
	{
		Title:  "Ошибки в журнале PostgreSQL",
		Cmd:    `grep "prepared statement" /var/log/postgresql.log | tail -n 10`,
		Expect: "prepared statement",
	},
	{
		Title:  "Лимит соединений в PostgreSQL",
		Cmd:    `psql -X -h 127.0.0.1 -p 5432 -U postgres -d shop -c "SHOW max_connections;"`,
		Expect: "30",
	},
	{
		Title:  "Состояние пула PgBouncer (режим и число клиентов)",
		Cmd:    `psql -X -h 127.0.0.1 -p 6432 -U postgres pgbouncer -c "SHOW POOLS;"`,
		Expect: "transaction",
	},
	{
		Title:  "Версия и параметры подготовленных выражений в PgBouncer",
		Cmd:    `psql -X -h 127.0.0.1 -p 6432 -U postgres pgbouncer -c "SHOW VERSION;" -c "SHOW CONFIG;" | grep -E "PgBouncer|max_prepared_statements|pool_mode"`,
		Expect: "max_prepared_statements",
	},
}
