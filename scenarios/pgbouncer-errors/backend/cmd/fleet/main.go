package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/lib/pq"
)

const (
	qProductA = `SELECT id, name, price, stock FROM products WHERE id = $1`
	qProductB = `SELECT price, stock FROM products WHERE id = $1 AND stock >= $2`
	qProductC = `SELECT id, name, price FROM products WHERE id = $1 AND price >= $2 AND stock >= $3`
)

func main() {
	mode := flag.String("mode", "probe", "daemon | probe | burst")
	dsn := flag.String("dsn", "postgres://app@127.0.0.1:6432/shop?sslmode=disable&connect_timeout=3", "DSN")
	conns := flag.Int("conns", 35, "number of client connections")
	dur := flag.Duration("dur", 12*time.Second, "duration for burst mode")
	ready := flag.String("ready", "/run/fleet.ready", "ready marker path for daemon")
	pidfile := flag.String("pidfile", "/run/pgbouncer/pgbouncer.pid", "pgbouncer pidfile for daemon")
	flag.Parse()

	switch *mode {
	case "daemon":
		runDaemon(*dsn, *conns, *ready, *pidfile)
	case "probe":
		runProbe(*dsn, *conns)
	case "burst":
		runBurst(*dsn, *conns, *dur)
	default:
		fmt.Fprintf(os.Stderr, "unknown mode %q\n", *mode)
		os.Exit(2)
	}
}

// runDaemon держит N клиентских соединений к PgBouncer открытыми и idle,
// имитируя соседние микросервисы/поды. Открывает соединения строго последовательно,
// чтобы в тихой фазе в PgBouncer использовалось ровно 1 серверное соединение.
func runDaemon(dsn string, n int, readyPath, pidfile string) {
	log.SetFlags(log.Ltime)
	openAll := func() (*sql.DB, []*sql.Conn) {
		for {
			db, err := sql.Open("postgres", dsn)
			if err != nil {
				time.Sleep(500 * time.Millisecond)
				continue
			}
			db.SetMaxOpenConns(n + 5)
			db.SetMaxIdleConns(n + 5)
			db.SetConnMaxLifetime(0)
			db.SetConnMaxIdleTime(0)

			list := make([]*sql.Conn, 0, n)
			ok := true
			for i := 0; i < n; i++ {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				c, err := db.Conn(ctx)
				if err != nil {
					cancel()
					ok = false
					break
				}
				var one int
				err = c.QueryRowContext(ctx, "SELECT 1").Scan(&one)
				cancel()
				if err != nil {
					_ = c.Close()
					ok = false
					break
				}
				list = append(list, c)
			}
			if ok {
				return db, list
			}
			for _, c := range list {
				_ = c.Close()
			}
			_ = db.Close()
			time.Sleep(500 * time.Millisecond)
		}
	}

	readPID := func() string {
		b, err := os.ReadFile(pidfile)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}

	lastPID := readPID()
	db, list := openAll()
	_ = os.WriteFile(readyPath, []byte("ok\n"), 0o644)
	log.Printf("fleet daemon ready: %d idle connections (pgbouncer pid=%s)", len(list), lastPID)

	for {
		time.Sleep(1 * time.Second)
		cur := readPID()
		if cur != "" && cur != lastPID {
			log.Printf("pgbouncer pid changed %q -> %q, reconnecting %d clients", lastPID, cur, n)
			for _, c := range list {
				_ = c.Close()
			}
			_ = db.Close()
			lastPID = cur
			db, list = openAll()
			log.Printf("fleet daemon reconnected: %d idle connections", len(list))
		}
	}
}

type probeErr struct {
	mu     sync.Mutex
	code   string
	detail string
}

func (p *probeErr) record(err error) {
	if err == nil {
		return
	}
	code := classify(err)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.code == "" || priority(code) > priority(p.code) {
		p.code = code
		p.detail = singleLine(err.Error())
	}
}

func priority(code string) int {
	switch code {
	case "STMT_MODE":
		return 4
	case "PREPARE_ERR":
		return 3
	case "POOL_WAIT":
		return 2
	case "CONN_ERR":
		return 1
	default:
		return 0
	}
}

func classify(err error) string {
	s := strings.ToLower(err.Error())
	switch {
	case strings.Contains(s, "statement pooling mode") || strings.Contains(s, "transaction blocks not allowed"):
		return "STMT_MODE"
	case strings.Contains(s, "prepared statement") || strings.Contains(s, "bind message supplies") ||
		strings.Contains(s, "26000") || strings.Contains(s, "42p05") || strings.Contains(s, "08p01"):
		return "PREPARE_ERR"
	case strings.Contains(s, "query_wait_timeout") || strings.Contains(s, "too many clients") ||
		strings.Contains(s, "remaining connection slots") || strings.Contains(s, "server login failed") ||
		strings.Contains(s, "no more connections") || strings.Contains(s, "deadline exceeded") ||
		strings.Contains(s, "timeout") || strings.Contains(s, "canceled") ||
		strings.Contains(s, "bad connection") || strings.Contains(s, "unexpected eof") ||
		strings.Contains(s, "connection reset"):
		return "POOL_WAIT"
	default:
		return "CONN_ERR"
	}
}

