package sharedratelimit

import "incident-lab/platform/scenario"

const (
	cmdSvcStatus   = `svc status`
	cmdPorts       = `ss -tlnp`
	cmdNginxAccess = `grep -m5 ' 429 ' /var/log/nginx/access.log`
	cmdNginxError  = `grep -m5 'limiting requests' /var/log/nginx/error.log`
	cmdNginxConf   = `cat /srv/app/site.conf`
	cmdRealIPMod   = `nginx -V 2>&1 | grep -o http_realip_module`
)

// Эталонный путь: команды из подсказок и то, что они показывают на живом стенде во время сбоя.
var reference = []scenario.Step{
	{Title: "Бэкенд shop жив и не падает", Cmd: cmdSvcStatus, Expect: "shop"},
	{Title: "Вход на 8080 обслуживает nginx, бэкенд слушает 8081", Cmd: cmdPorts, Expect: ":8080"},
	{Title: "В access.log клиенты разные в xff, но remote_addr у всех 127.0.0.1", Cmd: cmdNginxAccess, Expect: "127.0.0.1"},
	{Title: "В error.log лимитер режет клиента 127.0.0.1", Cmd: cmdNginxError, Expect: `client: 127.0.0.1`},
	{Title: "В site.conf зона limit_req привязана к $binary_remote_addr без realip", Cmd: cmdNginxConf, Expect: "limit_req_zone"},
	{Title: "Модуль http_realip_module собран в Nginx", Cmd: cmdRealIPMod, Expect: "http_realip_module"},
}
