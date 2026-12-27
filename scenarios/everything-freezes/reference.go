package everythingfreezes

import "incident-lab/platform/scenario"

const (
	cmdStatus   = `svc status`
	cmdErrors   = `grep -m5 'status=503 dur=' /var/log/auth.log`
	cmdLogout   = `grep -m5 'logout-all' /var/log/auth.log`
	cmdSlowlog  = `redis-cli SLOWLOG GET 5`
	cmdKeyspace = `redis-cli INFO keyspace`
	cmdCmdStats = `redis-cli INFO commandstats | grep cmdstat_keys`
)

// Эталонный путь: команды из подсказок и то, что они показывают на живом стенде во время сбоя.
var reference = []scenario.Step{
	{Title: "Сервис жив", Cmd: cmdStatus, Expect: "auth"},
	{Title: "Обычные запросы падают по таймауту 100 мс", Cmd: cmdErrors, Expect: "status=503"},
	{Title: "В это же время приходят медленные logout-all", Cmd: cmdLogout, Expect: "logout-all"},
	{Title: "SLOWLOG показывает блокирующую команду keys", Cmd: cmdSlowlog, Expect: "keys"},
	{Title: "В Redis сотни тысяч ключей", Cmd: cmdKeyspace, Expect: "keys="},
	{Title: "Статистика команд подтверждает время на KEYS", Cmd: cmdCmdStats, Expect: "cmdstat_keys:"},
}
