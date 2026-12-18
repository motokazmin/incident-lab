// shop — витрина интернет-магазина: карточки товаров и оформление заказов.
// Для расчёта бонусных баллов обращается к внешнему сервису loyalty (:9090).
package main

import (
	"encoding/json"
	"log"
	"net/http"
	_ "net/http/pprof"
	"sync/atomic"
	"time"
)

type server struct {
	loyalty     *loyaltyClient
	products    map[int]product
	nextOrderID atomic.Int64
}

func main() {
	go func() {
		log.Println("pprof слушает :6060")
		_ = http.ListenAndServe("127.0.0.1:6060", nil)
	}()

	s := &server{
		loyalty:  newLoyaltyClient(),
		products: buildCatalog(),
	}

	apiMux := http.NewServeMux()
	apiMux.HandleFunc("GET /products/{id}", s.getProduct)
	apiMux.HandleFunc("POST /orders", s.createOrder)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.Handle("/", http.TimeoutHandler(apiMux, 1200*time.Millisecond, "timeout\n"))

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
