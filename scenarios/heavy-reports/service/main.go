// shop — витрина интернет-магазина поверх внутреннего ядра ERP (:9090).
package main

import (
	"encoding/json"
	"log"
	"net/http"
	_ "net/http/pprof"
	"time"
)

const (
	erpURL          = "http://127.0.0.1:9090"
	maxConnsPerHost = 10 // у ERP предел 16 одновременных запросов, держим запас
)

type server struct {
	client *http.Client
}

func main() {
	go func() {
		log.Println("pprof слушает :6060")
		_ = http.ListenAndServe("127.0.0.1:6060", nil)
	}()

	tr := &http.Transport{
		MaxConnsPerHost:     maxConnsPerHost,
		MaxIdleConnsPerHost: maxConnsPerHost,
		IdleConnTimeout:     90 * time.Second,
	}
	s := &server{
		client: &http.Client{Transport: tr},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /products/{id}", s.getProduct)
	mux.HandleFunc("POST /orders", s.createOrder)
	mux.HandleFunc("GET /orders/{id}", s.getOrder)
	mux.HandleFunc("GET /reports/sales", s.salesReport)

	h := http.TimeoutHandler(mux, time.Second, "timeout\n")
	log.Println("shop слушает :8080")
	log.Fatal(http.ListenAndServe("127.0.0.1:8080", accessLog(h)))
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
