// payments — сервис пополнения кошельков. Принимает POST /payments, списывает средства
// через внешний платёжный шлюз (PSP) и зачисляет баланс счёта в PostgreSQL.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	_ "github.com/lib/pq"
)

const (
	dsn          = "host=/run/postgresql user=payments dbname=payments sslmode=disable"
	pspURL       = "http://127.0.0.1:9090"
	maxOpenConns = 40
)

type server struct {
	db  *sql.DB
	psp *http.Client
}

func main() {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		log.Fatal(err)
	}
	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(maxOpenConns)
	db.SetConnMaxLifetime(30 * time.Minute)

	s := &server{
		db: db,
		psp: &http.Client{
			Timeout: 800 * time.Millisecond,
			Transport: &http.Transport{
				MaxIdleConns:        64,
				MaxIdleConnsPerHost: 64,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.health)
	mux.HandleFunc("GET /accounts/{id}", s.getAccount)
	mux.HandleFunc("GET /payments/{id}", s.getPayment)
	mux.HandleFunc("POST /payments", s.createPayment)
	mux.HandleFunc("GET /debug/dbstats", s.dbStats)

	srv := &http.Server{
		Addr:    "127.0.0.1:8080",
		Handler: accessLog(http.TimeoutHandler(mux, 1200*time.Millisecond, "timeout\n")),
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()

	log.Println("payments слушает :8080")
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatal(err)
	}
	log.Println("payments остановлен")
}

func (s *server) health(w http.ResponseWriter, r *http.Request) {
	if err := s.db.PingContext(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "db unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) getAccount(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "bad account id")
		return
	}
	var customerID, balance int64
	err = s.db.QueryRowContext(r.Context(),
		`SELECT customer_id, balance_cents FROM accounts WHERE id = $1`, id,
	).Scan(&customerID, &balance)
	if err == sql.ErrNoRows {
		writeError(w, http.StatusNotFound, "account not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"account_id":    id,
		"customer_id":   customerID,
		"balance_cents": balance,
	})
}

func (s *server) getPayment(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "bad payment id")
		return
	}
	var p struct {
		PaymentID      int64  `json:"payment_id"`
		AccountID      int64  `json:"account_id"`
		CustomerID     int64  `json:"customer_id"`
		AmountCents    int64  `json:"amount_cents"`
		IdempotencyKey string `json:"idempotency_key"`
		ChargeID       string `json:"charge_id"`
		Status         string `json:"status"`
	}
	err = s.db.QueryRowContext(r.Context(),
		`SELECT id, account_id, customer_id, amount_cents, idempotency_key, charge_id, status
		 FROM payments WHERE id = $1`, id,
	).Scan(&p.PaymentID, &p.AccountID, &p.CustomerID, &p.AmountCents, &p.IdempotencyKey, &p.ChargeID, &p.Status)
	if err == sql.ErrNoRows {
		writeError(w, http.StatusNotFound, "payment not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db error")
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *server) dbStats(w http.ResponseWriter, _ *http.Request) {
	st := s.db.Stats()
	writeJSON(w, http.StatusOK, map[string]any{
		"max_open": st.MaxOpenConnections, "open": st.OpenConnections,
		"in_use": st.InUse, "idle": st.Idle,
		"wait_count": st.WaitCount, "wait_ms": st.WaitDuration.Milliseconds(),
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(c int) {
	w.status = c
	w.ResponseWriter.WriteHeader(c)
}

func accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		if key := r.Header.Get("Idempotency-Key"); key != "" {
			log.Printf("%s %s key=%s status=%d dur=%s", r.Method, r.URL.Path, key, sw.status, time.Since(start).Round(time.Millisecond))
			return
		}
		log.Printf("%s %s status=%d dur=%s", r.Method, r.URL.Path, sw.status, time.Since(start).Round(time.Millisecond))
	})
}
