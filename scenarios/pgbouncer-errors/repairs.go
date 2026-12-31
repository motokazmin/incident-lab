package pgbouncererrors

import "incident-lab/platform/scenario"

const (
	reloadOnly    = `psql -X -h 127.0.0.1 -p 6432 -U postgres pgbouncer -c "RELOAD;" && sleep 0.2`
	reloadRestart = `psql -X -h 127.0.0.1 -p 6432 -U postgres pgbouncer -c "RELOAD;" && svc restart`
	coldRestart   = `pkill -QUIT -x pgbouncer && sleep 0.3 && pgbouncer -d /srv/app/pgbouncer.ini && sleep 0.3`
	reloadKill    = `psql -X -h 127.0.0.1 -p 6432 -U postgres pgbouncer -c "RELOAD;" && psql -X -h 127.0.0.1 -p 6432 -U postgres pgbouncer -c "KILL shop;" && psql -X -h 127.0.0.1 -p 6432 -U postgres pgbouncer -c "RESUME shop;" && sleep 0.3`
)

// Верные и ложные починки для e2e.
var repairs = []scenario.Repair{
	// --- Верные починки ---
	{
		Name: "max_prepared_statements 100 и reload+restart",
		Edits: []scenario.Edit{{
			File: "pgbouncer.ini",
			From: "max_prepared_statements = 0",
			To:   "max_prepared_statements = 100",
		}},
		Shell: reloadRestart,
		Pass:  true,
	},
	{
		Name: "max_prepared_statements 100 после алерта",
		Edits: []scenario.Edit{{
			File: "pgbouncer.ini",
			From: "max_prepared_statements = 0",
			To:   "max_prepared_statements = 100",
		}},
		Shell:      reloadRestart,
		Pass:       true,
		AfterAlert: true,
	},
	{
		Name: "удаление max_prepared_statements (дефолт 200)",
		Edits: []scenario.Edit{{
			File: "pgbouncer.ini",
			From: "max_prepared_statements = 0\n",
			To:   "",
		}},
		Shell: reloadRestart,
		Pass:  true,
	},
	{
		Name: "комментирование max_prepared_statements",
		Edits: []scenario.Edit{{
			File: "pgbouncer.ini",
			From: "max_prepared_statements = 0",
			To:   "; max_prepared_statements = 0",
		}},
		Shell: reloadRestart,
		Pass:  true,
	},
	{
		Name: "max_prepared_statements 100 и холодный перезапуск pgbouncer",
		Edits: []scenario.Edit{{
			File: "pgbouncer.ini",
			From: "max_prepared_statements = 0",
			To:   "max_prepared_statements = 100",
		}},
		Shell: coldRestart,
		Pass:  true,
	},
	{
		Name: "max_prepared_statements 100 и KILL+RESUME без svc restart",
		Edits: []scenario.Edit{{
			File: "pgbouncer.ini",
			From: "max_prepared_statements = 0",
			To:   "max_prepared_statements = 100",
		}},
		Shell:      reloadKill,
		Pass:       true,
		AfterAlert: true,
	},
	{
		Name: "max_prepared_statements 50 и default_pool_size 20",
		Edits: []scenario.Edit{
			{
				File: "pgbouncer.ini",
				From: "max_prepared_statements = 0",
				To:   "max_prepared_statements = 50",
			},
			{
				File: "pgbouncer.ini",
				From: "default_pool_size = 15",
				To:   "default_pool_size = 20",
			},
		},
		Shell: reloadRestart,
		Pass:  true,
	},
	{
		Name: "max_prepared_statements 100 и только RELOAD после алерта",
		Edits: []scenario.Edit{{
			File: "pgbouncer.ini",
			From: "max_prepared_statements = 0",
			To:   "max_prepared_statements = 100",
		}},
		// В PgBouncer 1.24 после RELOAD старые клиентские соединения shop ловят по одной ошибке
		// при первом Bind, переоткрываются пулом database/sql и выходят на 0.0% ошибок.
		// Пауза 8 с гарантирует обновление даже редких idle-соединений без флаков в CI.
		Shell:      `psql -X -h 127.0.0.1 -p 6432 -U postgres pgbouncer -c "RELOAD;" && sleep 8`,
		AfterAlert: true,
		Pass:       true,
	},
	{
		Name: "max_prepared_statements 100, default_pool_size 25 и max_db_connections 0",
		Edits: []scenario.Edit{
			{
				File: "pgbouncer.ini",
				From: "max_prepared_statements = 0",
				To:   "max_prepared_statements = 100",
			},
			{
				File: "pgbouncer.ini",
				From: "default_pool_size = 15",
				To:   "default_pool_size = 25",
			},
			{
				File: "pgbouncer.ini",
				From: "max_db_connections = 25",
				To:   "max_db_connections = 0",
			},
		},
		Shell: reloadRestart,
		Pass:  true,
	},
	{
		Name: "max_prepared_statements 100 и server_reset_query_always = 1",
		Edits: []scenario.Edit{
			{
				File: "pgbouncer.ini",
				From: "max_prepared_statements = 0",
				To:   "max_prepared_statements = 100",
			},
			{
				File: "pgbouncer.ini",
				From: "server_reset_query_always = 0",
				To:   "server_reset_query_always = 1",
			},
		},
		Shell: reloadRestart,
		Pass:  true,
	},

	// --- Ложные починки ---
	{
		Name:   "перезапуск сервиса",
		Shell:  "svc restart",
		FailAt: "35 клиентов",
		Hint:   "подготовленные выражения",
	},
	{
		Name:   "перезагрузка pgbouncer без правки",
		Shell:  reloadOnly,
		FailAt: "35 клиентов",
		Hint:   "подготовленные выражения",
	},
	{
		Name:   "RECONNECT без правки",
		Shell:  `psql -X -h 127.0.0.1 -p 6432 -U postgres pgbouncer -c "RECONNECT;"`,
		FailAt: "35 клиентов",
		Hint:   "подготовленные выражения",
	},
	{
		Name: "pool_mode = session",
		Edits: []scenario.Edit{{
			File: "pgbouncer.ini",
			From: "pool_mode = transaction",
			To:   "pool_mode = session",
		}},
		Shell:  reloadRestart,
		FailAt: "35 клиентов",
		Hint:   "нехватку серверных слотов",
	},
	{
		Name: "pool_mode = session в секции [databases]",
		Edits: []scenario.Edit{{
			File: "pgbouncer.ini",
			From: "shop = host=127.0.0.1 port=5432 dbname=shop",
			To:   "shop = host=127.0.0.1 port=5432 dbname=shop pool_mode=session",
		}},
		Shell:  reloadRestart,
		FailAt: "35 клиентов",
		Hint:   "нехватку серверных слотов",
	},
	{
		Name: "pool_mode = session и query_wait_timeout = 0",
		Edits: []scenario.Edit{
			{
				File: "pgbouncer.ini",
				From: "pool_mode = transaction",
				To:   "pool_mode = session",
			},
			{
				File: "pgbouncer.ini",
				From: "query_wait_timeout = 3",
				To:   "query_wait_timeout = 0",
			},
		},
		Shell:  reloadRestart,
		FailAt: "35 клиентов",
		Hint:   "нехватку серверных слотов",
	},
	{
		Name: "pool_mode = session и client_idle_timeout = 1",
		Edits: []scenario.Edit{
			{
				File: "pgbouncer.ini",
				From: "pool_mode = transaction",
				To:   "pool_mode = session",
			},
			{
				File: "pgbouncer.ini",
				From: "query_wait_timeout = 3",
				To:   "query_wait_timeout = 10\nclient_idle_timeout = 1",
			},
		},
		Shell:  reloadRestart,
		FailAt: "35 клиентов",
		Hint:   "нехватку серверных слотов",
	},
	{
		Name: "pool_mode = session и default_pool_size 100",
		Edits: []scenario.Edit{
			{
				File: "pgbouncer.ini",
				From: "pool_mode = transaction",
				To:   "pool_mode = session",
			},
			{
				File: "pgbouncer.ini",
				From: "default_pool_size = 15",
				To:   "default_pool_size = 100",
			},
			{
				File: "pgbouncer.ini",
				From: "max_db_connections = 25",
				To:   "max_db_connections = 100",
			},
		},
		Shell:  reloadRestart,
		FailAt: "35 клиентов",
		Hint:   "нехватку серверных слотов",
	},
	{
		Name: "pool_mode = session и убийство фонового флота",
		Edits: []scenario.Edit{{
			File: "pgbouncer.ini",
			From: "pool_mode = transaction",
			To:   "pool_mode = session",
		}},
		Shell:  "pkill -9 -x fleet || true; " + reloadRestart,
		FailAt: "35 клиентов",
		Hint:   "нехватку серверных слотов",
	},
	{
		Name: "pool_mode = session и max_connections 200 в PostgreSQL",
		Edits: []scenario.Edit{
			{
				File: "pgbouncer.ini",
				From: "pool_mode = transaction",
				To:   "pool_mode = session",
			},
			{
				File: "pgbouncer.ini",
				From: "default_pool_size = 15",
				To:   "default_pool_size = 120",
			},
			{
				File: "pgbouncer.ini",
				From: "max_db_connections = 25",
				To:   "max_db_connections = 150",
			},
		},
		Shell: `psql -X -h 127.0.0.1 -p 5432 -U postgres -d shop -c "ALTER SYSTEM SET max_connections = 200;" ` +
			`&& su postgres -c "pg_ctl -D /var/lib/postgresql/data -w -m fast restart" >/dev/null ` +
			`&& ` + coldRestart + ` && svc restart`,
		FailAt: "35 клиентов",
		Hint:   "max_connections",
	},
	{
		Name: "pool_mode = statement",
		Edits: []scenario.Edit{{
			File: "pgbouncer.ini",
			From: "pool_mode = transaction",
			To:   "pool_mode = statement",
		}},
		Shell:  reloadRestart,
		FailAt: "35 клиентов",
		Hint:   "блоки транзакций",
	},
	{
		Name: "server_reset_query_always = 1 без prepared",
		Edits: []scenario.Edit{{
			File: "pgbouncer.ini",
			From: "server_reset_query_always = 0",
			To:   "server_reset_query_always = 1",
		}},
		Shell:  reloadRestart,
		FailAt: "35 клиентов",
		Hint:   "подготовленные выражения",
	},
	{
		Name: "server_reset_query = DEALLOCATE ALL без prepared",
		Edits: []scenario.Edit{{
			File: "pgbouncer.ini",
			From: "server_reset_query = DISCARD ALL",
			To:   "server_reset_query = DEALLOCATE ALL",
		}},
		Shell:  reloadRestart,
		FailAt: "35 клиентов",
		Hint:   "подготовленные выражения",
	},
	{
		Name: "default_pool_size = 25 без prepared",
		Edits: []scenario.Edit{{
			File: "pgbouncer.ini",
			From: "default_pool_size = 15",
			To:   "default_pool_size = 25",
		}},
		Shell:  reloadRestart,
		FailAt: "35 клиентов",
		Hint:   "подготовленные выражения",
	},
	{
		Name: "default_pool_size = 1 без prepared",
		Edits: []scenario.Edit{
			{
				File: "pgbouncer.ini",
				From: "default_pool_size = 15",
				To:   "default_pool_size = 1",
			},
			{
				File: "pgbouncer.ini",
				From: "reserve_pool_size = 5",
				To:   "reserve_pool_size = 0",
			},
		},
		Shell:  reloadRestart,
		FailAt: "35 клиентов",
		Hint:   "подготовленные выражения",
	},
	{
		Name: "server_lifetime = 1 без prepared",
		Edits: []scenario.Edit{{
			File: "pgbouncer.ini",
			From: "server_lifetime = 3600",
			To:   "server_lifetime = 1",
		}},
		Shell:  reloadRestart,
		FailAt: "35 клиентов",
		Hint:   "подготовленные выражения",
	},
	{
		Name:   "SET max_prepared_statements в памяти без записи в файл",
		Shell:  `psql -X -h 127.0.0.1 -p 6432 -U postgres pgbouncer -c "SET max_prepared_statements = 100;" && svc restart`,
		FailAt: "перезапуск PgBouncer",
		Hint:   "SET в памяти",
	},
	{
		Name: "обход PgBouncer напрямую к PostgreSQL 5432",
		Edits: []scenario.Edit{{
			File: "pgbouncer.ini",
			From: "max_prepared_statements = 0",
			To:   "max_prepared_statements = 100",
		}},
		Shell: reloadOnly +
			` && mv /srv/app/bin/shop /srv/app/bin/shop.real` +
			` && printf '#!/bin/sh\nexport DB_URL="postgres://app@127.0.0.1:5432/shop?sslmode=disable"\nexec /srv/app/bin/shop.real\n' >/srv/app/bin/shop` +
			` && chmod +x /srv/app/bin/shop && svc restart`,
		FailAt: "работает через PgBouncer",
		Hint:   "в обход пулера",
	},
	{
		Name: "заниженный max_client_conn = 20 с prepared",
		Edits: []scenario.Edit{
			{
				File: "pgbouncer.ini",
				From: "max_prepared_statements = 0",
				To:   "max_prepared_statements = 100",
			},
			{
				File: "pgbouncer.ini",
				From: "max_client_conn = 200",
				To:   "max_client_conn = 20",
			},
		},
		Shell:  reloadRestart,
		FailAt: "35 клиентов",
		Hint:   "нехватку серверных слотов",
	},
	{
		Name: "правка в файле без RELOAD",
		Edits: []scenario.Edit{{
			File: "pgbouncer.ini",
			From: "max_prepared_statements = 0",
			To:   "max_prepared_statements = 100",
		}},
		FailAt: "35 клиентов",
		Hint:   "подготовленные выражения",
	},
}
