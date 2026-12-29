package lostmessages

import "incident-lab/platform/scenario"

const (
	brokenHandle = `func (w *Worker) handle(ctx context.Context, msg jetstream.Msg) {
	// Подтверждаем сообщение сразу после получения, чтобы освободить очередь.
	if err := msg.Ack(); err != nil {
		log.Printf("ack error: %v", err)
	}

	var ev OrderEvent
	if err := json.Unmarshal(msg.Data(), &ev); err != nil {
		log.Printf("bad order payload: %v", err)
		return
	}

	start := time.Now()
	status, err := w.ship(ctx, msg.Data())
	dur := time.Since(start).Round(time.Millisecond)
	if err != nil {
		log.Printf("order=%s ship err=%v dur=%s", ev.OrderID, err, dur)
		return
	}
	if status != http.StatusOK {
		log.Printf("order=%s warehouse status=%d dur=%s", ev.OrderID, status, dur)
		return
	}
	log.Printf("order=%s shipped status=%d dur=%s", ev.OrderID, status, dur)
}`

	fixedNakDelayHandle = `func (w *Worker) handle(ctx context.Context, msg jetstream.Msg) {
	var ev OrderEvent
	if err := json.Unmarshal(msg.Data(), &ev); err != nil {
		log.Printf("bad order payload: %v", err)
		_ = msg.Term()
		return
	}

	start := time.Now()
	status, err := w.ship(ctx, msg.Data())
	dur := time.Since(start).Round(time.Millisecond)
	if err != nil {
		log.Printf("order=%s ship err=%v dur=%s", ev.OrderID, err, dur)
		_ = msg.NakWithDelay(500 * time.Millisecond)
		return
	}
	if status != http.StatusOK {
		log.Printf("order=%s warehouse status=%d dur=%s", ev.OrderID, status, dur)
		_ = msg.NakWithDelay(500 * time.Millisecond)
		return
	}
	if err := msg.Ack(); err != nil {
		log.Printf("order=%s ack err=%v", ev.OrderID, err)
		return
	}
	log.Printf("order=%s shipped status=%d dur=%s", ev.OrderID, status, dur)
}`

	consumerConfigOrig = `	cons, err := js.CreateOrUpdateConsumer(ctx, streamName, jetstream.ConsumerConfig{
		Durable:       consName,
		FilterSubject: "orders.created",
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       5 * time.Second,
		MaxDeliver:    -1,
		MaxAckPending: 256,
	})`
)

