// orders — внешний сервис приёма заказов (продюсер).
// Лежит вне /srv/app, слушает 127.0.0.1:8080, публикует события orders.created
// в NATS JetStream и отвечает 202 Accepted без ошибок.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	addr         = "127.0.0.1:8080"
	natsURL      = "nats://127.0.0.1:4222"
	natsMonURL   = "http://127.0.0.1:8222/jsz?streams=true&consumers=true"
	warehouseURL = "http://127.0.0.1:9090"
	streamName   = "ORDERS"
	subjectName  = "orders.created"
	maxBodyBytes = 64 << 10
	recentCap    = 10_000
	lostWindow   = 45 * time.Second
	lostGrace    = 3 * time.Second
	noConsGrace  = 10 * time.Second
)

type createOrderReq struct {
	OrderID    string `json:"order_id"`
	CustomerID int    `json:"customer_id"`
	ItemID     int    `json:"item_id"`
	Amount     int    `json:"amount"`
}

type orderEvent struct {
	OrderID    string `json:"order_id"`
	CustomerID int    `json:"customer_id"`
	ItemID     int    `json:"item_id"`
	Amount     int    `json:"amount"`
	CreatedAt  int64  `json:"created_at"`
}

type publishedRecord struct {
	OrderID   string
	StreamSeq uint64
	CreatedAt time.Time
}

type orderResp struct {
	OrderID   string `json:"order_id"`
	StreamSeq uint64 `json:"stream_seq"`
	Status    string `json:"status"`
}

type statsResp struct {
	Published int64  `json:"published"`
	LastSeq   uint64 `json:"last_seq"`
}

type jszResp struct {
	AccountDetails []struct {
		StreamDetail []struct {
			Name           string `json:"name"`
			ConsumerDetail []struct {
				Name   string `json:"name"`
				Config struct {
					AckPolicy string `json:"ack_policy"`
				} `json:"config"`
				Delivered struct {
					StreamSeq uint64 `json:"stream_seq"`
				} `json:"delivered"`
				AckFloor struct {
					StreamSeq uint64 `json:"stream_seq"`
				} `json:"ack_floor"`
				NumAckPending int `json:"num_ack_pending"`
				NumPending    int `json:"num_pending"`
			} `json:"consumer_detail"`
		} `json:"stream_detail"`
	} `json:"account_details"`
}

type api struct {
	js     jetstream.JetStream
	client *http.Client

	mu        sync.Mutex
	nextID    int64
	published int64
	lastSeq   uint64
	recent    []publishedRecord
	byID      map[string]publishedRecord
}

func main() {
	nc, err := connectNATS()
	if err != nil {
		log.Fatalf("nats connect: %v", err)
	}
	defer nc.Close()

	js, err := jetstream.New(nc)
	if err != nil {
		log.Fatalf("jetstream init: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	_, err = js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:      streamName,
		Subjects:  []string{subjectName},
		Storage:   jetstream.FileStorage,
		Retention: jetstream.LimitsPolicy,
		MaxMsgs:   100_000,
		MaxBytes:  64 << 20,
	})
	cancel()
	if err != nil {
		log.Fatalf("create stream %s: %v", streamName, err)
	}

	a := &api{
		js:     js,
		client: &http.Client{Timeout: 2 * time.Second},
		byID:   make(map[string]publishedRecord),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /orders", a.createOrder)
	mux.HandleFunc("GET /orders/{id}", a.getOrder)
	mux.HandleFunc("GET /stats", a.stats)
	mux.HandleFunc("GET /internal/lost-count", a.lostCount)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "ok")
	})

	log.Printf("orders-api слушает %s", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}

func connectNATS() (*nats.Conn, error) {
	var lastErr error
	for range 50 {
		nc, err := nats.Connect(natsURL, nats.Timeout(2*time.Second))
		if err == nil {
			return nc, nil
		}
		lastErr = err
		time.Sleep(100 * time.Millisecond)
	}
	return nil, lastErr
}

