package dnsproto

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestServerResolveRotateAndDrop(t *testing.T) {
	srv, err := New("pricing.svc.internal", "127.0.0.11", "ok")
	if err != nil {
		t.Fatal(err)
	}
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcp, err := net.Listen("tcp", udp.LocalAddr().String())
	if err != nil {
		udp.Close()
		t.Fatal(err)
	}
	srv.Serve(udp, tcp)
	defer srv.Close()

	addr := udp.LocalAddr().String()
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 500 * time.Millisecond}).DialContext(ctx, network, addr)
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// 1. A-запись для pricing.svc.internal (Go запросит и A, и AAAA — оба должны пройти чисто).
	ips, err := resolver.LookupHost(ctx, "pricing.svc.internal")
	if err != nil {
		t.Fatalf("LookupHost: %v", err)
	}
	if len(ips) != 1 || ips[0] != "127.0.0.11" {
		t.Fatalf("got ips=%v, want [127.0.0.11]", ips)
	}

	// 2. Ротация IP.
	if err := srv.Set("pricing.svc.internal", "127.0.0.42"); err != nil {
		t.Fatal(err)
	}
	ips, err = resolver.LookupHost(ctx, "pricing.svc.internal")
	if err != nil {
		t.Fatalf("LookupHost after Set: %v", err)
	}
	if len(ips) != 1 || ips[0] != "127.0.0.42" {
		t.Fatalf("got ips=%v, want [127.0.0.42]", ips)
	}

	// 3. Неизвестный хост → NXDOMAIN.
	if _, err := resolver.LookupHost(ctx, "unknown.svc.internal"); err == nil {
		t.Fatal("expected error for unknown host")
	}

	// 4. Режим drop → таймаут и рост счётчика dropped.
	if err := srv.SetMode("drop"); err != nil {
		t.Fatal(err)
	}
	c, err := net.DialTimeout("udp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(150 * time.Millisecond))
	if _, err := c.Write(BuildQuery(0x1234, "pricing.svc.internal")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 512)
	if _, err := c.Read(buf); err == nil {
		t.Fatal("expected timeout in drop mode, got reply")
	}
	st := srv.Stats()
	if st.Mode != "drop" || st.Dropped < 1 {
		t.Fatalf("unexpected stats after drop: %+v", st)
	}
}
