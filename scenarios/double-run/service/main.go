package main

import (
	"context"
	"database/sql"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	_ "github.com/lib/pq"
)

type Server struct {
	db         *sql.DB
	bankURL    string
	instanceID string
	interval   time.Duration
	httpClient *http.Client
	settleMu   sync.Mutex
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	instanceID := envOr("INSTANCE_ID", "billing-1")
	addr := envOr("HTTP_ADDR", "127.0.0.1:8080")
	dbURL := envOr("DATABASE_URL", "postgres://billing@127.0.0.1:5432/billing?sslmode=disable")
	bankURL := envOr("BANK_URL", "http://127.0.0.1:9090")

	interval := 3 * time.Second
	if raw := os.Getenv("SETTLE_INTERVAL"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			interval = d
		}
	}

	db, err := sql.Open("postgres", dbURL)
	if err != nil {
		log.Fatalf("instance=%s open db: %v", instanceID, err)
	}
	defer db.Close()

	db.SetMaxOpenConns(15)
	db.SetMaxIdleConns(15)
	db.SetConnMaxLifetime(10 * time.Minute)

	if err := db.Ping(); err != nil {
		log.Fatalf("instance=%s ping db: %v", instanceID, err)
	}

	srv := &Server{
		db:         db,
		bankURL:    bankURL,
		instanceID: instanceID,
		interval:   interval,
		httpClient: &http.Client{Timeout: 10 * time.Second},
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	go srv.startScheduler(ctx)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", srv.handleHealth)
	mux.HandleFunc("POST /orders", srv.handleCreateOrder)
	mux.HandleFunc("GET /sellers/{id}/payouts", srv.handleSellerPayouts)
	mux.HandleFunc("GET /runs", srv.handleRuns)

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.withLogging(mux),
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	log.Printf("instance=%s started addr=%s interval=%s", instanceID, addr, interval)
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("instance=%s serve: %v", instanceID, err)
	}
}
