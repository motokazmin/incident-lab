package main

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"time"
)

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (s *Server) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		log.Printf("instance=%s method=%s path=%s status=%d dur=%s",
			s.instanceID, r.Method, r.URL.Path, rec.status, time.Since(start).Round(time.Millisecond))
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

type createOrderReq struct {
	SellerID    int   `json:"seller_id"`
	AmountCents int64 `json:"amount_cents"`
}

type orderResp struct {
	ID          int64 `json:"id"`
	SellerID    int   `json:"seller_id"`
	AmountCents int64 `json:"amount_cents"`
}

func (s *Server) handleCreateOrder(w http.ResponseWriter, r *http.Request) {
	var req createOrderReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	if req.SellerID <= 0 || req.AmountCents <= 0 {
		http.Error(w, "seller_id and amount_cents must be positive", http.StatusBadRequest)
		return
	}
	var id int64
	err := s.db.QueryRowContext(r.Context(),
		"INSERT INTO orders (seller_id, amount_cents) VALUES ($1, $2) RETURNING id",
		req.SellerID, req.AmountCents,
	).Scan(&id)
	if err != nil {
		http.Error(w, "db error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(orderResp{
		ID:          id,
		SellerID:    req.SellerID,
		AmountCents: req.AmountCents,
	})
}

type payoutItem struct {
	ID          int64     `json:"id"`
	RunID       int64     `json:"run_id"`
	InstanceID  string    `json:"instance_id"`
	SellerID    int       `json:"seller_id"`
	OrdersCount int       `json:"orders_count"`
	AmountCents int64     `json:"amount_cents"`
	CreatedAt   time.Time `json:"created_at"`
}

type sellerPayoutsResp struct {
	SellerID   int          `json:"seller_id"`
	TotalCents int64        `json:"total_cents"`
	Payouts    []payoutItem `json:"payouts"`
}

func (s *Server) handleSellerPayouts(w http.ResponseWriter, r *http.Request) {
	sellerID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || sellerID <= 0 {
		http.Error(w, "invalid seller id", http.StatusBadRequest)
		return
	}
	var total int64
	if err := s.db.QueryRowContext(r.Context(),
		"SELECT COALESCE(SUM(amount_cents), 0) FROM payouts WHERE seller_id = $1",
		sellerID,
	).Scan(&total); err != nil {
		http.Error(w, "db error", http.StatusInternalServerError)
		return
	}
	rows, err := s.db.QueryContext(r.Context(), `
		SELECT id, run_id, instance_id, seller_id, orders_count, amount_cents, created_at
		FROM payouts
		WHERE seller_id = $1
		ORDER BY id DESC
		LIMIT 20`, sellerID)
	if err != nil {
		http.Error(w, "db error", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	items := []payoutItem{}
	for rows.Next() {
		var p payoutItem
		if err := rows.Scan(&p.ID, &p.RunID, &p.InstanceID, &p.SellerID, &p.OrdersCount, &p.AmountCents, &p.CreatedAt); err != nil {
			http.Error(w, "scan error", http.StatusInternalServerError)
			return
		}
		items = append(items, p)
	}
	if err := rows.Err(); err != nil {
		http.Error(w, "rows error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(sellerPayoutsResp{
		SellerID:   sellerID,
		TotalCents: total,
		Payouts:    items,
	})
}

type runItem struct {
	ID           int64     `json:"id"`
	InstanceID   string    `json:"instance_id"`
	OrdersCount  int       `json:"orders_count"`
	SellersCount int       `json:"sellers_count"`
	TotalCents   int64     `json:"total_cents"`
	StartedAt    time.Time `json:"started_at"`
	FinishedAt   time.Time `json:"finished_at"`
}

func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.QueryContext(r.Context(), `
		SELECT id, instance_id, orders_count, sellers_count, total_cents, started_at, finished_at
		FROM settlement_runs
		ORDER BY id DESC
		LIMIT 20`)
	if err != nil {
		http.Error(w, "db error", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	runs := []runItem{}
	for rows.Next() {
		var item runItem
		if err := rows.Scan(&item.ID, &item.InstanceID, &item.OrdersCount, &item.SellersCount, &item.TotalCents, &item.StartedAt, &item.FinishedAt); err != nil {
			http.Error(w, "scan error", http.StatusInternalServerError)
			return
		}
		runs = append(runs, item)
	}
	if err := rows.Err(); err != nil {
		http.Error(w, "rows error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(runs)
}