func singleLine(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	if len(s) > 180 {
		return s[:180]
	}
	return s
}

func runProbe(dsn string, n int) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		fmt.Printf("STATUS=CONN_ERR OK=0 FAIL=1 CONNS=0 DETAIL=%s\n", singleLine(err.Error()))
		os.Exit(0)
	}
	db.SetMaxOpenConns(n + 5)
	db.SetMaxIdleConns(n + 5)
	db.SetConnMaxLifetime(0)

	// Открываем N соединений параллельно и держим их все открытыми до финиша.
	// Закрытие сокетов оставляем ОС на os.Exit(0), а сторожевой таймер 8 с защищает
	// от вечного ожидания в lib/pq при query_wait_timeout = 0 (lib/pq шлёт CancelRequest,
	// но PgBouncer в cl_waiting без серверного слота не отменяет запрос).
	conns := make([]*sql.Conn, n)
	var opened atomic.Int64
	var okCount, failCount atomic.Int64
	var firstErr probeErr

	watch := time.AfterFunc(8*time.Second, func() {
		firstErr.mu.Lock()
		code, detail := firstErr.code, firstErr.detail
		firstErr.mu.Unlock()
		if code == "" {
			code = "POOL_WAIT"
			detail = "clients blocked waiting for server slot (query_wait_timeout=0)"
		}
		fmt.Printf("STATUS=%s OK=%d FAIL=%d CONNS=%d DETAIL=%s\n",
			code, okCount.Load(), max(failCount.Load(), 1), opened.Load(), detail)
		os.Exit(0)
	})
	defer watch.Stop()

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			c, err := db.Conn(ctx)
			cancel()
			if err != nil {
				failCount.Add(1)
				firstErr.record(err)
				return
			}
			conns[idx] = c
			opened.Add(1)
		}(i)
	}
	wg.Wait()

	// Все открытые соединения параллельно: 1) транзакция BEGIN..COMMIT, 2) 3 named prepared statements, 3) 6 раундов.
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		if conns[i] == nil {
			continue
		}
		wg.Add(1)
		go func(idx int, c *sql.Conn) {
			defer wg.Done()
			<-start

			// 1. Короткая транзакция: ловит pool_mode = statement и нехватку слотов в session mode.
			// Таймаут 5 с > query_wait_timeout (3 с), чтобы PgBouncer успел вернуть честное сообщение.
			txCtx, txCancel := context.WithTimeout(context.Background(), 5*time.Second)
			tx, err := c.BeginTx(txCtx, nil)
			if err != nil {
				txCancel()
				failCount.Add(1)
				firstErr.record(err)
				return
			}
			var cnt int
			err = tx.QueryRowContext(txCtx, "SELECT count(*) FROM products WHERE id = 1").Scan(&cnt)
			if err != nil {
				_ = tx.Rollback()
				txCancel()
				failCount.Add(1)
				firstErr.record(err)
				return
			}
			if err := tx.Commit(); err != nil {
				txCancel()
				failCount.Add(1)
				firstErr.record(err)
				return
			}
			txCancel()

			// 2. Три разных named prepared statements в разном порядке по idx % 3,
			// чтобы даже на 1 серверном соединении имена "1"/"2"/"3" сталкивались.
			type prep struct {
				kind int
				stmt *sql.Stmt
			}
			order := [][3]int{{0, 1, 2}, {1, 2, 0}, {2, 0, 1}}[idx%3]
			queries := [3]string{qProductA, qProductB, qProductC}
			stmts := make([]prep, 0, 3)
			for _, k := range order {
				pctx, pcancel := context.WithTimeout(context.Background(), 5*time.Second)
				s, err := c.PrepareContext(pctx, queries[k])
				pcancel()
				if err != nil {
					failCount.Add(1)
					firstErr.record(err)
					return
				}
				stmts = append(stmts, prep{kind: k, stmt: s})
			}

			// 3. 6 раундов выполнения всех 3 prepared statements с удержанием всех 35 клиентских соединений.
			for round := 0; round < 6; round++ {
				prodID := (idx+round)%50 + 1
				for _, p := range stmts {
					qctx, qcancel := context.WithTimeout(context.Background(), 5*time.Second)
					var err error
					switch p.kind {
					case 0:
						var id, price, stock int
						var name string
						err = p.stmt.QueryRowContext(qctx, prodID).Scan(&id, &name, &price, &stock)
					case 1:
						var price, stock int
						err = p.stmt.QueryRowContext(qctx, prodID, 0).Scan(&price, &stock)
					case 2:
						var id, price int
						var name string
						err = p.stmt.QueryRowContext(qctx, prodID, 0, 0).Scan(&id, &name, &price)
					}
					qcancel()
					if err != nil {
						failCount.Add(1)
						firstErr.record(err)
						return
					}
					okCount.Add(1)
				}
			}
		}(i, conns[i])
	}
	close(start)
	wg.Wait()

	watch.Stop()
	status := firstErr.code
	if status == "" {
		if opened.Load() < int64(n) || failCount.Load() > 0 {
			status = "CONN_ERR"
		} else {
			status = "OK"
		}
	}
	fmt.Printf("STATUS=%s OK=%d FAIL=%d CONNS=%d DETAIL=%s\n",
		status, okCount.Load(), failCount.Load(), opened.Load(), firstErr.detail)
	os.Exit(0)
}

