package slowstock

import "incident-lab/platform/scenario"

const (
	cmdExplain  = `psql -U postgres -d shop -c "EXPLAIN (ANALYZE, BUFFERS) SELECT category, count(*), coalesce(sum(qty), 0) FROM stock GROUP BY category ORDER BY category"`
	cmdStat     = `psql -U postgres -d shop -c "SELECT relname, pg_size_pretty(pg_relation_size(relid)) AS size, n_live_tup, n_dead_tup, autovacuum_count FROM pg_stat_user_tables WHERE relname = 'stock'"`
	cmdVacuum   = `psql -U postgres -d shop -c "VACUUM (VERBOSE) stock"`
	cmdActivity = `psql -U postgres -d shop -c "SELECT pid, usename, application_name, state, backend_xmin, now() - xact_start AS xact_age FROM pg_stat_activity WHERE datname = 'shop' ORDER BY xact_start"`
)

// reference ведёт от симптома к причине теми же командами, что и подсказки.
var reference = []scenario.Step{
	{Title: "Какой адрес тормозит", Cmd: "svc logs", Expect: "/stock/summary"},
	{Title: "Сколько страниц читает запрос", Cmd: cmdExplain, Expect: "Buffers:"},
	{Title: "Размер таблицы и мёртвые строки", Cmd: cmdStat, Expect: "stock"},
	{Title: "Почему вакуум не чистит", Cmd: cmdVacuum, Expect: "dead but not yet removable"},
	{Title: "Кто держит старый xmin", Cmd: cmdActivity, Expect: "bi-exporter"},
}
