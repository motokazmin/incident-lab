// shop — витрина каталога интернет-магазина поверх Redis (:6379) и прайсинга (:9090).
package main

import (
	"encoding/json"
	"log"
	"net/http"
	_ "net/http/pprof"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	pricingURL = "http://127.0.0.1:9090"
	redisAddr  = "127.0.0.1:6379"
)

type server struct {
	rdb    *redis.Client
	client *http.Client
}

func main() {
	go func() {
		log.Println("pprof слушает :6060")
		_ = http.ListenAndServe("127.0.0.1:6060", nil)
	}()

	rdb := redis.NewClient(&redis.Options{
		Addr:         redisAddr,
		PoolSize:     32,
		DialTimeout:  500 * time.Millisecond,
		ReadTimeout:  500 * time.Millisecond,
		WriteTimeout: 500 * time.Millisecond,
	})

	tr := &http.Transport{
		MaxConnsPerHost:     32,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
	}
	s := &server{
		rdb:    rdb,
		client: &http.Client{Transport: tr},
	}

	apiMux := http.NewServeMux()
	apiMux.HandleFunc("GET /categories/{id}", s.getCategory)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.health)
	mux.Handle("/", http.TimeoutHandler(apiMux, 1400*time.Millisecond, "timeout\n"))

	log.Println("shop слушает :8080")
	log.Fatal(http.ListenAndServe("127.0.0.1:8080", accessLog(mux)))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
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
		log.Printf("%s %s status=%d dur=%s", r.Method, r.URL.Path, sw.status, time.Since(start).Round(time.Millisecond))
	})
}