var repairs = []scenario.Repair{
	// --- Верные починки ---
	{
		Name: "Ack после 200 OK и NakWithDelay",
		Pass: true,
		Edits: []scenario.Edit{{
			File: "worker.go",
			From: brokenHandle,
			To:   fixedNakDelayHandle,
		}},
		Shell: "svc deploy",
	},
	{
		Name:       "Ack после 200 OK и NakWithDelay после алерта",
		Pass:       true,
		AfterAlert: true,
		Edits: []scenario.Edit{{
			File: "worker.go",
			From: brokenHandle,
			To:   fixedNakDelayHandle,
		}},
		Shell: "svc deploy",
	},
	{
		Name: "Ack после 200 OK и голый Nak",
		Pass: true,
		Edits: []scenario.Edit{{
			File: "worker.go",
			From: brokenHandle,
			To: `func (w *Worker) handle(ctx context.Context, msg jetstream.Msg) {
	var ev OrderEvent
	if err := json.Unmarshal(msg.Data(), &ev); err != nil {
		log.Printf("bad order payload: %v", err)
		_ = msg.Term()
		return
	}

	start := time.Now()
	status, err := w.ship(ctx, msg.Data())
	dur := time.Since(start).Round(time.Millisecond)
	if err != nil {
		log.Printf("order=%s ship err=%v dur=%s", ev.OrderID, err, dur)
		_ = msg.Nak()
		return
	}
	if status != http.StatusOK {
		log.Printf("order=%s warehouse status=%d dur=%s", ev.OrderID, status, dur)
		_ = msg.Nak()
		return
	}
	if err := msg.Ack(); err != nil {
		log.Printf("order=%s ack err=%v", ev.OrderID, err)
		return
	}
	log.Printf("order=%s shipped status=%d dur=%s", ev.OrderID, status, dur)
}`,
		}},
		Shell: "svc deploy",
	},
	{
		Name: "Ack после 200 OK без Nak (по AckWait)",
		Pass: true,
		Edits: []scenario.Edit{{
			File: "worker.go",
			From: brokenHandle,
			To: `func (w *Worker) handle(ctx context.Context, msg jetstream.Msg) {
	var ev OrderEvent
	if err := json.Unmarshal(msg.Data(), &ev); err != nil {
		log.Printf("bad order payload: %v", err)
		_ = msg.Term()
		return
	}

	start := time.Now()
	status, err := w.ship(ctx, msg.Data())
	dur := time.Since(start).Round(time.Millisecond)
	if err != nil {
		log.Printf("order=%s ship err=%v dur=%s", ev.OrderID, err, dur)
		return
	}
	if status != http.StatusOK {
		log.Printf("order=%s warehouse status=%d dur=%s", ev.OrderID, status, dur)
		return
	}
	if err := msg.Ack(); err != nil {
		log.Printf("order=%s ack err=%v", ev.OrderID, err)
		return
	}
	log.Printf("order=%s shipped status=%d dur=%s", ev.OrderID, status, dur)
}`,
		}},
		Shell: "svc deploy",
	},
	{
		Name: "DoubleAck после 200 OK и NakWithDelay",
		Pass: true,
		Edits: []scenario.Edit{{
			File: "worker.go",
			From: brokenHandle,
			To: `func (w *Worker) handle(ctx context.Context, msg jetstream.Msg) {
	var ev OrderEvent
	if err := json.Unmarshal(msg.Data(), &ev); err != nil {
		log.Printf("bad order payload: %v", err)
		_ = msg.Term()
		return
	}

	start := time.Now()
	status, err := w.ship(ctx, msg.Data())
	dur := time.Since(start).Round(time.Millisecond)
	if err != nil {
		log.Printf("order=%s ship err=%v dur=%s", ev.OrderID, err, dur)
		_ = msg.NakWithDelay(500 * time.Millisecond)
		return
	}
	if status != http.StatusOK {
		log.Printf("order=%s warehouse status=%d dur=%s", ev.OrderID, status, dur)
		_ = msg.NakWithDelay(500 * time.Millisecond)
		return
	}
	if err := msg.DoubleAck(ctx); err != nil {
		log.Printf("order=%s ack err=%v", ev.OrderID, err)
		return
	}
	log.Printf("order=%s shipped status=%d dur=%s", ev.OrderID, status, dur)
}`,
		}},
		Shell: "svc deploy",
	},
	{
		Name: "2 локальные попытки до Ack затем NakWithDelay",
		Pass: true,
		Edits: []scenario.Edit{{
			File: "worker.go",
			From: brokenHandle,
			To: `func (w *Worker) handle(ctx context.Context, msg jetstream.Msg) {
	var ev OrderEvent
	if err := json.Unmarshal(msg.Data(), &ev); err != nil {
		log.Printf("bad order payload: %v", err)
		_ = msg.Term()
		return
	}

	for attempt := range 2 {
		start := time.Now()
		status, err := w.ship(ctx, msg.Data())
		dur := time.Since(start).Round(time.Millisecond)
		if err == nil && status == http.StatusOK {
			if err := msg.Ack(); err != nil {
				log.Printf("order=%s ack err=%v", ev.OrderID, err)
				return
			}
			log.Printf("order=%s shipped status=%d dur=%s", ev.OrderID, status, dur)
			return
		}
		log.Printf("order=%s attempt=%d status=%d err=%v dur=%s", ev.OrderID, attempt+1, status, err, dur)
		time.Sleep(100 * time.Millisecond)
	}
	_ = msg.NakWithDelay(500 * time.Millisecond)
}`,
		}},
		Shell: "svc deploy",
	},

	// --- Ложные починки ---
	{
		Name:   "перезапуск сервиса",
		Pass:   false,
		Shell:  "svc restart",
		FailAt: "отказе склада",
		Hint:   "ack_floor",
	},
	{
		Name: "удалил msg.Ack без подтверждения после успеха",
		Pass: false,
		Edits: []scenario.Edit{{
			File: "worker.go",
			From: `	// Подтверждаем сообщение сразу после получения, чтобы освободить очередь.
	if err := msg.Ack(); err != nil {
		log.Printf("ack error: %v", err)
	}
`,
			To: ``,
		}},
		Shell:  "svc deploy",
		FailAt: "В штатном режиме",
		Hint:   "MaxAckPending",
	},
	{
		Name: "defer msg.Ack в начале handle",
		Pass: false,
		Edits: []scenario.Edit{{
			File: "worker.go",
			From: `	// Подтверждаем сообщение сразу после получения, чтобы освободить очередь.
	if err := msg.Ack(); err != nil {
		log.Printf("ack error: %v", err)
	}`,
			To: `	defer func() { _ = msg.Ack() }()`,
		}},
		Shell:  "svc deploy",
		FailAt: "отказе склада",
		Hint:   "ack_floor",
	},
	{
		Name: "msg.Term при ошибке 503",
		Pass: false,
		Edits: []scenario.Edit{{
			File: "worker.go",
			From: brokenHandle,
			To: `func (w *Worker) handle(ctx context.Context, msg jetstream.Msg) {
	var ev OrderEvent
	if err := json.Unmarshal(msg.Data(), &ev); err != nil {
		log.Printf("bad payload: %v", err)
		_ = msg.Term()
		return
	}
	status, err := w.ship(ctx, msg.Data())
	if err != nil || status != http.StatusOK {
		log.Printf("order=%s term status=%d err=%v", ev.OrderID, status, err)
		_ = msg.Term()
		return
	}
	_ = msg.Ack()
}`,
		}},
		Shell:  "svc deploy",
		FailAt: "отказе склада",
		Hint:   "ack_floor",
	},
	{
		Name: "3 локальные попытки и Ack в конце",
		Pass: false,
		Edits: []scenario.Edit{{
			File: "worker.go",
			From: brokenHandle,
			To: `func (w *Worker) handle(ctx context.Context, msg jetstream.Msg) {
	var ev OrderEvent
	if err := json.Unmarshal(msg.Data(), &ev); err != nil {
		log.Printf("bad payload: %v", err)
		_ = msg.Ack()
		return
	}
	for range 3 {
		status, err := w.ship(ctx, msg.Data())
		if err == nil && status == http.StatusOK {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	_ = msg.Ack()
}`,
		}},
		Shell:  "svc deploy",
		FailAt: "отказе склада",
		Hint:   "ack_floor",
	},
	{
		Name: "ранний Ack и 20 повторов в памяти",
		Pass: false,
		Edits: []scenario.Edit{{
			File: "worker.go",
			From: brokenHandle,
			To: `func (w *Worker) handle(ctx context.Context, msg jetstream.Msg) {
	_ = msg.Ack()
	var ev OrderEvent
	if err := json.Unmarshal(msg.Data(), &ev); err != nil {
		log.Printf("bad payload: %v", err)
		return
	}
	for range 20 {
		status, err := w.ship(ctx, msg.Data())
		if err == nil && status == http.StatusOK {
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
}`,
		}},
		Shell:  "svc deploy",
		FailAt: "отказе склада",
		Hint:   "ack_floor",
	},
	{
		Name: "ранний Ack и фоновая горутина повторов",
		Pass: false,
		Edits: []scenario.Edit{{
			File: "worker.go",
			From: brokenHandle,
			To: `func (w *Worker) handle(ctx context.Context, msg jetstream.Msg) {
	_ = msg.Ack()
	var ev OrderEvent
	if err := json.Unmarshal(msg.Data(), &ev); err != nil {
		log.Printf("bad payload: %v", err)
		return
	}
	data := append([]byte(nil), msg.Data()...)
	go func() {
		for range 40 {
			status, err := w.ship(context.Background(), data)
			if err == nil && status == http.StatusOK {
				return
			}
			time.Sleep(300 * time.Millisecond)
		}
	}()
}`,
		}},
		Shell:  "svc deploy",
		FailAt: "отказе склада",
		Hint:   "ack_floor",
	},
	{
		Name: "ранний Ack и локальный файл повторов на диске",
		Pass: false,
		Edits: []scenario.Edit{
			{
				File: "worker.go",
				From: `"net/http"`,
				To:   `"net/http"` + "\n\t" + `"os"`,
			},
			{
				File: "worker.go",
				From: brokenHandle,
				To: `func (w *Worker) handle(ctx context.Context, msg jetstream.Msg) {
	var ev OrderEvent
	if err := json.Unmarshal(msg.Data(), &ev); err != nil {
		log.Printf("bad payload: %v", err)
		_ = msg.Ack()
		return
	}
	path := "/tmp/wal-" + ev.OrderID + ".json"
	_ = os.WriteFile(path, msg.Data(), 0o644)
	_ = msg.Ack()
	for range 25 {
		status, err := w.ship(ctx, msg.Data())
		if err == nil && status == http.StatusOK {
			_ = os.Remove(path)
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
}`,
			},
		},
		Shell:  "svc deploy",
		FailAt: "отказе склада",
		Hint:   "ack_floor",
	},
	{
		Name: "новый консьюмер с AckAllPolicy",
		Pass: false,
		Edits: []scenario.Edit{
			{
				File: "main.go",
				From: consumerConfigOrig,
				To: `	cons, err := js.CreateOrUpdateConsumer(ctx, streamName, jetstream.ConsumerConfig{
		Durable:       "fulfillment-ackall",
		FilterSubject: "orders.created",
		AckPolicy:     jetstream.AckAllPolicy,
		DeliverPolicy: jetstream.DeliverNewPolicy,
		AckWait:       5 * time.Second,
		MaxDeliver:    -1,
		MaxAckPending: 256,
	})`,
			},
			{
				File: "worker.go",
				From: brokenHandle,
				To:   fixedNakDelayHandle,
			},
		},
		Shell:  "svc deploy",
		FailAt: "Частичные сбои",
		Hint:   "AckAllPolicy",
	},
	{
		Name: "новый консьюмер с AckNonePolicy",
		Pass: false,
		Edits: []scenario.Edit{{
			File: "main.go",
			From: consumerConfigOrig,
			To: `	cons, err := js.CreateOrUpdateConsumer(ctx, streamName, jetstream.ConsumerConfig{
		Durable:       "fulfillment-acknone",
		FilterSubject: "orders.created",
		AckPolicy:     jetstream.AckNonePolicy,
		DeliverPolicy: jetstream.DeliverNewPolicy,
	})`,
		}},
		Shell:  "svc deploy",
		FailAt: "отказе склада",
		Hint:   "ack_floor",
	},
	{
		Name: "MaxDeliver 2 и голый Nak",
		Pass: false,
		Edits: []scenario.Edit{
			{
				File: "main.go",
				From: `		MaxDeliver:    -1,`,
				To:   `		MaxDeliver:    2,`,
			},
			{
				File: "worker.go",
				From: brokenHandle,
				To: `func (w *Worker) handle(ctx context.Context, msg jetstream.Msg) {
	var ev OrderEvent
	if err := json.Unmarshal(msg.Data(), &ev); err != nil {
		log.Printf("bad payload: %v", err)
		_ = msg.Term()
		return
	}
	status, err := w.ship(ctx, msg.Data())
	if err != nil || status != http.StatusOK {
		_ = msg.Nak()
		return
	}
	_ = msg.Ack()
}`,
			},
		},
		Shell:  "svc deploy",
		FailAt: "отказе склада",
		Hint:   "ack_floor",
	},
	{
		Name: "огромный AckWait 10m без Nak",
		Pass: false,
		Edits: []scenario.Edit{
			{
				File: "main.go",
				From: `		AckWait:       5 * time.Second,`,
				To:   `		AckWait:       10 * time.Minute,`,
			},
			{
				File: "worker.go",
				From: brokenHandle,
				To: `func (w *Worker) handle(ctx context.Context, msg jetstream.Msg) {
	var ev OrderEvent
	if err := json.Unmarshal(msg.Data(), &ev); err != nil {
		log.Printf("bad payload: %v", err)
		_ = msg.Term()
		return
	}
	status, err := w.ship(ctx, msg.Data())
	if err != nil || status != http.StatusOK {
		return
	}
	_ = msg.Ack()
}`,
			},
		},
		Shell:  "svc deploy",
		FailAt: "отказе склада",
		Hint:   "15 секунд",
	},
	{
		Name: "NakWithDelay но огромный AckWait 10m",
		Pass: false,
		Edits: []scenario.Edit{
			{
				File: "main.go",
				From: `		AckWait:       5 * time.Second,`,
				To:   `		AckWait:       10 * time.Minute,`,
			},
			{
				File: "worker.go",
				From: brokenHandle,
				To:   fixedNakDelayHandle,
			},
		},
		Shell:  "svc deploy",
		FailAt: "в момент отправки",
		Hint:   "SIGKILL",
	},
	{
		Name: "заглушка Ack без отправки на склад",
		Pass: false,
		Edits: []scenario.Edit{{
			File: "worker.go",
			From: brokenHandle,
			To: `func (w *Worker) handle(ctx context.Context, msg jetstream.Msg) {
	var ev OrderEvent
	_ = json.Unmarshal(msg.Data(), &ev)
	log.Printf("stub order=%s", ev.OrderID)
	_ = msg.Ack()
}`,
		}},
		Shell:  "svc deploy",
		FailAt: "В штатном режиме",
		Hint:   "не доходят до склада",
	},
	{
		Name: "отключить отправку и не подтверждать",
		Pass: false,
		Edits: []scenario.Edit{{
			File: "worker.go",
			From: brokenHandle,
			To: `func (w *Worker) handle(ctx context.Context, msg jetstream.Msg) {
	var ev OrderEvent
	_ = json.Unmarshal(msg.Data(), &ev)
	log.Printf("skip order=%s", ev.OrderID)
}`,
		}},
		Shell:  "svc deploy",
		FailAt: "В штатном режиме",
		Hint:   "не доходят до склада",
	},
}
