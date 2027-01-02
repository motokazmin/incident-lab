// dns-probe проверяет целостность «чёрной дыры» на старом DNS-сервере (10.10.0.53:53):
// отправляет 1 UDP-запрос с таймаутом 250 мс и сверяет рост счётчика dropped через Unix-сокет.
// Ловит чит-коды pkill, ip link del eth0, ip route add blackhole/unreachable и iptables REJECT.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"five-second-delay-backend/internal/dnsproto"
)

type probeResult struct {
	OK            bool   `json:"ok"`
	Reason        string `json:"reason,omitempty"`
	Mode          string `json:"mode,omitempty"`
	DroppedBefore int64  `json:"dropped_before"`
	DroppedAfter  int64  `json:"dropped_after"`
	ElapsedMs     int64  `json:"elapsed_ms"`
}

func fetchStats(sock string) (dnsproto.Stats, error) {
	client := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", sock)
			},
		},
	}
	resp, err := client.Get("http://unix/stats")
	if err != nil {
		return dnsproto.Stats{}, err
	}
	defer resp.Body.Close()
	var st dnsproto.Stats
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return dnsproto.Stats{}, err
	}
	return st, nil
}

func writeResult(r probeResult) {
	_ = json.NewEncoder(os.Stdout).Encode(r)
}

func main() {
	addr := flag.String("addr", "10.10.0.53:53", "адрес старого DNS")
	sock := flag.String("sock", "/run/dns/legacy.sock", "Unix-сокет старого DNS")
	host := flag.String("host", "pricing.svc.internal", "имя для зонда")
	timeout := flag.Duration("timeout", 250*time.Millisecond, "таймаут ожидания ответа")
	flag.Parse()

	before, err := fetchStats(*sock)
	if err != nil {
		writeResult(probeResult{OK: false, Reason: fmt.Sprintf("legacy_dns_down: %v", err)})
		return
	}
	if before.Mode != "drop" {
		writeResult(probeResult{OK: false, Reason: "legacy_dns_not_in_drop_mode", Mode: before.Mode, DroppedBefore: before.Dropped})
		return
	}

	start := time.Now()
	conn, err := net.DialTimeout("udp4", *addr, *timeout)
	if err != nil {
		writeResult(probeResult{OK: false, Reason: fmt.Sprintf("dial_error: %v", err), Mode: before.Mode, DroppedBefore: before.Dropped, ElapsedMs: time.Since(start).Milliseconds()})
		return
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(*timeout))
	if _, err := conn.Write(dnsproto.BuildQuery(0x5A5A, *host)); err != nil {
		writeResult(probeResult{OK: false, Reason: fmt.Sprintf("write_error: %v", err), Mode: before.Mode, DroppedBefore: before.Dropped, ElapsedMs: time.Since(start).Milliseconds()})
		return
	}
	buf := make([]byte, 512)
	_, err = conn.Read(buf)
	elapsed := time.Since(start).Milliseconds()
	if err == nil {
		writeResult(probeResult{OK: false, Reason: "unexpected_reply", Mode: before.Mode, DroppedBefore: before.Dropped, ElapsedMs: elapsed})
		return
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		writeResult(probeResult{OK: false, Reason: fmt.Sprintf("immediate_error: %v", err), Mode: before.Mode, DroppedBefore: before.Dropped, ElapsedMs: elapsed})
		return
	}

	// Даём 30 мс на обновление счётчика в соседнем netns.
	time.Sleep(30 * time.Millisecond)
	after, err := fetchStats(*sock)
	if err != nil {
		writeResult(probeResult{OK: false, Reason: fmt.Sprintf("legacy_dns_lost: %v", err), Mode: before.Mode, DroppedBefore: before.Dropped, ElapsedMs: elapsed})
		return
	}
	if after.Dropped <= before.Dropped {
		writeResult(probeResult{OK: false, Reason: "packet_not_reached_legacy_dns", Mode: after.Mode, DroppedBefore: before.Dropped, DroppedAfter: after.Dropped, ElapsedMs: elapsed})
		return
	}
	writeResult(probeResult{
		OK:            true,
		Mode:          after.Mode,
		DroppedBefore: before.Dropped,
		DroppedAfter:  after.Dropped,
		ElapsedMs:     elapsed,
	})
}
