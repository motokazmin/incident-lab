// dns — локальный DNS-сервер сюжета с управляющим Unix-сокетом.
package main

import (
	"encoding/json"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"

	"five-second-delay-backend/internal/dnsproto"
)

func main() {
	listen := flag.String("listen", "127.0.0.53:53", "адрес UDP/TCP для DNS")
	sock := flag.String("sock", "/run/dns/primary.sock", "путь управляющего Unix-сокета")
	host := flag.String("host", "pricing.svc.internal", "начальное имя")
	ip := flag.String("ip", "127.0.0.11", "начальный IPv4")
	mode := flag.String("mode", "ok", "режим: ok или drop")
	ready := flag.String("ready", "", "файл-маркер готовности")
	flag.Parse()

	srv, err := dnsproto.New(*host, *ip, *mode)
	if err != nil {
		log.Fatal(err)
	}

	udp, err := net.ListenPacket("udp4", *listen)
	if err != nil {
		log.Fatalf("udp listen %s: %v", *listen, err)
	}
	tcp, err := net.Listen("tcp4", *listen)
	if err != nil {
		log.Fatalf("tcp listen %s: %v", *listen, err)
	}
	srv.Serve(udp, tcp)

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
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(srv.Stats())
	})
	mux.HandleFunc("POST /mode", func(w http.ResponseWriter, r *http.Request) {
		val := r.URL.Query().Get("value")
		if err := srv.SetMode(val); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(srv.Stats())
	})
	mux.HandleFunc("POST /set", func(w http.ResponseWriter, r *http.Request) {
		h := r.URL.Query().Get("host")
		if h == "" {
			h = *host
		}
		addr := r.URL.Query().Get("ip")
		if err := srv.Set(h, addr); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(srv.Stats())
	})

	if *ready != "" {
		if err := os.WriteFile(*ready, []byte("ok\n"), 0o644); err != nil {
			log.Fatal(err)
		}
	}
	log.Printf("dns слушает %s (mode=%s, host=%s->%s, sock=%s)", *listen, *mode, *host, *ip, *sock)
	log.Fatal(http.Serve(adminLn, mux))
}