func (a *api) createOrder(w http.ResponseWriter, r *http.Request) {
	var req createOrderReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if req.CustomerID <= 0 {
		req.CustomerID = 1
	}
	if req.ItemID <= 0 {
		req.ItemID = 1
	}
	if req.Amount <= 0 {
		req.Amount = 1000
	}

	oid := strings.TrimSpace(req.OrderID)
	if oid == "" {
		a.mu.Lock()
		a.nextID++
		oid = fmt.Sprintf("ord-%06d", a.nextID)
		a.mu.Unlock()
	}

	now := time.Now()
	ev := orderEvent{
		OrderID:    oid,
		CustomerID: req.CustomerID,
		ItemID:     req.ItemID,
		Amount:     req.Amount,
		CreatedAt:  now.UnixMilli(),
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		http.Error(w, "marshal error", http.StatusInternalServerError)
		return
	}

	ack, err := a.js.Publish(r.Context(), subjectName, payload)
	if err != nil {
		log.Printf("publish error order=%s: %v", oid, err)
		http.Error(w, "broker unavailable", http.StatusServiceUnavailable)
		return
	}

	rec := publishedRecord{
		OrderID:   oid,
		StreamSeq: ack.Sequence,
		CreatedAt: now,
	}
	a.mu.Lock()
	a.published++
	a.lastSeq = ack.Sequence
	a.recent = append(a.recent, rec)
	a.byID[oid] = rec
	if len(a.recent) > recentCap {
		drop := a.recent[:len(a.recent)-recentCap]
		for _, d := range drop {
			delete(a.byID, d.OrderID)
		}
		a.recent = append([]publishedRecord(nil), a.recent[len(a.recent)-recentCap:]...)
	}
	a.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(orderResp{
		OrderID:   oid,
		StreamSeq: ack.Sequence,
		Status:    "queued",
	})
}

func (a *api) getOrder(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	a.mu.Lock()
	rec, ok := a.byID[id]
	a.mu.Unlock()
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(orderResp{
		OrderID:   rec.OrderID,
		StreamSeq: rec.StreamSeq,
		Status:    "queued",
	})
}

func (a *api) stats(w http.ResponseWriter, _ *http.Request) {
	a.mu.Lock()
	resp := statsResp{
		Published: a.published,
		LastSeq:   a.lastSeq,
	}
	a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// lostCount считает заказы из скользящего окна lostWindow (45 с), которые не дошли
// до склада и при этом уже подтверждены брокером (stream_seq <= ack_floor) либо не
// числятся ни в одном активном консьюмере после noConsGrace.
func (a *api) lostCount(w http.ResponseWriter, r *http.Request) {
	accepted, err := a.fetchAccepted(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	maxAckFloor, hasPending, hasConsumers, err := a.fetchBrokerState(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	now := time.Now()
	a.mu.Lock()
	snapshot := append([]publishedRecord(nil), a.recent...)
	a.mu.Unlock()

	lost := 0
	for _, rec := range snapshot {
		age := now.Sub(rec.CreatedAt)
		if age > lostWindow || age < lostGrace {
			continue
		}
		if accepted[rec.OrderID] {
			continue
		}
		if hasConsumers && rec.StreamSeq <= maxAckFloor {
			lost++
			continue
		}
		if (!hasConsumers || !hasPending) && age >= noConsGrace {
			lost++
		}
	}
	fmt.Fprintf(w, "%d\n", lost)
}

func (a *api) fetchAccepted(ctx context.Context) (map[string]bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, warehouseURL+"/accepted", nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("warehouse status %d", resp.StatusCode)
	}
	res := make(map[string]bool)
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if id := strings.TrimSpace(sc.Text()); id != "" {
			res[id] = true
		}
	}
	return res, sc.Err()
}

func (a *api) fetchBrokerState(ctx context.Context) (maxAckFloor uint64, hasPending bool, hasConsumers bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, natsMonURL, nil)
	if err != nil {
		return 0, false, false, err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, false, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, false, false, fmt.Errorf("nats jsz status %d", resp.StatusCode)
	}
	var j jszResp
	if err := json.NewDecoder(resp.Body).Decode(&j); err != nil {
		return 0, false, false, err
	}
	var maxDelivered uint64
	for _, acc := range j.AccountDetails {
		for _, st := range acc.StreamDetail {
			if st.Name != streamName {
				continue
			}
			for _, c := range st.ConsumerDetail {
				hasConsumers = true
				if c.Delivered.StreamSeq > maxDelivered {
					maxDelivered = c.Delivered.StreamSeq
				}
			}
			for _, c := range st.ConsumerDetail {
				if c.Delivered.StreamSeq == 0 {
					continue
				}
				effFloor := c.AckFloor.StreamSeq
				if (c.Config.AckPolicy == "none" || (c.NumAckPending == 0 && c.NumPending == 0)) && c.Delivered.StreamSeq > effFloor {
					effFloor = c.Delivered.StreamSeq
				}
				if effFloor > maxAckFloor {
					maxAckFloor = effFloor
				}
				// Pending считаем только у активного консьюмера (с максимальным delivered),
				// чтобы старый заброшенный консьюмер не маскировал потерю сообщений.
				if c.Delivered.StreamSeq == maxDelivered && (c.NumPending > 0 || c.NumAckPending > 0) {
					hasPending = true
				}
			}
		}
	}
	return maxAckFloor, hasPending, hasConsumers, nil
}
