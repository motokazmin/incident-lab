// seed заполняет Redis предзагруженными сессиями и refresh-токенами на этапе docker build
// и сохраняет /var/lib/redis/dump.rdb. Ключи пишутся без TTL, чтобы кешированный образ
// диска не протухал со временем.
package main

import (
	"bufio"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
)

const (
	seedUsers   = 400000
	legacyFrom  = 70001
	legacyTo    = 70010
	createdAtMs = 1700000000000
	batchSize   = 1000
)

func main() {
	conn, err := net.Dial("tcp", "127.0.0.1:6379")
	if err != nil {
		log.Fatalf("dial redis: %v", err)
	}
	defer conn.Close()

	bw := bufio.NewWriterSize(conn, 256*1024)
	br := bufio.NewReaderSize(conn, 64*1024)
	pending := 0

	flush := func() {
		if pending == 0 {
			return
		}
		if err := bw.Flush(); err != nil {
			log.Fatalf("flush: %v", err)
		}
		for range pending {
			line, err := br.ReadString('\n')
			if err != nil || !strings.HasPrefix(line, "+OK") {
				log.Fatalf("unexpected reply %q: %v", line, err)
			}
		}
		pending = 0
	}

	writeSet := func(key, val string) {
		fmt.Fprintf(bw, "*3\r\n$3\r\nSET\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(key), key, len(val), val)
		pending++
		if pending >= batchSize {
			flush()
		}
	}

	addPair := func(uid int, suffix, device string) {
		sid := "u" + strconv.Itoa(uid) + "-" + suffix
		val := fmt.Sprintf(`{"sid":"%s","user_id":%d,"device":"%s","created_at":%d}`, sid, uid, device, createdAtMs)
		writeSet("shop:auth:session:"+sid, val)
		writeSet("shop:auth:refresh:"+sid, val)
	}

	for uid := 1; uid <= seedUsers; uid++ {
		addPair(uid, "01", "web")
	}
	for uid := legacyFrom; uid <= legacyTo; uid++ {
		addPair(uid, "02", "ios")
	}
	flush()

	// Сохраняем RDB на диск синхронно перед завершением контейнера сборки.
	if _, err := bw.WriteString("*1\r\n$4\r\nSAVE\r\n"); err != nil {
		log.Fatalf("write SAVE: %v", err)
	}
	if err := bw.Flush(); err != nil {
		log.Fatalf("flush SAVE: %v", err)
	}
	line, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "+OK") {
		log.Fatalf("SAVE failed %q: %v", line, err)
	}
	log.Printf("seeded %d users (%d keys), SAVE OK", seedUsers, seedUsers*2+(legacyTo-legacyFrom+1)*2)
}
