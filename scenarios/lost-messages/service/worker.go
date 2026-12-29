package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

const (
	warehouseURL = "http://127.0.0.1:9090/ship"
	concurrency  = 8
	shipTimeout  = 3 * time.Second
)

type OrderEvent struct {
	OrderID    string `json:"order_id"`
	CustomerID int    `json:"customer_id"`
	ItemID     int    `json:"item_id"`
	Amount     int    `json:"amount"`
}

type Worker struct {
	cons   jetstream.Consumer
	client *http.Client
	sem    chan struct{}
}

func NewWorker(cons jetstream.Consumer) *Worker {
	return &Worker{
		cons:   cons,
		client: &http.Client{Timeout: shipTimeout},
		sem:    make(chan struct{}, concurrency),
	}
}

func (w *Worker) Start(ctx context.Context) (jetstream.ConsumeContext, error) {
	return w.cons.Consume(func(msg jetstream.Msg) {
		w.sem <- struct{}{}
		go func() {
			defer func() { <-w.sem }()
			w.handle(ctx, msg)
		}()
	}, jetstream.PullMaxMessages(16))
}

func (w *Worker) handle(ctx context.Context, msg jetstream.Msg) {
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
}

func (w *Worker) ship(ctx context.Context, payload []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, warehouseURL, bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}
