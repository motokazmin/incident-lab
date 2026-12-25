// Package breaker реализует размыкатель цепи (circuit breaker) с тремя состояниями:
// Closed (замкнут), Open (разомкнут на openFor), Half-Open (одна проба с probeInFlight).
package breaker

import (
	"errors"
	"sync"
	"time"
)

// ErrOpen возвращается, когда цепь разомкнута и вызов зависимости не выполняется.
var ErrOpen = errors.New("circuit breaker open")

type state int

const (
	closed state = iota
	open
	halfOpen
)

// Breaker отслеживает подряд идущие ошибки и размыкает цепь при достижении порога.
type Breaker struct {
	mu            sync.Mutex
	state         state
	failures      int
	openUntil     time.Time
	probeInFlight bool
	threshold     int
	openFor       time.Duration
}

// New создаёт размыкатель: threshold — сколько ошибок подряд открывают цепь,
// openFor — на сколько цепь остаётся разомкнутой до пробного запроса.
func New(threshold int, openFor time.Duration) *Breaker {
	if threshold < 1 {
		threshold = 1
	}
	return &Breaker{threshold: threshold, openFor: openFor}
}

// Allow сообщает, можно ли выполнить вызов зависимости. В Half-Open пропускает
// только один пробный запрос за раз.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case closed:
		return true
	case open:
		if time.Now().After(b.openUntil) {
			b.state = halfOpen
			b.probeInFlight = true
			return true
		}
		return false
	case halfOpen:
		if !b.probeInFlight {
			b.probeInFlight = true
			return true
		}
		return false
	}
	return false
}

// Success отмечает успешный ответ зависимости и замыкает цепь.
func (b *Breaker) Success() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state = closed
	b.failures = 0
	b.probeInFlight = false
}

// Failure отмечает ошибку зависимости и при достижении порога размыкает цепь.
func (b *Breaker) Failure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == open {
		return
	}
	if b.state == halfOpen {
		b.state = open
		b.openUntil = time.Now().Add(b.openFor)
		b.probeInFlight = false
		return
	}
	b.failures++
	if b.failures >= b.threshold {
		b.state = open
		b.openUntil = time.Now().Add(b.openFor)
		b.failures = 0
	}
}
