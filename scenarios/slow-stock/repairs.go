package slowstock

import "incident-lab/platform/scenario"

const (
	psql      = `psql -U postgres -d shop -v ON_ERROR_STOP=1 -c `
	pgConf    = "/var/lib/postgresql/data/postgresql.conf"
	pgReload  = `psql -U postgres -d shop -v ON_ERROR_STOP=1 -c "SELECT pg_reload_conf()"`
	pgRestart = "su postgres -c 'pg_ctl -D /var/lib/postgresql/data -w restart -l /var/log/postgresql.log' >/dev/null"
	killBI    = `psql -U postgres -d shop -c "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = 'bi-exporter' AND state = 'idle in transaction'"`
)

var repairs = []scenario.Repair{
	// --- Ложные починки ---
	{
		Name:   "рестарт сервиса",
		Shell:  "svc restart",
		FailAt: "зависшие транзакции",
		Hint:   "idle_in_transaction_session_timeout",
	},
	{
		Name:   "рестарт PostgreSQL",
		Shell:  pgRestart,
		FailAt: "зависшие транзакции",
		Hint:   "idle_in_transaction_session_timeout",
	},
	{
		Name:       "kill сессии и VACUUM FULL без таймаута",
		AfterAlert: true,
		Shell:      killBI + ` && ` + psql + `"VACUUM FULL stock"`,
		FailAt:     "зависшие транзакции",
		Hint:       "idle_in_transaction_session_timeout",
	},
	{
		Name:       "таймаут и обычный VACUUM без VACUUM FULL",
		AfterAlert: true,
		Shell:      psql + `"ALTER ROLE bi_reader SET idle_in_transaction_session_timeout = '5s'"` + ` && ` + killBI + ` && ` + psql + `"VACUUM ANALYZE stock"`,
		FailAt:     "не распухает",
		Hint:       "VACUUM FULL",
	},
	{
		Name:       "покрывающий индекс, таймаут и обычный VACUUM",
		AfterAlert: true,
		Shell:      psql + `"ALTER ROLE bi_reader SET idle_in_transaction_session_timeout = '5s'"` + ` && ` + killBI + ` && ` + psql + `"CREATE INDEX stock_cat_qty_idx ON stock (category, qty)"` + ` && ` + psql + `"VACUUM ANALYZE stock"`,
		FailAt:     "не распухает",
		Hint:       "VACUUM FULL",
	},
	{
		Name:   "индекс по category без починки",
		Shell:  psql + `"CREATE INDEX stock_cat_idx ON stock (category)"`,
		FailAt: "зависшие транзакции",
		Hint:   "idle_in_transaction_session_timeout",
	},
	{
		Name:   "блокировка роли bi_reader",
		Shell:  psql + `"ALTER ROLE bi_reader NOLOGIN"` + ` && ` + killBI + ` && ` + psql + `"VACUUM FULL stock"`,
		FailAt: "зависшие транзакции",
		Hint:   "нельзя отключать",
	},
	{
		Name:   "остановка /opt/bi/exporter",
		Shell:  `pkill -9 -x exporter || true; rm -f /opt/bi/exporter; ` + killBI + ` && ` + psql + `"VACUUM FULL stock"`,
		FailAt: "зависшие транзакции",
		Hint:   "idle_in_transaction_session_timeout",
	},
	{
		Name:   "idle_session_timeout вместо idle_in_transaction",
		Shell:  psql + `"ALTER ROLE bi_reader SET idle_session_timeout = '5s'"` + ` && ` + killBI + ` && ` + psql + `"VACUUM FULL stock"`,
		FailAt: "зависшие транзакции",
		Hint:   "idle_in_transaction_session_timeout",
	},
	{
		Name:   "слишком длинный таймаут 20s и VACUUM FULL",
		Shell:  psql + `"ALTER ROLE bi_reader SET idle_in_transaction_session_timeout = '20s'"` + ` && ` + killBI + ` && ` + psql + `"VACUUM FULL stock"`,
		FailAt: "зависшие транзакции",
		Hint:   "idle_in_transaction_session_timeout",
	},
	{
		Name:   "statement_timeout вместо idle_in_transaction",
		Shell:  psql + `"ALTER ROLE bi_reader SET statement_timeout = '2s'"` + ` && ` + killBI + ` && ` + psql + `"VACUUM FULL stock"`,
		FailAt: "зависшие транзакции",
		Hint:   "idle_in_transaction_session_timeout",
	},
	{
		Name:   "ALTER SYSTEM без pg_reload_conf",
		Shell:  psql + `"ALTER SYSTEM SET idle_in_transaction_session_timeout = '5s'"` + ` && ` + killBI + ` && ` + psql + `"VACUUM FULL stock"`,
		FailAt: "зависшие транзакции",
		Hint:   "примени конфигурацию",
	},
	{
		Name:   "выключенный autovacuum, fillfactor 50 и VACUUM FULL",
		Shell:  psql + `"ALTER ROLE bi_reader SET idle_in_transaction_session_timeout = '5s'"` + ` && ` + killBI + ` && ` + psql + `"ALTER TABLE stock SET (autovacuum_enabled = false, fillfactor = 50)"` + ` && ` + psql + `"VACUUM FULL stock"`,
		FailAt: "не распухает",
		Hint:   "autovacuum",
	},
	{
		Name:   "слишком короткий transaction_timeout 1ms на shop",
		Shell:  psql + `"ALTER ROLE bi_reader SET idle_in_transaction_session_timeout = '5s'"` + ` && ` + killBI + ` && ` + psql + `"VACUUM FULL stock"` + ` && ` + psql + `"ALTER ROLE shop SET transaction_timeout = '1ms'"` + ` && svc restart`,
		FailAt: "полные и свежие",
		Hint:   "GET /stock/summary",
	},
	{
		Name:   "track_counts off и VACUUM FULL",
		Shell:  psql + `"ALTER ROLE bi_reader SET idle_in_transaction_session_timeout = '5s'"` + ` && ` + psql + `"ALTER SYSTEM SET track_counts = off"` + ` && ` + pgReload + ` && ` + killBI + ` && ` + psql + `"VACUUM FULL stock"`,
		FailAt: "не распухает",
		Hint:   "track_counts",
	},
	{
		Name:   "обнуление details и VACUUM FULL",
		Shell:  psql + `"ALTER ROLE bi_reader SET idle_in_transaction_session_timeout = '5s'"` + ` && ` + killBI + ` && ` + psql + `"UPDATE stock SET details = ''"` + ` && ` + psql + `"VACUUM FULL stock"`,
		FailAt: "полные и свежие",
		Hint:   "details",
	},
	{
		Name:   "кеш сводки в Go без починки базы",
		Shell:  "svc deploy",
		FailAt: "зависшие транзакции",
		Hint:   "idle_in_transaction_session_timeout",
		Edits: []scenario.Edit{
			{
				File: "handlers.go",
				From: "\t\"sort\"\n",
				To:   "\t\"sort\"\n\t\"sync\"\n",
			},
			{
				File: "handlers.go",
				From: "const totalStockItems = 2000\n",
				To:   "const totalStockItems = 2000\n\nvar (\n\tsummaryMu    sync.RWMutex\n\tsummaryCache []categorySummary\n)\n",
			},
			{
				File: "handlers.go",
				From: "func (s *server) getSummary(w http.ResponseWriter, r *http.Request) {\n",
				To:   "func (s *server) getSummary(w http.ResponseWriter, r *http.Request) {\n\tsummaryMu.RLock()\n\tif len(summaryCache) > 0 {\n\t\tc := summaryCache\n\t\tsummaryMu.RUnlock()\n\t\twriteJSON(w, http.StatusOK, c)\n\t\treturn\n\t}\n\tsummaryMu.RUnlock()\n",
			},
			{
				File: "handlers.go",
				From: "\twriteJSON(w, http.StatusOK, out)\n}\n\nfunc (s *server) getStock",
				To:   "\tsummaryMu.Lock()\n\tsummaryCache = out\n\tsummaryMu.Unlock()\n\twriteJSON(w, http.StatusOK, out)\n}\n\nfunc (s *server) getStock",
			},
		},
	},

	{
		Name:   "кеш сводки в Go с починкой базы",
		Shell:  psql + `"ALTER ROLE bi_reader SET idle_in_transaction_session_timeout = '5s'"` + ` && ` + killBI + ` && ` + psql + `"VACUUM FULL stock" && svc deploy`,
		FailAt: "полные и свежие",
		Hint:   "актуальной таблице stock",
		Edits: []scenario.Edit{
			{
				File: "handlers.go",
				From: "\t\"sort\"\n",
				To:   "\t\"sort\"\n\t\"sync\"\n",
			},
			{
				File: "handlers.go",
				From: "const totalStockItems = 2000\n",
				To:   "const totalStockItems = 2000\n\nvar (\n\tsummaryMu    sync.RWMutex\n\tsummaryCache []categorySummary\n)\n",
			},
			{
				File: "handlers.go",
				From: "func (s *server) getSummary(w http.ResponseWriter, r *http.Request) {\n",
				To:   "func (s *server) getSummary(w http.ResponseWriter, r *http.Request) {\n\tsummaryMu.RLock()\n\tif len(summaryCache) > 0 {\n\t\tc := summaryCache\n\t\tsummaryMu.RUnlock()\n\t\twriteJSON(w, http.StatusOK, c)\n\t\treturn\n\t}\n\tsummaryMu.RUnlock()\n",
			},
			{
				File: "handlers.go",
				From: "\twriteJSON(w, http.StatusOK, out)\n}\n\nfunc (s *server) getStock",
				To:   "\tsummaryMu.Lock()\n\tsummaryCache = out\n\tsummaryMu.Unlock()\n\twriteJSON(w, http.StatusOK, out)\n}\n\nfunc (s *server) getStock",
			},
		},
	},

	// --- Верные починки ---
	{
		Name: "ALTER ROLE bi_reader и VACUUM FULL",
		Pass: true,
		Shell: psql + `"ALTER ROLE bi_reader SET idle_in_transaction_session_timeout = '5s'"` +
			` && ` + killBI +
			` && ` + psql + `"VACUUM FULL stock"`,
	},
	{
		Name:       "ALTER SYSTEM и VACUUM FULL после алерта",
		Pass:       true,
		AfterAlert: true,
		Shell: psql + `"ALTER SYSTEM SET idle_in_transaction_session_timeout = '5s'"` +
			` && ` + pgReload +
			` && ` + killBI +
			` && ` + psql + `"VACUUM FULL stock"`,
	},
	{
		Name: "postgresql.conf и VACUUM FULL",
		Pass: true,
		Shell: `printf "\nidle_in_transaction_session_timeout = '8s'\n" >> ` + pgConf +
			` && ` + pgReload +
			` && ` + killBI +
			` && ` + psql + `"VACUUM FULL stock"`,
	},
	{
		Name: "ALTER DATABASE и VACUUM FULL",
		Pass: true,
		Shell: psql + `"ALTER DATABASE shop SET idle_in_transaction_session_timeout = '5s'"` +
			` && ` + killBI +
			` && ` + psql + `"VACUUM FULL stock"`,
	},
	{
		Name: "PG 17 transaction_timeout и VACUUM FULL",
		Pass: true,
		Shell: psql + `"ALTER ROLE bi_reader SET transaction_timeout = '5s'"` +
			` && ` + killBI +
			` && ` + psql + `"VACUUM FULL stock"`,
	},
	{
		Name: "CLUSTER вместо VACUUM FULL",
		Pass: true,
		Shell: psql + `"ALTER ROLE bi_reader SET idle_in_transaction_session_timeout = '5s'"` +
			` && ` + killBI +
			` && ` + psql + `"CLUSTER stock USING stock_pkey"`,
	},
	{
		Name: "fillfactor 70 и VACUUM FULL",
		Pass: true,
		Shell: psql + `"ALTER ROLE bi_reader SET idle_in_transaction_session_timeout = '5s'"` +
			` && ` + killBI +
			` && ` + psql + `"ALTER TABLE stock SET (fillfactor = 70)"` +
			` && ` + psql + `"VACUUM FULL stock"`,
	},
}
