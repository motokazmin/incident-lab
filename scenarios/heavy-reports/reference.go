package heavyreports

import "incident-lab/platform/scenario"

const (
	cmdStatus  = `svc status`
	cmdErrors  = `grep -m5 'status=503' /var/log/shop.log`
	cmdReports = `grep -m5 '/reports/sales' /var/log/shop.log`
	cmdSockets = `ss -tn state established '( dport = :9090 )'`
	cmdPprof   = `curl -s '127.0.0.1:6060/debug/pprof/goroutine?debug=1' | grep -B1 -A9 'getConn' | head -n 35`
)

// Эталонный путь: команды из подсказок и то, что они показывают на живом стенде во время сбоя.
var reference = []scenario.Step{
	{Title: "Сервис жив", Cmd: cmdStatus, Expect: "shop"},
	{Title: "Ошибки 503 в журнале сервиса", Cmd: cmdErrors, Expect: "status=503"},
	{Title: "В логах идут долгие отчёты", Cmd: cmdReports, Expect: "/reports/sales"},
	{Title: "Открыты соединения к ERP на :9090", Cmd: cmdSockets, Expect: ":9090"},
	{Title: "Горутины ждут свободное соединение в пуле", Cmd: cmdPprof, Expect: "getConn"},
}
