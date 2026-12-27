// auth — сервис сессий и refresh-токенов интернет-магазина поверх Redis (:6379).
package main

import (
	"encoding/json"
	"log"
	"net/http"
	_ "net/http/pprof"
	"time"

	"github.com/redis/go-redis/v9"
)

const redisAddr = "127.0.0.1:6379"

type server struct {
	rdb *redis.Client
}

func main() {
	go func() {
		log.Println("pprof слушает :6060")
		_ = http.ListenAndServe("127.0.0.1:6060", nil)
	}()

	rdb := redis.NewClient(&redis.Options{
		Addr:         redisAddr,
		PoolSize:     32,
		MaxRetries:   -1,
		DialTimeout:  500 * time.Millisecond,
		ReadTimeout:  3 * time.Second,
		WriteTimeout: 3 * time.Second,
	})

	s := &server{rdb: rdb}

	hotMux := http.NewServeMux()
	hotMux.HandleFunc("GET /sessions/{sid}", s.getSession)
	hotMux.HandleFunc("GET /refresh/{sid}", s.getRefresh)
	hotMux.HandleFunc("POST /sessions", s.createSession)

	adminMux := http.NewServeMux()
	adminMux.HandleFunc("POST /users/{uid}/logout-all", s.logoutAll)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.health)
	mux.Handle("POST /users/{uid}/logout-all", http.TimeoutHandler(adminMux, 5*time.Second, "timeout\n"))
	mux.Handle("/", http.TimeoutHandler(hotMux, 100*time.Millisecond, "timeout\n"))

	log.Println("auth слушает :8080")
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
