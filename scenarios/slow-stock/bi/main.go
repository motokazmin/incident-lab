// bi-exporter — внешний процесс аналитики (чужая система, вне /srv/app).
// В обычном режиме подключается под bi_reader, открывает транзакцию с SELECT по stock
// и зависает в idle in transaction; при обрыве переподключается через 3 секунды.
// В режиме -probe проверяет, что bi_reader может быстро читать stock и что PostgreSQL
// сам обрывает зависшую транзакцию (SQLSTATE 25P03 или 25P04) в пределах -wait.
package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"time"
)

const (
	pgSocket = "/run/postgresql/.s.PGSQL.5432"
	pgUser   = "bi_reader"
	pgDB     = "shop"
	pgApp    = "bi-exporter"
)

type pgError struct {
	Severity string
	Code     string
	Message  string
}

func (e *pgError) Error() string {
	return fmt.Sprintf("%s %s: %s", e.Severity, e.Code, e.Message)
}

func main() {
	probe := flag.Bool("probe", false, "проверить чтение и обрыв зависшей транзакции")
	wait := flag.Duration("wait", 16*time.Second, "сколько ждать обрыва в режиме -probe")
	flag.Parse()

	if *probe {
		os.Exit(runProbe(*wait))
	}
	runExporter()
}

func runExporter() {
	log.SetFlags(log.LstdFlags)
	for {
		if err := holdOnce(); err != nil {
			log.Printf("bi-exporter: %v", err)
		}
		time.Sleep(3 * time.Second)
	}
}

func holdOnce() error {
	conn, err := connectPG(5 * time.Second)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer conn.Close()

	if err := simpleQuery(conn, "BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ; SELECT count(*), sum(qty) FROM stock;", 5*time.Second); err != nil {
		return fmt.Errorf("begin/select: %w", err)
	}
	log.Printf("bi-exporter: транзакция открыта, ждём внешнюю выгрузку")

	// Блокирующее чтение без дедлайна: просыпаемся мгновенно, как только PostgreSQL
	// пришлёт ErrorResponse (idle_in_transaction_session_timeout / pg_terminate_backend) или закроет сокет.
	_ = conn.SetReadDeadline(time.Time{})
	for {
		typ, payload, err := readMsg(conn)
		if err != nil {
			return fmt.Errorf("disconnected: %w", err)
		}
		if typ == 'E' {
			return parseError(payload)
		}
	}
}

func runProbe(wait time.Duration) int {
	// Шаг 1: быстрый autocommit SELECT под bi_reader (ловит DROP ROLE / REVOKE / statement_timeout=1ms).
	conn1, err := connectPG(3 * time.Second)
	if err != nil {
		fmt.Printf("READ_ERR %s %s\n", errCode(err), err.Error())
		return 0
	}
	err = simpleQuery(conn1, "SELECT count(*), sum(qty) FROM stock;", 3*time.Second)
	conn1.Close()
	if err != nil {
		fmt.Printf("READ_ERR %s %s\n", errCode(err), err.Error())
		return 0
	}

	// Шаг 2: открываем зависшую транзакцию и ждём обрыва от PostgreSQL.
	conn2, err := connectPG(3 * time.Second)
	if err != nil {
		fmt.Printf("READ_ERR %s %s\n", errCode(err), err.Error())
		return 0
	}
	defer conn2.Close()

	if err := simpleQuery(conn2, "BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ; SELECT count(*), sum(qty) FROM stock;", 3*time.Second); err != nil {
		fmt.Printf("READ_ERR %s %s\n", errCode(err), err.Error())
		return 0
	}

	start := time.Now()
	_ = conn2.SetReadDeadline(start.Add(wait))
	for {
		typ, payload, err := readMsg(conn2)
		dur := time.Since(start).Milliseconds()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				fmt.Printf("ALIVE %d\n", dur)
				return 0
			}
			fmt.Printf("EOF %d %v\n", dur, err)
			return 0
		}
		if typ == 'E' {
			pe := parseError(payload)
			fmt.Printf("TERMINATED %s %d %s\n", pe.Code, dur, pe.Message)
			return 0
		}
	}
}

func connectPG(timeout time.Duration) (net.Conn, error) {
	conn, err := net.DialTimeout("unix", pgSocket, timeout)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))

	var body bytes.Buffer
	writeCString(&body, "user")
	writeCString(&body, pgUser)
	writeCString(&body, "database")
	writeCString(&body, pgDB)
	writeCString(&body, "application_name")
	writeCString(&body, pgApp)
	body.WriteByte(0)

	var msg bytes.Buffer
	_ = binary.Write(&msg, binary.BigEndian, uint32(8+body.Len()))
	_ = binary.Write(&msg, binary.BigEndian, uint32(196608)) // protocol 3.0
	msg.Write(body.Bytes())

	if _, err := conn.Write(msg.Bytes()); err != nil {
		conn.Close()
		return nil, err
	}

	for {
		typ, payload, err := readMsg(conn)
		if err != nil {
			conn.Close()
			return nil, err
		}
		switch typ {
		case 'R':
			if len(payload) < 4 || binary.BigEndian.Uint32(payload[:4]) != 0 {
				conn.Close()
				return nil, fmt.Errorf("unexpected auth method")
			}
		case 'E':
			conn.Close()
			return nil, parseError(payload)
		case 'Z':
			_ = conn.SetDeadline(time.Time{})
			return conn, nil
		}
	}
}

func simpleQuery(conn net.Conn, sql string, timeout time.Duration) error {
	_ = conn.SetDeadline(time.Now().Add(timeout))
	defer conn.SetDeadline(time.Time{})

	var msg bytes.Buffer
	msg.WriteByte('Q')
	_ = binary.Write(&msg, binary.BigEndian, uint32(4+len(sql)+1))
	msg.WriteString(sql)
	msg.WriteByte(0)

	if _, err := conn.Write(msg.Bytes()); err != nil {
		return err
	}

	var firstErr error
	for {
		typ, payload, err := readMsg(conn)
		if err != nil {
			if firstErr != nil {
				return firstErr
			}
			return err
		}
		switch typ {
		case 'E':
			pe := parseError(payload)
			if firstErr == nil {
				firstErr = pe
			}
			if pe.Severity == "FATAL" || pe.Severity == "PANIC" {
				return firstErr
			}
		case 'Z':
			return firstErr
		}
	}
}

func readMsg(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:5])
	if n < 4 || n > 16<<20 {
		return 0, nil, fmt.Errorf("bad pg message length %d", n)
	}
	payload := make([]byte, n-4)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return hdr[0], payload, nil
}

func parseError(payload []byte) *pgError {
	pe := &pgError{}
	for len(payload) > 0 {
		code := payload[0]
		payload = payload[1:]
		if code == 0 {
			break
		}
		i := bytes.IndexByte(payload, 0)
		if i < 0 {
			break
		}
		val := string(payload[:i])
		payload = payload[i+1:]
		switch code {
		case 'S', 'V':
			if pe.Severity == "" || code == 'V' {
				pe.Severity = val
			}
		case 'C':
			pe.Code = val
		case 'M':
			pe.Message = val
		}
	}
	return pe
}

func errCode(err error) string {
	var pe *pgError
	if errors.As(err, &pe) && pe.Code != "" {
		return pe.Code
	}
	return "CONN"
}

func writeCString(b *bytes.Buffer, s string) {
	b.WriteString(s)
	b.WriteByte(0)
}
