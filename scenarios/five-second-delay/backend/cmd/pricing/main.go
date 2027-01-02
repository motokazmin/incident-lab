// pricing — внутренний сервис цен, слушающий строго на одном локальном IP
// и поддерживающий переключение адреса (rotate) для проверки живого DNS.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type instance struct {
	ip       string
	version  int
	server   *http.Server
	requests atomic.Int64
}

type controller struct {
	mu       sync.Mutex
	cur      *instance
	port     int
	host     string
	dnsSocks []string
	totalReq atomic.Int64
}

func (c *controller) startInstance(ip string, version int) (*instance, error) {
	addr := fmt.Sprintf("%s:%d", ip, c.port)
	ln, err := net.Listen("tcp4", addr)
	if err != nil {
		return nil, err
	}
	inst := &instance{ip: ip, version: version}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /price/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(r.PathValue("id"))
		if err != nil || id < 1 || id > 10000 {
			http.Error(w, "bad id", http.StatusBadRequest)
			return
		}
		inst.requests.Add(1)
		c.totalReq.Add(1)
		priceCents := (1000 + id*37 + inst.version*100) * 10
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Connection", "close")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"product_id":  id,
			"price_cents": priceCents,
			"version":     inst.version,
			"instance":    inst.ip,
			"currency":    "RUB",
		})
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "close")
		fmt.Fprintln(w, "ok")
	})
	inst.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 3 * time.Second,
	}
	go func() {
		if err := inst.server.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("pricing serve %s: %v", addr, err)
		}
	}()
	return inst, nil
}

func (c *controller) updateDNS(ip string) error {
	var firstErr error
	for _, sock := range c.dnsSocks {
		if sock == "" {
			continue
		}
		client := &http.Client{
			Timeout: 2 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", sock)
				},
			},
		}
		q := url.Values{"host": {c.host}, "ip": {ip}}.Encode()
		req, err := http.NewRequest(http.MethodPost, "http://unix/set?"+q, nil)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			// Если legacy-dns был убит дежурным — primary всё равно нужно обновить, а ошибку вернём.
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK && firstErr == nil {
			firstErr = fmt.Errorf("dns %s: status %d", sock, resp.StatusCode)
		}
	}
	return firstErr
}

func (c *controller) pickIP(prev string) string {
	for range 32 {
		octet := 20 + rand.IntN(80) // 127.0.0.20 .. 127.0.0.99
		cand := fmt.Sprintf("127.0.0.%d", octet)
		if cand != prev {
			return cand
		}
	}
	if prev == "127.0.0.21" {
		return "127.0.0.22"
	}
	return "127.0.0.21"
}

func main() {
	ip := flag.String("ip", "127.0.0.11", "начальный IPv4")
	port := flag.Int("port", 9090, "порт")
	sock := flag.String("sock", "/run/pricing/admin.sock", "управляющий Unix-сокет")
	host := flag.String("host", "pricing.svc.internal", "DNS-имя сервиса")
	dnsCSV := flag.String("dns", "/run/dns/primary.sock,/run/dns/legacy.sock", "список Unix-сокетов DNS через запятую")
	ready := flag.String("ready", "", "файл-маркер готовности")
	flag.Parse()

	var socks []string
	for _, s := range strings.Split(*dnsCSV, ",") {
		if t := strings.TrimSpace(s); t != "" {
			socks = append(socks, t)
		}
	}
	ctrl := &controller{port: *port, host: *host, dnsSocks: socks}
	inst, err := ctrl.startInstance(*ip, 1)
	if err != nil {
		log.Fatalf("start pricing %s:%d: %v", *ip, *port, err)
	}
	ctrl.cur = inst

	if err := os.MkdirAll(filepath.Dir(*sock), 0o755); err != nil {
		log.Fatal(err)
	}
	_ = os.Remove(*sock)
	adminLn, err := net.Listen("unix", *sock)
	if err != nil {
		log.Fatalf("unix listen %s: %v", *sock, err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, _ *http.Request) {
		ctrl.mu.Lock()
		cur := ctrl.cur
		ctrl.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ip":               cur.ip,
			"version":          cur.version,
			"current_requests": cur.requests.Load(),
			"total_requests":   ctrl.totalReq.Load(),
		})
	})
	mux.HandleFunc("POST /rotate", func(w http.ResponseWriter, r *http.Request) {
		ctrl.mu.Lock()
		defer ctrl.mu.Unlock()
		old := ctrl.cur
		newIP := strings.TrimSpace(r.URL.Query().Get("ip"))
		if newIP == "" {
			newIP = ctrl.pickIP(old.ip)
		}
		if net.ParseIP(newIP).To4() == nil {
			http.Error(w, "invalid ip", http.StatusBadRequest)
			return
		}
		next, err := ctrl.startInstance(newIP, old.version+1)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		dnsErr := ctrl.updateDNS(newIP)
		ctrl.cur = next
		// Закрываем старый listener немедленно: клиенты со статическим IP получат ECONNREFUSED.
		_ = old.server.Close()
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"ip":      next.ip,
			"prev_ip": old.ip,
			"version": next.version,
		}
		if dnsErr != nil {
			resp["dns_warn"] = dnsErr.Error()
		}
		_ = json.NewEncoder(w).Encode(resp)
	})

	if *ready != "" {
		if err := os.WriteFile(*ready, []byte("ok\n"), 0o644); err != nil {
			log.Fatal(err)
		}
	}
	log.Printf("pricing слушает %s:%d (version=%d)", inst.ip, *port, inst.version)
	log.Fatal(http.Serve(adminLn, mux))
}
