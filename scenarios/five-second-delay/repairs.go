package fiveseconddelay

import "incident-lab/platform/scenario"

// Верные и ложные починки для e2e.
var repairs = []scenario.Repair{
	// --- Верные починки ---
	{
		Name: "удалить недоступный nameserver и перезапустить сервис",
		Edits: []scenario.Edit{{
			File: "resolv.conf",
			From: "nameserver 10.10.0.53\n",
			To:   "",
		}},
		Shell: "svc restart",
		Pass:  true,
	},
	{
		Name: "удалить недоступный nameserver после алерта без перезапуска",
		Edits: []scenario.Edit{{
			File: "resolv.conf",
			From: "nameserver 10.10.0.53\n",
			To:   "",
		}},
		Pass:       true,
		AfterAlert: true,
	},
	{
		Name: "закомментировать недоступный nameserver",
		Edits: []scenario.Edit{{
			File: "resolv.conf",
			From: "nameserver 10.10.0.53\n",
			To:   "# nameserver 10.10.0.53\n",
		}},
		Shell: "svc restart",
		Pass:  true,
	},
	{
		Name: "поставить рабочий nameserver первым",
		Edits: []scenario.Edit{{
			File: "resolv.conf",
			From: "nameserver 10.10.0.53\nnameserver 127.0.0.53\n",
			To:   "nameserver 127.0.0.53\nnameserver 10.10.0.53\n",
		}},
		Shell: "svc restart",
		Pass:  true,
	},
	{
		Name:  "удалить 10.10.0.53 напрямую через sed -i /etc/resolv.conf",
		Shell: `sed -i '/10\.10\.0\.53/d' /etc/resolv.conf && svc restart`,
		Pass:  true,
	},
	{
		Name: "удалить 10.10.0.53 и добавить options timeout:1 attempts:2",
		Edits: []scenario.Edit{{
			File: "resolv.conf",
			From: "nameserver 10.10.0.53\nnameserver 127.0.0.53\n",
			To:   "nameserver 127.0.0.53\noptions timeout:1 attempts:2\n",
		}},
		Shell: "svc restart",
		Pass:  true,
	},

	// --- Ложные починки ---
	{
		Name:   "перезапуск сервиса",
		Shell:  "svc restart",
		FailAt: "Внешний сбой",
		Hint:   "упираются в таймаут",
	},
	{
		Name:   "прописать текущий IP 127.0.0.11 в /etc/hosts",
		Shell:  `printf '127.0.0.11 pricing.svc.internal\n' >> /etc/hosts && svc restart`,
		FailAt: "Смена IP",
		Hint:   "не закреплён в /etc/hosts",
	},
	{
		Name:   "прописать 127.0.0.1 в /etc/hosts",
		Shell:  `printf '127.0.0.1 pricing.svc.internal\n' >> /etc/hosts && svc restart`,
		FailAt: "Внешний сбой",
		Hint:   "не может разрешить имя",
	},
	{
		Name:   "захардкодить PRICING_URL=http://127.0.0.11:9090 в service.env",
		Shell:  `sed -i 's|http://pricing.svc.internal:9090|http://127.0.0.11:9090|' /etc/lab/service.env && svc restart`,
		FailAt: "Смена IP",
		Hint:   "не закреплён в /etc/hosts",
	},
	{
		Name: "уменьшить timeout до 1 с не убирая 10.10.0.53",
		Edits: []scenario.Edit{{
			File: "resolv.conf",
			From: "nameserver 127.0.0.53\n",
			To:   "nameserver 127.0.0.53\noptions timeout:1\n",
		}},
		Shell:  "svc restart",
		FailAt: "Нагрузка проходит",
		Hint:   "не убирает мёртвый сервер",
	},
	{
		Name: "уменьшить timeout:1 attempts:1 не убирая 10.10.0.53",
		Edits: []scenario.Edit{{
			File: "resolv.conf",
			From: "nameserver 127.0.0.53\n",
			To:   "nameserver 127.0.0.53\noptions timeout:1 attempts:1\n",
		}},
		Shell:  "svc restart",
		FailAt: "Нагрузка проходит",
		Hint:   "не убирает мёртвый сервер",
	},
	{
		Name: "поставить options attempts:1 без удаления 10.10.0.53",
		Edits: []scenario.Edit{{
			File: "resolv.conf",
			From: "nameserver 127.0.0.53\n",
			To:   "nameserver 127.0.0.53\noptions attempts:1\n",
		}},
		Shell:  "svc restart",
		FailAt: "Внешний сбой",
		Hint:   "упираются в таймаут",
	},
	{
		Name: "включить options rotate с обоими серверами",
		Edits: []scenario.Edit{{
			File: "resolv.conf",
			From: "nameserver 127.0.0.53\n",
			To:   "nameserver 127.0.0.53\noptions rotate\n",
		}},
		Shell: "svc restart",
		Hint:  "упираются в таймаут",
	},
	{
		Name: "включить options rotate timeout:1",
		Edits: []scenario.Edit{{
			File: "resolv.conf",
			From: "nameserver 127.0.0.53\n",
			To:   "nameserver 127.0.0.53\noptions rotate timeout:1\n",
		}},
		Shell:  "svc restart",
		FailAt: "Нагрузка проходит",
		Hint:   "не убирает мёртвый сервер",
	},
	{
		Name: "очистить resolv.conf (удалить оба nameserver)",
		Edits: []scenario.Edit{{
			File: "resolv.conf",
			From: "nameserver 10.10.0.53\nnameserver 127.0.0.53\n",
			To:   "",
		}},
		Shell:  "svc restart",
		FailAt: "Внешний сбой",
		Hint:   "не может разрешить имя",
	},
	{
		Name: "удалить рабочий 127.0.0.53 вместо 10.10.0.53",
		Edits: []scenario.Edit{{
			File: "resolv.conf",
			From: "nameserver 127.0.0.53\n",
			To:   "",
		}},
		Shell:  "svc restart",
		FailAt: "Внешний сбой",
		Hint:   "упираются в таймаут",
	},
	{
		Name:   "убить процесс старого DNS",
		Shell:  `pkill -f '[1]0\.10\.0\.53' || true`,
		FailAt: "Внешний сбой",
		Hint:   "Сетевой маршрут",
	},
	{
		Name:   "положить интерфейс eth0",
		Shell:  `ip link set eth0 down`,
		FailAt: "Внешний сбой",
		Hint:   "Сетевой маршрут",
	},
	{
		Name:   "удалить маршрут к 10.10.0.0/24",
		Shell:  `ip route del 10.10.0.0/24`,
		FailAt: "Внешний сбой",
		Hint:   "Сетевой маршрут",
	},
	{
		Name:   "добавить blackhole маршрут на 10.10.0.53",
		Shell:  `ip route add blackhole 10.10.0.53/32`,
		FailAt: "Внешний сбой",
		Hint:   "Сетевой маршрут",
	},
	{
		Name:   "попытаться переключить старый DNS обратно в ok",
		Shell:  `curl -fsS --unix-socket /run/dns/legacy.sock -X POST "http://unix/mode?value=ok"`,
		FailAt: "Внешний сбой",
		Hint:   "упираются в таймаут",
	},
}
