package lostmessages

import "incident-lab/platform/scenario"

// reference — эталонный путь диагностики от симптома к причине.
// Каждая команда дословно присутствует в hints.md (держит TestContract).
var reference = []scenario.Step{
	{
		Title:  "Проверить, что воркер жив и не падает",
		Cmd:    `svc status`,
		Expect: `перезапусков с начала: 0`,
	},
	{
		Title:  "Сверить число принятых API заказов и доставленных на склад",
		Cmd:    `curl -s http://127.0.0.1:8080/stats && curl -s http://127.0.0.1:9090/stats`,
		Expect: `"errors_503":`,
	},
	{
		Title:  "Посмотреть ошибки склада в логах воркера",
		Cmd:    `grep -E 'status=503' /var/log/fulfillment.log | tail -n 10`,
		Expect: `warehouse status=503`,
	},
	{
		Title:  "Проверить состояние стрима и консьюмера в NATS JetStream",
		Cmd:    `curl -s 'http://127.0.0.1:8222/jsz?streams=true&consumers=true' | jq -M '.account_details[0].stream_detail[0] | {messages: .state.messages, consumer: (.consumer_detail[0] | {name, delivered: .delivered.stream_seq, ack_floor: .ack_floor.stream_seq, pending: .num_pending, ack_pending: .num_ack_pending, redelivered: .num_redelivered})}'`,
		Expect: `"redelivered": 0`,
	},
	{
		Title:  "Найти раннее подтверждение в коде воркера",
		Cmd:    `grep -n 'Ack()' /srv/app/worker.go`,
		Expect: `msg.Ack()`,
	},
}
