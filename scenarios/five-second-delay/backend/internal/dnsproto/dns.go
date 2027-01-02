// Package dnsproto реализует минимальный авторитетный DNS-ответчик по RFC 1035
// (UDP и TCP) без внешних зависимостей. Поддерживает A, пустой NOERROR для AAAA
// и прочих типов известных имён, NXDOMAIN для неизвестных и режим blackhole (drop).
package dnsproto

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	typeA    uint16 = 1
	classIN  uint16 = 1
	rcodeOK  uint16 = 0
	rcodeNXD uint16 = 3
	rcodeFmt uint16 = 1

	defaultTTL uint32 = 1
)

// Stats — счётчики DNS-сервера для проверок.
type Stats struct {
	Mode     string `json:"mode"`
	IP       string `json:"ip"`
	Answered int64  `json:"answered"`
	Dropped  int64  `json:"dropped"`
}

// Server обслуживает DNS-запросы по UDP и TCP и умеет переключаться между
// нормальным ответом ("ok") и молчаливым отбрасыванием пакетов ("drop").
type Server struct {
	mu          sync.RWMutex
	records     map[string][4]byte
	defaultHost string
	mode        string

	answered atomic.Int64
	dropped  atomic.Int64

	udpConn net.PacketConn
	tcpLn   net.Listener
	closed  atomic.Bool
}

// New создаёт DNS-сервер с начальной A-записью и режимом ("ok" или "drop").
func New(host, ip, mode string) (*Server, error) {
	if mode != "ok" && mode != "drop" {
		return nil, errors.New("dnsproto: mode must be ok or drop")
	}
	s := &Server{
		records:     make(map[string][4]byte),
		defaultHost: normalize(host),
		mode:        mode,
	}
	if host != "" && ip != "" {
		if err := s.Set(host, ip); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func normalize(name string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
}

// Set обновляет или добавляет IPv4 A-запись для доменного имени.
func (s *Server) Set(host, ipStr string) error {
	parsed := net.ParseIP(strings.TrimSpace(ipStr)).To4()
	if parsed == nil {
		return errors.New("dnsproto: invalid IPv4 address")
	}
	var ip4 [4]byte
	copy(ip4[:], parsed)
	key := normalize(host)
	if key == "" {
		return errors.New("dnsproto: empty host")
	}
	s.mu.Lock()
	s.records[key] = ip4
	if s.defaultHost == "" {
		s.defaultHost = key
	}
	s.mu.Unlock()
	return nil
}

// SetMode переключает режим работы: "ok" или "drop".
func (s *Server) SetMode(mode string) error {
	if mode != "ok" && mode != "drop" {
		return errors.New("dnsproto: mode must be ok or drop")
	}
	s.mu.Lock()
	s.mode = mode
	s.mu.Unlock()
	return nil
}

// Stats возвращает снимок режима, текущего IP основного хоста и счётчиков.
func (s *Server) Stats() Stats {
	s.mu.RLock()
	mode := s.mode
	var ipStr string
	if ip4, ok := s.records[s.defaultHost]; ok {
		ipStr = net.IP(ip4[:]).String()
	}
	s.mu.RUnlock()
	return Stats{
		Mode:     mode,
		IP:       ipStr,
		Answered: s.answered.Load(),
		Dropped:  s.dropped.Load(),
	}
}

// Serve запускает UDP- и TCP-обработчики на уже открытых слушателях.
func (s *Server) Serve(udp net.PacketConn, tcp net.Listener) {
	s.udpConn = udp
	s.tcpLn = tcp
	go s.serveUDP(udp)
	go s.serveTCP(tcp)
}

// Close останавливает UDP и TCP слушатели.
func (s *Server) Close() error {
	s.closed.Store(true)
	var firstErr error
	if s.udpConn != nil {
		if err := s.udpConn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.tcpLn != nil {
		if err := s.tcpLn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *Server) isDrop() bool {
	s.mu.RLock()
	drop := s.mode == "drop"
	s.mu.RUnlock()
	return drop
}

func (s *Server) serveUDP(pc net.PacketConn) {
	buf := make([]byte, 4096)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			if s.closed.Load() {
				return
			}
			continue
		}
		if s.isDrop() {
			s.dropped.Add(1)
			continue
		}
		resp := s.HandlePacket(buf[:n])
		if len(resp) > 0 {
			_, _ = pc.WriteTo(resp, addr)
		}
	}
}

func (s *Server) serveTCP(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if s.closed.Load() {
				return
			}
			continue
		}
		go s.handleTCPConn(conn)
	}
}

func (s *Server) handleTCPConn(conn net.Conn) {
	defer conn.Close()
	if s.isDrop() {
		s.dropped.Add(1)
		// Держим соединение открытым без ответа, пока клиент сам не уйдёт по таймауту.
		_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
		_, _ = io.Copy(io.Discard, conn)
		return
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	var lenBuf [2]byte
	for {
		if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
			return
		}
		msgLen := int(binary.BigEndian.Uint16(lenBuf[:]))
		if msgLen == 0 || msgLen > 4096 {
			return
		}
		req := make([]byte, msgLen)
		if _, err := io.ReadFull(conn, req); err != nil {
			return
		}
		if s.isDrop() {
			s.dropped.Add(1)
			_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
			_, _ = io.Copy(io.Discard, conn)
			return
		}
		resp := s.HandlePacket(req)
		if len(resp) == 0 {
			return
		}
		binary.BigEndian.PutUint16(lenBuf[:], uint16(len(resp)))
		if _, err := conn.Write(lenBuf[:]); err != nil {
			return
		}
		if _, err := conn.Write(resp); err != nil {
			return
		}
	}
}

