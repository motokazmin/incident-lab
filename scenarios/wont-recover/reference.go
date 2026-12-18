package wontrecover

import "incident-lab/platform/scenario"

const (
	cmdStatus   = `svc status`
	cmdErrors   = `grep -m5 'status=503 dur=' /var/log/shop.log`
	cmdAttempts = `grep -m5 'attempt=' /var/log/shop.log`
	cmdDelivery = `tail -n 10 /var/log/delivery.log`
	cmdStats    = `curl -s http://127.0.0.1:9090/internal/stats`
)

// Эталонный путь: команды из подсказок и то, что они показывают на живом стенде во время сбоя.
var reference = []scenario.Step{
	{Title: "Сервис жив", Cmd: cmdStatus, Expect: "shop"},
	{Title: "В логах витрины идут ошибки 503", Cmd: cmdErrors, Expect: "status=503"},
	{Title: "Витрина делает по много повторов на запрос", Cmd: cmdAttempts, Expect: "attempt="},
	{Title: "Сервис доставки отбивает запросы по таймауту", Cmd: cmdDelivery, Expect: "timeout GET /quote"},
	{Title: "Счётчик таймаутов и очередь в delivery растут", Cmd: cmdStats, Expect: "timeouts"},
}
