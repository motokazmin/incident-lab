package periodicspikes

import "incident-lab/platform/scenario"

const (
	cmdStatus  = `svc status`
	cmdErrors  = `grep -m5 'status=503 dur=' /var/log/shop.log`
	cmdPricing = `tail -n 10 /var/log/pricing.log`
	cmdStats   = `curl -s http://127.0.0.1:9090/internal/stats`
	cmdRedis   = `redis-cli INFO keyspace`
)

// Эталонный путь: команды из подсказок и то, что они показывают на живом стенде во время сбоя.
var reference = []scenario.Step{
	{Title: "Сервис жив", Cmd: cmdStatus, Expect: "shop"},
	{Title: "В логах витрины идут ошибки 503", Cmd: cmdErrors, Expect: "status=503"},
	{Title: "Прайсинг отклоняет запросы по перегрузке", Cmd: cmdPricing, Expect: "max concurrent requests"},
	{Title: "Счётчик перегрузок прайсинга растёт", Cmd: cmdStats, Expect: "overloads"},
	{Title: "У ключей в Redis короткий TTL", Cmd: cmdRedis, Expect: "avg_ttl="},
}
