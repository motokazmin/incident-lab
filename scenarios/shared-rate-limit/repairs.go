package sharedratelimit

import "incident-lab/platform/scenario"

const reloadNginx = `nginx -t && nginx -s reload && sleep 0.3`

// Верные и ложные починки для e2e.
var repairs = []scenario.Repair{
	// --- Верные починки ---
	{
		Name: "realip в server",
		Edits: []scenario.Edit{{
			File: "site.conf",
			From: "    server_name _;\n",
			To: "    server_name _;\n\n" +
				"    set_real_ip_from 127.0.0.1;\n" +
				"    set_real_ip_from 10.10.0.0/24;\n" +
				"    real_ip_header X-Forwarded-For;\n" +
				"    real_ip_recursive on;\n",
		}},
		Shell: reloadNginx,
		Pass:  true,
	},
	{
		Name: "realip после алерта",
		Edits: []scenario.Edit{{
			File: "site.conf",
			From: "    server_name _;\n",
			To: "    server_name _;\n\n" +
				"    set_real_ip_from 127.0.0.1;\n" +
				"    set_real_ip_from 10.10.0.0/24;\n" +
				"    real_ip_header X-Forwarded-For;\n" +
				"    real_ip_recursive on;\n",
		}},
		Shell:      reloadNginx,
		Pass:       true,
		AfterAlert: true,
	},
	{
		Name: "realip в http с 10.0.0.0/8",
		Edits: []scenario.Edit{{
			File: "site.conf",
			From: "limit_req_zone $binary_remote_addr zone=api:10m rate=10r/s;\n",
			To: "set_real_ip_from 127.0.0.0/8;\n" +
				"set_real_ip_from 10.0.0.0/8;\n" +
				"real_ip_header X-Forwarded-For;\n" +
				"real_ip_recursive on;\n\n" +
				"limit_req_zone $binary_remote_addr zone=api:10m rate=10r/s;\n",
		}},
		Shell: reloadNginx,
		Pass:  true,
	},
	{
		Name: "map с правым IP без realip",
		Edits: []scenario.Edit{
			{
				File: "site.conf",
				From: "limit_req_zone $binary_remote_addr zone=api:10m rate=10r/s;\n",
				To: "map $http_x_forwarded_for $client_ip {\n" +
					"    default $binary_remote_addr;\n" +
					"    \"~*(?:^|,\\s*)([^,\\s]+)(?:,\\s*10\\.10\\.0\\.\\d+)+$\" $1;\n" +
					"}\n\n" +
					// В Nginx смена ключа существующей shm-зоны отклоняется на reload:
					// меняем имя зоны на api_client, как в проде без простоя.
					"limit_req_zone $client_ip zone=api_client:10m rate=10r/s;\n",
			},
			{
				File: "site.conf",
				From: "limit_req zone=api burst=20 nodelay;",
				To:   "limit_req zone=api_client burst=20 nodelay;",
			},
		},
		Shell: reloadNginx,
		Pass:  true,
	},
	{
		Name: "realip с delay и rate 20r/s",
		Edits: []scenario.Edit{
			{
				File: "site.conf",
				From: "limit_req_zone $binary_remote_addr zone=api:10m rate=10r/s;\n",
				To:   "limit_req_zone $binary_remote_addr zone=api:10m rate=20r/s;\n",
			},
			{
				File: "site.conf",
				From: "    server_name _;\n",
				To: "    server_name _;\n\n" +
					"    set_real_ip_from 127.0.0.1;\n" +
					"    set_real_ip_from 10.10.0.0/24;\n" +
					"    real_ip_header X-Forwarded-For;\n" +
					"    real_ip_recursive on;\n",
			},
			{
				File: "site.conf",
				From: "        limit_req zone=api burst=20 nodelay;\n",
				To:   "        limit_req zone=api burst=25 delay=10;\n",
			},
		},
		Shell: reloadNginx,
		Pass:  true,
	},
	{
		Name: "realip со статусом 503",
		Edits: []scenario.Edit{
			{
				File: "site.conf",
				From: "    server_name _;\n",
				To: "    server_name _;\n\n" +
					"    set_real_ip_from 127.0.0.1;\n" +
					"    set_real_ip_from 10.10.0.0/24;\n" +
					"    real_ip_header X-Forwarded-For;\n" +
					"    real_ip_recursive on;\n",
			},
			{
				File: "site.conf",
				From: "        limit_req_status 429;\n",
				To:   "",
			},
		},
		Shell: reloadNginx,
		Pass:  true,
	},
	{
		Name: "realip без nodelay",
		Edits: []scenario.Edit{
			{
				File: "site.conf",
				From: "    server_name _;\n",
				To: "    server_name _;\n\n" +
					"    set_real_ip_from 127.0.0.1;\n" +
					"    set_real_ip_from 10.10.0.0/24;\n" +
					"    real_ip_header X-Forwarded-For;\n" +
					"    real_ip_recursive on;\n",
			},
			{
				File: "site.conf",
				From: "        limit_req zone=api burst=20 nodelay;\n",
				To:   "        limit_req zone=api burst=20;\n",
			},
		},
		Shell: reloadNginx,
		Pass:  true,
	},
	{
		Name: "realip в location",
		Edits: []scenario.Edit{{
			File: "site.conf",
			From: "    location / {\n",
			To: "    location / {\n" +
				"        set_real_ip_from 127.0.0.1;\n" +
				"        set_real_ip_from 10.10.0.0/24;\n" +
				"        real_ip_header X-Forwarded-For;\n" +
				"        real_ip_recursive on;\n\n",
		}},
		Shell: reloadNginx,
		Pass:  true,
	},

	// --- Ложные починки ---
	{
		Name:   "перезапуск сервиса",
		Shell:  "svc restart",
		FailAt: "Честные пользователи",
		Hint:   "одну корзину",
	},
	{
		Name:   "перезагрузка nginx",
		Shell:  reloadNginx,
		FailAt: "Честные пользователи",
		Hint:   "одну корзину",
	},
	{
		Name: "отключить limit_req",
		Edits: []scenario.Edit{{
			File: "site.conf",
			From: "        limit_req zone=api burst=20 nodelay;\n",
			To:   "        # limit_req zone=api burst=20 nodelay;\n",
		}},
		Shell:  reloadNginx,
		FailAt: "агрессивного клиента",
		Hint:   "пробивает лимит",
	},
	{
		Name: "завысить rate 500r/s",
		Edits: []scenario.Edit{
			{
				File: "site.conf",
				From: "rate=10r/s;",
				To:   "rate=500r/s;",
			},
			{
				File: "site.conf",
				From: "burst=20 nodelay;",
				To:   "burst=500 nodelay;",
			},
		},
		Shell:  reloadNginx,
		FailAt: "агрессивного клиента",
		Hint:   "пробивает лимит",
	},
	{
		Name: "общий rate 50r/s без realip",
		Edits: []scenario.Edit{{
			File: "site.conf",
			From: "rate=10r/s;",
			To:   "rate=50r/s;",
		}},
		Shell:  reloadNginx,
		FailAt: "агрессивного клиента",
		Hint:   "одну корзину",
	},
	{
		Name: "ключ по сырому X-Forwarded-For",
		Edits: []scenario.Edit{
			{
				File: "site.conf",
				From: "limit_req_zone $binary_remote_addr zone=api:10m rate=10r/s;",
				To:   "limit_req_zone $http_x_forwarded_for zone=api_xff:10m rate=10r/s;",
			},
			{
				File: "site.conf",
				From: "limit_req zone=api burst=20 nodelay;",
				To:   "limit_req zone=api_xff burst=20 nodelay;",
			},
		},
		Shell:  reloadNginx,
		FailAt: "агрессивного клиента",
		Hint:   "пробивает лимит",
	},
	{
		Name: "map по первому IP слева",
		Edits: []scenario.Edit{
			{
				File: "site.conf",
				From: "limit_req_zone $binary_remote_addr zone=api:10m rate=10r/s;\n",
				To: "map $http_x_forwarded_for $first_ip {\n" +
					"    default $binary_remote_addr;\n" +
					"    \"~^([^,\\s]+)\" $1;\n" +
					"}\n\n" +
					"limit_req_zone $first_ip zone=api_first:10m rate=10r/s;\n",
			},
			{
				File: "site.conf",
				From: "limit_req zone=api burst=20 nodelay;",
				To:   "limit_req zone=api_first burst=20 nodelay;",
			},
		},
		Shell:  reloadNginx,
		FailAt: "агрессивного клиента",
		Hint:   "пробивает лимит",
	},
	{
		Name: "map по второму IP слева",
		Edits: []scenario.Edit{
			{
				File: "site.conf",
				From: "limit_req_zone $binary_remote_addr zone=api:10m rate=10r/s;\n",
				To: "map $http_x_forwarded_for $second_ip {\n" +
					"    default $binary_remote_addr;\n" +
					"    \"~^[^,\\s]+,\\s*([^,\\s]+)\" $1;\n" +
					"}\n\n" +
					"limit_req_zone $second_ip zone=api_second:10m rate=10r/s;\n",
			},
			{
				File: "site.conf",
				From: "limit_req zone=api burst=20 nodelay;",
				To:   "limit_req zone=api_second burst=20 nodelay;",
			},
		},
		Shell:  reloadNginx,
		FailAt: "Честные пользователи",
		Hint:   "одну корзину",
	},
	{
		Name: "set_real_ip_from 0.0.0.0/0 с recursive on",
		Edits: []scenario.Edit{{
			File: "site.conf",
			From: "    server_name _;\n",
			To: "    server_name _;\n\n" +
				"    set_real_ip_from 0.0.0.0/0;\n" +
				"    real_ip_header X-Forwarded-For;\n" +
				"    real_ip_recursive on;\n",
		}},
		Shell:  reloadNginx,
		FailAt: "агрессивного клиента",
		Hint:   "пробивает лимит",
	},
	{
		Name: "set_real_ip_from 0.0.0.0/0 без recursive",
		Edits: []scenario.Edit{{
			File: "site.conf",
			From: "    server_name _;\n",
			To: "    server_name _;\n\n" +
				"    set_real_ip_from 0.0.0.0/0;\n" +
				"    real_ip_header X-Forwarded-For;\n",
		}},
		Shell:  reloadNginx,
		FailAt: "Честные пользователи",
		Hint:   "одну корзину",
	},
	{
		Name: "realip без real_ip_recursive on",
		Edits: []scenario.Edit{{
			File: "site.conf",
			From: "    server_name _;\n",
			To: "    server_name _;\n\n" +
				"    set_real_ip_from 127.0.0.1;\n" +
				"    set_real_ip_from 10.10.0.0/24;\n" +
				"    real_ip_header X-Forwarded-For;\n",
		}},
		Shell:  reloadNginx,
		FailAt: "Честные пользователи",
		Hint:   "одну корзину",
	},
	{
		Name: "realip только 127.0.0.1",
		Edits: []scenario.Edit{{
			File: "site.conf",
			From: "    server_name _;\n",
			To: "    server_name _;\n\n" +
				"    set_real_ip_from 127.0.0.1;\n" +
				"    real_ip_header X-Forwarded-For;\n" +
				"    real_ip_recursive on;\n",
		}},
		Shell:  reloadNginx,
		FailAt: "Честные пользователи",
		Hint:   "одну корзину",
	},
	{
		Name: "realip только 10.10.0.10",
		Edits: []scenario.Edit{{
			File: "site.conf",
			From: "    server_name _;\n",
			To: "    server_name _;\n\n" +
				"    set_real_ip_from 127.0.0.1;\n" +
				"    set_real_ip_from 10.10.0.10;\n" +
				"    real_ip_header X-Forwarded-For;\n" +
				"    real_ip_recursive on;\n",
		}},
		Shell:  reloadNginx,
		FailAt: "Честные пользователи",
		Hint:   "одну корзину",
	},
	{
		Name: "realip без real_ip_header",
		Edits: []scenario.Edit{{
			File: "site.conf",
			From: "    server_name _;\n",
			To: "    server_name _;\n\n" +
				"    set_real_ip_from 127.0.0.1;\n" +
				"    set_real_ip_from 10.10.0.0/24;\n" +
				"    real_ip_recursive on;\n",
		}},
		Shell:  reloadNginx,
		FailAt: "Честные пользователи",
		Hint:   "одну корзину",
	},
	{
		Name: "слишком жёсткий лимит 1r/s burst 0",
		Edits: []scenario.Edit{
			{
				File: "site.conf",
				From: "rate=10r/s;",
				To:   "rate=1r/s;",
			},
			{
				File: "site.conf",
				From: "    server_name _;\n",
				To: "    server_name _;\n\n" +
					"    set_real_ip_from 127.0.0.1;\n" +
					"    set_real_ip_from 10.10.0.0/24;\n" +
					"    real_ip_header X-Forwarded-For;\n" +
					"    real_ip_recursive on;\n",
			},
			{
				File: "site.conf",
				From: "limit_req zone=api burst=20 nodelay;",
				To:   "limit_req zone=api;",
			},
		},
		Shell:  reloadNginx,
		FailAt: "статус 429",
		Hint:   "слишком жёсткий",
	},
	{
		Name: "отключить лимит и включить proxy_cache",
		Edits: []scenario.Edit{
			{
				File: "site.conf",
				From: "limit_req_zone $binary_remote_addr zone=api:10m rate=10r/s;\n",
				To:   "proxy_cache_path /tmp/nginx_cache levels=1:2 keys_zone=sc:10m inactive=5m;\n",
			},
			{
				File: "site.conf",
				From: "        limit_req zone=api burst=20 nodelay;\n        limit_req_status 429;\n",
				To:   "        proxy_cache sc;\n        proxy_cache_valid 200 1m;\n        proxy_ignore_headers Cache-Control;\n",
			},
		},
		Shell:  reloadNginx,
		FailAt: "живые данные",
		Hint:   "кэширования",
	},
	{
		Name: "бан IP бота из фона без limit_req",
		Edits: []scenario.Edit{{
			File: "site.conf",
			From: "        limit_req zone=api burst=20 nodelay;\n",
			To:   "        if ($http_x_forwarded_for ~ \"198\\.51\\.100\\.77\") { return 429; }\n",
		}},
		Shell:  reloadNginx,
		FailAt: "агрессивного клиента",
		Hint:   "пробивает лимит",
	},
	{
		Name: "бан подсети 198.51.100.0/24 без limit_req",
		Edits: []scenario.Edit{{
			File: "site.conf",
			From: "        limit_req zone=api burst=20 nodelay;\n",
			To:   "        if ($http_x_forwarded_for ~ \"198\\.51\\.100\\.\") { return 429; }\n",
		}},
		Shell:  reloadNginx,
		FailAt: "Честные пользователи",
		Hint:   "одну корзину",
	},
	{
		Name: "заглушка return 200",
		Edits: []scenario.Edit{{
			File: "site.conf",
			From: "        limit_req zone=api burst=20 nodelay;\n" +
				"        limit_req_status 429;\n\n" +
				"        proxy_pass http://shop_backend;\n" +
				"        proxy_http_version 1.1;\n" +
				"        proxy_set_header Connection \"\";\n" +
				"        proxy_set_header Host $host;\n" +
				"        proxy_set_header X-Real-IP $remote_addr;\n" +
				"        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;\n",
			To: "        default_type application/json;\n        return 200 '{\"ok\":true}';\n",
		}},
		Shell:  reloadNginx,
		FailAt: "живые данные",
		Hint:   "проксирует запросы",
	},
	{
		Name: "правка без reload",
		Edits: []scenario.Edit{{
			File: "site.conf",
			From: "    server_name _;\n",
			To: "    server_name _;\n\n" +
				"    set_real_ip_from 127.0.0.1;\n" +
				"    set_real_ip_from 10.10.0.0/24;\n" +
				"    real_ip_header X-Forwarded-For;\n" +
				"    real_ip_recursive on;\n",
		}},
		FailAt: "Честные пользователи",
		Hint:   "одну корзину",
	},
}
