package fiveseconddelay

import "incident-lab/platform/scenario"

const (
	cmdSvcStatus   = `svc status`
	cmdShopLog     = `tail -n 20 /var/log/shop.log`
	cmdResolvConf  = `cat /etc/resolv.conf`
	cmdDigOld      = `dig +time=2 +tries=1 @10.10.0.53 pricing.svc.internal`
	cmdDigLocal    = `dig +time=2 +tries=1 @127.0.0.53 pricing.svc.internal`
)

// Эталонный путь: команды из подсказок и то, что они показывают на живом стенде во время сбоя.
// Каждая команда укладывается в < 3 с (таймаут showStep в e2e_test.go).
var reference = []scenario.Step{
	{Title: "Витрина shop работает и не перезапускается", Cmd: cmdSvcStatus, Expect: "shop"},
	{Title: "В логах shop каждый вызов pricing занимает ровно ~5000 мс", Cmd: cmdShopLog, Expect: "pricing=5"},
	{Title: "В /etc/resolv.conf первым стоит 10.10.0.53, вторым — 127.0.0.53", Cmd: cmdResolvConf, Expect: "10.10.0.53"},
	{Title: "Старый DNS 10.10.0.53 не отвечает и отваливается по таймауту", Cmd: cmdDigOld, Expect: "timed out"},
	{Title: "Локальный DNS 127.0.0.53 мгновенно возвращает адрес pricing.svc.internal", Cmd: cmdDigLocal, Expect: "127.0.0.11"},
}