func runBurst(dsn string, n int, dur time.Duration) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		fmt.Printf("STATUS=CONN_ERR OK=0 FAIL=1 CONNS=0 DETAIL=%s\n", singleLine(err.Error()))
		os.Exit(0)
	}
	db.SetMaxOpenConns(n + 5)
	db.SetMaxIdleConns(n + 5)
	db.SetConnMaxLifetime(0)

	conns := make([]*sql.Conn, n)
	var opened, okCount, failCount atomic.Int64
	var firstErr probeErr

	watch := time.AfterFunc(dur+6*time.Second, func() {
		firstErr.mu.Lock()
		code, detail := firstErr.code, firstErr.detail
		firstErr.mu.Unlock()
		if code == "" {
			code = "POOL_WAIT"
			detail = "fleet burst blocked waiting for server slot (query_wait_timeout=0)"
		}
		fmt.Printf("STATUS=%s OK=%d FAIL=%d CONNS=%d DETAIL=%s\n",
			code, okCount.Load(), max(failCount.Load(), 1), opened.Load(), detail)
		os.Exit(0)
	})
	defer watch.Stop()

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			c, err := db.Conn(ctx)
			cancel()
			if err != nil {
				failCount.Add(1)
				firstErr.record(err)
				return
			}
			conns[idx] = c
			opened.Add(1)
		}(i)
	}
	wg.Wait()

	deadline := time.Now().Add(dur)
	for i := 0; i < n; i++ {
		if conns[i] == nil {
			continue
		}
		wg.Add(1)
		go func(idx int, c *sql.Conn) {
			defer wg.Done()
			q1, q2 := qProductA, qProductB
			if idx%2 == 1 {
				q1, q2 = qProductB, qProductA
			}
			pctx, pcancel := context.WithTimeout(context.Background(), 3*time.Second)
			s1, err := c.PrepareContext(pctx, q1)
			pcancel()
			if err != nil {
				failCount.Add(1)
				firstErr.record(err)
				return
			}

			pctx2, pcancel2 := context.WithTimeout(context.Background(), 3*time.Second)
			s2, err := c.PrepareContext(pctx2, q2)
			pcancel2()
			if err != nil {
				failCount.Add(1)
				firstErr.record(err)
				return
			}

			for step := 0; time.Now().Before(deadline); step++ {
				prodID := (idx+step)%50 + 1
				qctx, qcancel := context.WithTimeout(context.Background(), 3*time.Second)
				var err error
				if (idx+step)%2 == 0 {
					var id, price, stock int
					var name string
					if idx%2 == 0 {
						err = s1.QueryRowContext(qctx, prodID).Scan(&id, &name, &price, &stock)
					} else {
						err = s2.QueryRowContext(qctx, prodID).Scan(&id, &name, &price, &stock)
					}
				} else {
					var price, stock int
					if idx%2 == 0 {
						err = s2.QueryRowContext(qctx, prodID, 0).Scan(&price, &stock)
					} else {
						err = s1.QueryRowContext(qctx, prodID, 0).Scan(&price, &stock)
					}
				}
				qcancel()
				if err != nil {
					failCount.Add(1)
					firstErr.record(err)
					return
				}
				okCount.Add(1)
				time.Sleep(150 * time.Millisecond)
			}
		}(i, conns[i])
	}
	wg.Wait()

	watch.Stop()
	status := firstErr.code
	if status == "" {
		if opened.Load() < int64(n) || failCount.Load() > 0 {
			status = "CONN_ERR"
		} else {
			status = "OK"
		}
	}
	fmt.Printf("STATUS=%s OK=%d FAIL=%d CONNS=%d DETAIL=%s\n",
		status, okCount.Load(), failCount.Load(), opened.Load(), firstErr.detail)
	os.Exit(0)
}