// HandlePacket разбирает один DNS-запрос и собирает ответ по RFC 1035.
func (s *Server) HandlePacket(req []byte) []byte {
	if len(req) < 12 {
		return nil
	}
	id := binary.BigEndian.Uint16(req[0:2])
	reqFlags := binary.BigEndian.Uint16(req[2:4])
	// Игнорируем пакеты с флагом QR=1 (ответы).
	if reqFlags&0x8000 != 0 {
		return nil
	}
	qdCount := binary.BigEndian.Uint16(req[4:6])
	rd := reqFlags & 0x0100
	if qdCount == 0 {
		return buildHeaderOnly(id, 0x8480|rd|rcodeFmt)
	}
	qname, nextOff, ok := parseName(req, 12)
	if !ok || nextOff+4 > len(req) {
		return buildHeaderOnly(id, 0x8480|rd|rcodeFmt)
	}
	qtype := binary.BigEndian.Uint16(req[nextOff : nextOff+2])
	qclass := binary.BigEndian.Uint16(req[nextOff+2 : nextOff+4])
	questionWire := req[12 : nextOff+4]

	key := normalize(qname)
	s.mu.RLock()
	ip4, exists := s.records[key]
	s.mu.RUnlock()

	s.answered.Add(1)

	// QR=1 (0x8000), AA=1 (0x0400), RA=1 (0x0080) + RD из запроса.
	baseFlags := uint16(0x8480) | rd
	if !exists {
		return buildResponse(id, baseFlags|rcodeNXD, questionWire, nil)
	}
	if qtype == typeA && qclass == classIN {
		return buildResponse(id, baseFlags|rcodeOK, questionWire, &ip4)
	}
	// Известное имя, но другой тип (например, AAAA): NOERROR с пустым ответом (NODATA).
	return buildResponse(id, baseFlags|rcodeOK, questionWire, nil)
}

func buildHeaderOnly(id, flags uint16) []byte {
	out := make([]byte, 12)
	binary.BigEndian.PutUint16(out[0:2], id)
	binary.BigEndian.PutUint16(out[2:4], flags)
	return out
}

func buildResponse(id, flags uint16, question []byte, ip4 *[4]byte) []byte {
	ansLen := 0
	anCount := uint16(0)
	if ip4 != nil {
		ansLen = 16 // 2 (ptr) + 2 (type) + 2 (class) + 4 (ttl) + 2 (rdlen) + 4 (ipv4)
		anCount = 1
	}
	out := make([]byte, 12+len(question)+ansLen)
	binary.BigEndian.PutUint16(out[0:2], id)
	binary.BigEndian.PutUint16(out[2:4], flags)
	binary.BigEndian.PutUint16(out[4:6], 1)       // QDCOUNT
	binary.BigEndian.PutUint16(out[6:8], anCount) // ANCOUNT
	binary.BigEndian.PutUint16(out[8:10], 0)      // NSCOUNT
	binary.BigEndian.PutUint16(out[10:12], 0)     // ARCOUNT
	copy(out[12:], question)
	if ip4 != nil {
		off := 12 + len(question)
		binary.BigEndian.PutUint16(out[off:off+2], 0xC00C) // pointer на QNAME в смещении 12
		binary.BigEndian.PutUint16(out[off+2:off+4], typeA)
		binary.BigEndian.PutUint16(out[off+4:off+6], classIN)
		binary.BigEndian.PutUint32(out[off+6:off+10], defaultTTL)
		binary.BigEndian.PutUint16(out[off+10:off+12], 4)
		copy(out[off+12:off+16], ip4[:])
	}
	return out
}

// parseName разбирает доменное имя в wire-формате с защитой от зацикливания.
func parseName(msg []byte, offset int) (string, int, bool) {
	var labels []string
	cur := offset
	nextOff := -1
	jumped := false
	for steps := 0; steps < 128; steps++ {
		if cur >= len(msg) {
			return "", 0, false
		}
		l := int(msg[cur])
		if l == 0 {
			if !jumped {
				nextOff = cur + 1
			}
			return strings.Join(labels, "."), nextOff, true
		}
		if l&0xC0 == 0xC0 {
			if cur+1 >= len(msg) {
				return "", 0, false
			}
			ptr := int(binary.BigEndian.Uint16(msg[cur:cur+2]) & 0x3FFF)
			if !jumped {
				nextOff = cur + 2
				jumped = true
			}
			cur = ptr
			continue
		}
		if l&0xC0 != 0 || cur+1+l > len(msg) {
			return "", 0, false
		}
		labels = append(labels, string(msg[cur+1:cur+1+l]))
		cur += 1 + l
	}
	return "", 0, false
}

// BuildQuery собирает минимальный DNS A-запрос (используется зондом и тестами).
func BuildQuery(id uint16, host string) []byte {
	name := normalize(host)
	parts := strings.Split(name, ".")
	qLen := 1 // завершающий ноль
	for _, p := range parts {
		if p != "" {
			qLen += 1 + len(p)
		}
	}
	out := make([]byte, 12+qLen+4)
	binary.BigEndian.PutUint16(out[0:2], id)
	binary.BigEndian.PutUint16(out[2:4], 0x0100) // RD=1
	binary.BigEndian.PutUint16(out[4:6], 1)      // QDCOUNT=1
	off := 12
	for _, p := range parts {
		if p == "" {
			continue
		}
		out[off] = byte(len(p))
		off++
		copy(out[off:], p)
		off += len(p)
	}
	out[off] = 0
	off++
	binary.BigEndian.PutUint16(out[off:off+2], typeA)
	binary.BigEndian.PutUint16(out[off+2:off+4], classIN)
	return out
}
