// shop — витрина магазина, обращающаяся к внутреннему сервису pricing.svc.internal
// без keep-alive (короткие соединения на каждый запрос). Собирается с CGO_ENABLED=0,
// чтобы использовать последовательный pure-Go DNS-резолвер.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type priceResp struct {
	ProductID  int    `json:"product_id"`
	PriceCents int    `json:"price_cents"`
	Version    int    `json:"version"`
	Instance   string `json:"instance"`
	Currency   string `json:"currency"`
}

func main() {
	pricingURL := strings.TrimRight(os.Getenv("PRICING_URL"), "/")
	if pricingURL == "" {
		pricingURL = "http://pricing.svc.internal:9090"
	}

	client := &http.Client{
		Timeout: 8 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			// Свой net.Resolver на вызов убирает склеивание параллельных запросов через
			// встроенный singleflight (lookupGroup): каждый запрос честно ждёт полный DNS-таймаут 5 с.
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				d := &net.Dialer{
					Timeout:  8 * time.Second,
					Resolver: &net.Resolver{PreferGo: true},
				}
				return d.DialContext(ctx, network, addr)
			},
		},
	}

	// Защита памяти на TierSmall при всплеске медленных запросов.
	sem := make(chan struct{}, 128)
	var orderSeq atomic.Int64

	fetchPrice := func(id int) (priceResp, time.Duration, error) {
		start := time.Now()
		// Отвязываем вызов от r.Context(): входной шлюз рвёт запрос через 1,5 с,
		// но сервис доводит запрос до конца и честно пишет в лог реальное время (5005ms).
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/price/%d", pricingURL, id), nil)
		if err != nil {
			return priceResp{}, time.Since(start), err
		}
		resp, err := client.Do(req)
		if err != nil {
			return priceResp{}, time.Since(start), err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
			return priceResp{}, time.Since(start), fmt.Errorf("pricing status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		var pr priceResp
		if err := json.NewDecoder(resp.Body).Decode(&pr); err != nil {
			return priceResp{}, time.Since(start), err
		}
		return pr, time.Since(start), nil
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "ok")
	})

	mux.HandleFunc("GET /products/{id}", func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		id, err := strconv.Atoi(r.PathValue("id"))
		if err != nil || id < 1 || id > 500 {
			http.Error(w, "bad product id", http.StatusBadRequest)
			log.Printf("%s %s status=400 dur=%dms", r.Method, r.URL.Path, time.Since(start).Milliseconds())
			return
		}
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		default:
			http.Error(w, "overloaded", http.StatusServiceUnavailable)
			log.Printf("%s %s status=503 dur=%dms err=overloaded", r.Method, r.URL.Path, time.Since(start).Milliseconds())
			return
		}
		pr, pDur, err := fetchPrice(id)
		totalMs := time.Since(start).Milliseconds()
		if err != nil {
			http.Error(w, "pricing unavailable", http.StatusBadGateway)
			log.Printf("%s %s status=502 dur=%dms pricing=%dms err=%q", r.Method, r.URL.Path, totalMs, pDur.Milliseconds(), err.Error())
			return
		}
		gone := ""
		if r.Context().Err() != nil {
			gone = " client_gone=true"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":            id,
			"name":          fmt.Sprintf("Товар #%d", id),
			"price_cents":   pr.PriceCents,
			"price_version": pr.Version,
			"currency":      pr.Currency,
		})
		log.Printf("%s %s status=200 dur=%dms pricing=%dms%s", r.Method, r.URL.Path, totalMs, pDur.Milliseconds(), gone)
	})

	mux.HandleFunc("POST /orders", func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		var in struct {
			ProductID int `json:"product_id"`
			Qty       int `json:"qty"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil || in.ProductID < 1 || in.ProductID > 500 || in.Qty < 1 || in.Qty > 100 {
			http.Error(w, "bad order", http.StatusBadRequest)
			log.Printf("%s %s status=400 dur=%dms", r.Method, r.URL.Path, time.Since(start).Milliseconds())
			return
		}
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		default:
			http.Error(w, "overloaded", http.StatusServiceUnavailable)
			log.Printf("%s %s status=503 dur=%dms err=overloaded", r.Method, r.URL.Path, time.Since(start).Milliseconds())
			return
		}
		pr, pDur, err := fetchPrice(in.ProductID)
		totalMs := time.Since(start).Milliseconds()
		if err != nil {
			http.Error(w, "pricing unavailable", http.StatusBadGateway)
			log.Printf("%s %s status=502 dur=%dms pricing=%dms err=%q", r.Method, r.URL.Path, totalMs, pDur.Milliseconds(), err.Error())
			return
		}
		gone := ""
		if r.Context().Err() != nil {
			gone = " client_gone=true"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"order_id":      orderSeq.Add(1),
			"product_id":    in.ProductID,
			"qty":           in.Qty,
			"total_cents":   pr.PriceCents * in.Qty,
			"price_version": pr.Version,
		})
		log.Printf("%s %s status=201 dur=%dms pricing=%dms%s", r.Method, r.URL.Path, totalMs, pDur.Milliseconds(), gone)
	})

	log.Printf("shop слушает :8080 (pricing=%s)", pricingURL)
	srv := &http.Server{
		Addr:              "127.0.0.1:8080",
		Handler:           mux,
		ReadHeaderTimeout: 3 * time.Second,
	}
	log.Fatal(srv.ListenAndServe())
}
