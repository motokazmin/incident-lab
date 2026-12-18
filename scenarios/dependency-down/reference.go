package dependencydown

import "incident-lab/platform/scenario"

const (
	cmdStatus      = `svc status`
	cmdErrors      = `grep -m5 'status=502' /var/log/shop.log`
	cmdCause       = `grep -m5 'loyalty request:' /var/log/shop.log`
	cmdLoyaltyStat = `curl -s http://127.0.0.1:9090/internal/stats`
	cmdLoyaltyLog  = `tail -n 5 /var/log/loyalty.log`
)

// Эталонный путь: команды из подсказок и то, что они показывают на живом стенде во время сбоя.
var reference = []scenario.Step{
	{Title: "Сервис жив", Cmd: cmdStatus, Expect: "shop"},
	{Title: "В логах магазина сыплются 502 на карточках и заказах", Cmd: cmdErrors, Expect: "status=502"},
	{Title: "Запросы к loyalty обрываются по таймауту", Cmd: cmdCause, Expect: "context deadline exceeded"},
	{Title: "В статистике loyalty растут отменённые запросы и активный режим hang", Cmd: cmdLoyaltyStat, Expect: `"mode":"hang"`},
	{Title: "Лог loyalty подтверждает сбой зависимости", Cmd: cmdLoyaltyLog, Expect: "mode=hang"},
}
