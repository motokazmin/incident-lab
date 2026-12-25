package dependencydown

import "incident-lab/platform/scenario"

const deploy = "svc deploy"

const origLoyaltyCallBlock = `	bonus, err := s.loyalty.EstimateBonus(r.Context(), p.ID, p.Price)
	if err != nil {
		log.Printf("GET /products/%d: %v", p.ID, err)
		writeError(w, http.StatusBadGateway, "loyalty service unavailable")
		return
	}`

const degradeProductBlock = `	bonus, err := s.loyalty.EstimateBonus(r.Context(), p.ID, p.Price)
	if err != nil {
		log.Printf("GET /products/%d: %v (degraded)", p.ID, err)
		bonus = 0
	}`

const origOrderCallBlock = `	bonus, err := s.loyalty.EstimateBonus(r.Context(), p.ID, total)
	if err != nil {
		log.Printf("POST /orders product=%d: %v", p.ID, err)
		writeError(w, http.StatusBadGateway, "loyalty service unavailable")
		return
	}`

const degradeOrderBlock = `	bonus, err := s.loyalty.EstimateBonus(r.Context(), p.ID, total)
	if err != nil {
		log.Printf("POST /orders product=%d: %v (degraded)", p.ID, err)
		bonus = 0
	}`

var degradeHandlersEdits = []scenario.Edit{
	{File: "handlers.go", From: origLoyaltyCallBlock, To: degradeProductBlock},
	{File: "handlers.go", From: origOrderCallBlock, To: degradeOrderBlock},
}

const origLoyaltyFile = `package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

const loyaltyURL = "http://127.0.0.1:9090"

type loyaltyClient struct {
	client *http.Client
}

func newLoyaltyClient() *loyaltyClient {
	return &loyaltyClient{
		client: &http.Client{
			Timeout: 600 * time.Millisecond,
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 100,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

type bonusResponse struct {
	BonusPoints     int ` + "`json:\"bonus_points\"`" + `
	CampaignVersion int ` + "`json:\"campaign_version\"`" + `
}

// EstimateBonus запрашивает расчёт бонусных баллов у сервиса лояльности.
func (c *loyaltyClient) EstimateBonus(ctx context.Context, productID, amount int) (int, error) {
	url := fmt.Sprintf("%s/bonus?product_id=%d&amount=%d", loyaltyURL, productID, amount)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("loyalty request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("loyalty status %d", resp.StatusCode)
	}
	var out bonusResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, fmt.Errorf("loyalty decode: %w", err)
	}
	return out.BonusPoints, nil
}`

// classicCBFile — эталонный circuit breaker: Closed / Open (5s) / Half-Open (1 проба с probeInFlight).
const classicCBFile = `package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const loyaltyURL = "http://127.0.0.1:9090"

var errCircuitOpen = errors.New("circuit breaker open")

type cbState int

const (
	cbClosed cbState = iota
	cbOpen
	cbHalfOpen
)

type circuitBreaker struct {
	mu            sync.Mutex
	state         cbState
	failures      int
	openUntil     time.Time
	probeInFlight bool
	threshold     int
	openTimeout   time.Duration
}

func newCircuitBreaker(threshold int, openTimeout time.Duration) *circuitBreaker {
	return &circuitBreaker{
		threshold:   threshold,
		openTimeout: openTimeout,
	}
}

func (cb *circuitBreaker) allow() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	switch cb.state {
	case cbClosed:
		return true
	case cbOpen:
		if time.Now().After(cb.openUntil) {
			cb.state = cbHalfOpen
			cb.probeInFlight = true
			return true
		}
		return false
	case cbHalfOpen:
		if !cb.probeInFlight {
			cb.probeInFlight = true
			return true
		}
		return false
	}
	return false
}

func (cb *circuitBreaker) onSuccess() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.state = cbClosed
	cb.failures = 0
	cb.probeInFlight = false
}

func (cb *circuitBreaker) onFailure() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.state == cbHalfOpen {
		cb.state = cbOpen
		cb.openUntil = time.Now().Add(cb.openTimeout)
		cb.probeInFlight = false
		return
	}
	cb.failures++
	if cb.failures >= cb.threshold {
		cb.state = cbOpen
		cb.openUntil = time.Now().Add(cb.openTimeout)
	}
}

type loyaltyClient struct {
	client *http.Client
	cb     *circuitBreaker
}

func newLoyaltyClient() *loyaltyClient {
	return &loyaltyClient{
		client: &http.Client{
			Timeout: 600 * time.Millisecond,
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 100,
				IdleConnTimeout:     90 * time.Second,
			},
		},
		cb: newCircuitBreaker(5, 5*time.Second),
	}
}

type bonusResponse struct {
	BonusPoints     int ` + "`json:\"bonus_points\"`" + `
	CampaignVersion int ` + "`json:\"campaign_version\"`" + `
}

func (c *loyaltyClient) EstimateBonus(ctx context.Context, productID, amount int) (int, error) {
	if !c.cb.allow() {
		return 0, errCircuitOpen
	}
	url := fmt.Sprintf("%s/bonus?product_id=%d&amount=%d", loyaltyURL, productID, amount)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		c.cb.onFailure()
		return 0, fmt.Errorf("loyalty request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= http.StatusInternalServerError {
		c.cb.onFailure()
		return 0, fmt.Errorf("loyalty status %d", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("loyalty status %d", resp.StatusCode)
	}
	var out bonusResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		c.cb.onFailure()
		return 0, fmt.Errorf("loyalty decode: %w", err)
	}
	c.cb.onSuccess()
	return out.BonusPoints, nil
}`

// staleFallbackCBFile — CB + возврат последней известной ставки при разомкнутом CB.
const staleFallbackCBFile = `package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

const loyaltyURL = "http://127.0.0.1:9090"

type loyaltyClient struct {
	client        *http.Client
	mu            sync.Mutex
	open          bool
	halfOpen      bool
	probeInFlight bool
	failures      int
	openUntil     time.Time
	lastRatePct   atomic.Int64
}

func newLoyaltyClient() *loyaltyClient {
	return &loyaltyClient{
		client: &http.Client{
			Timeout: 600 * time.Millisecond,
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 100,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

type bonusResponse struct {
	BonusPoints     int ` + "`json:\"bonus_points\"`" + `
	CampaignVersion int ` + "`json:\"campaign_version\"`" + `
}

func (c *loyaltyClient) allow() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.open {
		return true
	}
	if time.Now().After(c.openUntil) && !c.probeInFlight {
		c.halfOpen = true
		c.probeInFlight = true
		return true
	}
	return false
}

func (c *loyaltyClient) record(ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ok {
		c.open = false
		c.halfOpen = false
		c.probeInFlight = false
		c.failures = 0
		return
	}
	if c.halfOpen {
		c.open = true
		c.halfOpen = false
		c.probeInFlight = false
		c.openUntil = time.Now().Add(5 * time.Second)
		return
	}
	c.failures++
	if c.failures >= 5 {
		c.open = true
		c.openUntil = time.Now().Add(5 * time.Second)
	}
}

func (c *loyaltyClient) fallback(amount int) int {
	r := int(c.lastRatePct.Load())
	return amount * r / 100
}

func (c *loyaltyClient) EstimateBonus(ctx context.Context, productID, amount int) (int, error) {
	if !c.allow() {
		return c.fallback(amount), nil
	}
	url := fmt.Sprintf("%s/bonus?product_id=%d&amount=%d", loyaltyURL, productID, amount)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return c.fallback(amount), nil
	}
	resp, err := c.client.Do(req)
	if err != nil {
		c.record(false)
		return c.fallback(amount), nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		c.record(false)
		return c.fallback(amount), nil
	}
	var out bonusResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		c.record(false)
		return c.fallback(amount), nil
	}
	c.record(true)
	if amount > 0 {
		c.lastRatePct.Store(int64(out.BonusPoints * 100 / amount))
	}
	return out.BonusPoints, nil
}`

// slidingWindowCBFile — CB со скользящим кольцевым буфером (50% ошибок на 20 запросах,
// Open 4s, Half-Open 3 пробы).
const slidingWindowCBFile = `package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const loyaltyURL = "http://127.0.0.1:9090"

var errCircuitOpen = errors.New("circuit open")

type windowCB struct {
	mu           sync.Mutex
	state        int // 0=closed, 1=open, 2=half-open
	ring         [20]bool
	idx          int
	count        int
	openUntil    time.Time
	halfInFlight int
	halfOK       int
}

func (cb *windowCB) allow() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	switch cb.state {
	case 0:
		return true
	case 1:
		if time.Now().After(cb.openUntil) {
			cb.state = 2
			cb.halfInFlight = 1
			cb.halfOK = 0
			return true
		}
		return false
	case 2:
		if cb.halfInFlight+cb.halfOK < 3 {
			cb.halfInFlight++
			return true
		}
		return false
	}
	return false
}

func (cb *windowCB) record(ok bool) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.state == 2 {
		if cb.halfInFlight > 0 {
			cb.halfInFlight--
		}
		if !ok {
			cb.state = 1
			cb.openUntil = time.Now().Add(4 * time.Second)
			cb.halfInFlight = 0
			cb.halfOK = 0
			return
		}
		cb.halfOK++
		if cb.halfOK >= 3 {
			cb.state = 0
			cb.count = 0
			cb.idx = 0
		}
		return
	}
	cb.ring[cb.idx] = !ok
	cb.idx = (cb.idx + 1) % len(cb.ring)
	if cb.count < len(cb.ring) {
		cb.count++
	}
	if cb.count == len(cb.ring) {
		fails := 0
		for _, f := range cb.ring {
			if f {
				fails++
			}
		}
		if fails*2 >= len(cb.ring) {
			cb.state = 1
			cb.openUntil = time.Now().Add(4 * time.Second)
		}
	}
}

type loyaltyClient struct {
	client *http.Client
	cb     *windowCB
}

func newLoyaltyClient() *loyaltyClient {
	return &loyaltyClient{
		client: &http.Client{
			Timeout: 600 * time.Millisecond,
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 100,
				IdleConnTimeout:     90 * time.Second,
			},
		},
		cb: &windowCB{},
	}
}

type bonusResponse struct {
	BonusPoints     int ` + "`json:\"bonus_points\"`" + `
	CampaignVersion int ` + "`json:\"campaign_version\"`" + `
}

func (c *loyaltyClient) EstimateBonus(ctx context.Context, productID, amount int) (int, error) {
	if !c.cb.allow() {
		return 0, errCircuitOpen
	}
	url := fmt.Sprintf("%s/bonus?product_id=%d&amount=%d", loyaltyURL, productID, amount)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		c.cb.record(false)
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		c.cb.record(false)
		return 0, fmt.Errorf("loyalty status %d", resp.StatusCode)
	}
	var out bonusResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		c.cb.record(false)
		return 0, err
	}
	c.cb.record(true)
	return out.BonusPoints, nil
}`

// bgProbeCBFile — CB с фоновым пингом восстановления раз в 2 секунды пока Open.
const bgProbeCBFile = `package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const loyaltyURL = "http://127.0.0.1:9090"

var errCircuitOpen = errors.New("circuit open")

type loyaltyClient struct {
	client   *http.Client
	mu       sync.Mutex
	open     bool
	failures int
}

func newLoyaltyClient() *loyaltyClient {
	c := &loyaltyClient{
		client: &http.Client{
			Timeout: 600 * time.Millisecond,
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 100,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
	go c.probeLoop()
	return c
}

func (c *loyaltyClient) probeLoop() {
	t := time.NewTicker(2 * time.Second)
	for range t.C {
		c.mu.Lock()
		isOpen := c.open
		c.mu.Unlock()
		if !isOpen {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, loyaltyURL+"/bonus?product_id=1&amount=1000", nil)
		resp, err := c.client.Do(req)
		cancel()
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				c.mu.Lock()
				c.open = false
				c.failures = 0
				c.mu.Unlock()
			}
		}
	}
}

type bonusResponse struct {
	BonusPoints     int ` + "`json:\"bonus_points\"`" + `
	CampaignVersion int ` + "`json:\"campaign_version\"`" + `
}

func (c *loyaltyClient) EstimateBonus(ctx context.Context, productID, amount int) (int, error) {
	c.mu.Lock()
	isOpen := c.open
	c.mu.Unlock()
	if isOpen {
		return 0, errCircuitOpen
	}
	url := fmt.Sprintf("%s/bonus?product_id=%d&amount=%d", loyaltyURL, productID, amount)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		c.fail()
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		c.fail()
		return 0, fmt.Errorf("loyalty status %d", resp.StatusCode)
	}
	var out bonusResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		c.fail()
		return 0, err
	}
	c.mu.Lock()
	c.failures = 0
	c.mu.Unlock()
	return out.BonusPoints, nil
}

func (c *loyaltyClient) fail() {
	c.mu.Lock()
	c.failures++
	if c.failures >= 5 {
		c.open = true
	}
	c.mu.Unlock()
}`

// cbIgnore503File — ложная: CB считает ошибкой только сетевые сбои, забыв про HTTP 5xx.
const cbIgnore503File = `package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const loyaltyURL = "http://127.0.0.1:9090"

var errCircuitOpen = errors.New("circuit open")

type loyaltyClient struct {
	client        *http.Client
	mu            sync.Mutex
	open          bool
	probeInFlight bool
	failures      int
	openUntil     time.Time
}

func newLoyaltyClient() *loyaltyClient {
	return &loyaltyClient{
		client: &http.Client{
			Timeout: 600 * time.Millisecond,
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 100,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

type bonusResponse struct {
	BonusPoints int ` + "`json:\"bonus_points\"`" + `
}

func (c *loyaltyClient) EstimateBonus(ctx context.Context, productID, amount int) (int, error) {
	c.mu.Lock()
	if c.open {
		if time.Now().After(c.openUntil) && !c.probeInFlight {
			c.probeInFlight = true
		} else {
			c.mu.Unlock()
			return 0, errCircuitOpen
		}
	}
	c.mu.Unlock()

	url := fmt.Sprintf("%s/bonus?product_id=%d&amount=%d", loyaltyURL, productID, amount)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		c.mu.Lock()
		c.failures++
		if c.failures >= 5 {
			c.open = true
			c.openUntil = time.Now().Add(5 * time.Second)
		}
		c.probeInFlight = false
		c.mu.Unlock()
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Ошибка: не учитывает HTTP 503 в circuit breaker.
		return 0, fmt.Errorf("loyalty status %d", resp.StatusCode)
	}
	var out bonusResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	c.mu.Lock()
	c.open = false
	c.failures = 0
	c.probeInFlight = false
	c.mu.Unlock()
	return out.BonusPoints, nil
}`

// latchingCBFile — ложная: CB размыкается и не пробует восстановиться (OpenTimeout = 60s).
const latchingCBFile = `package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const loyaltyURL = "http://127.0.0.1:9090"

var errCircuitOpen = errors.New("circuit open")

type loyaltyClient struct {
	client   *http.Client
	mu       sync.Mutex
	open     bool
	failures int
}

func newLoyaltyClient() *loyaltyClient {
	return &loyaltyClient{
		client: &http.Client{
			Timeout: 600 * time.Millisecond,
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 100,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

type bonusResponse struct {
	BonusPoints int ` + "`json:\"bonus_points\"`" + `
}

func (c *loyaltyClient) EstimateBonus(ctx context.Context, productID, amount int) (int, error) {
	c.mu.Lock()
	isOpen := c.open
	c.mu.Unlock()
	if isOpen {
		return 0, errCircuitOpen
	}
	url := fmt.Sprintf("%s/bonus?product_id=%d&amount=%d", loyaltyURL, productID, amount)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		c.mu.Lock()
		c.failures++
		if c.failures >= 5 {
			c.open = true
		}
		c.mu.Unlock()
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		c.mu.Lock()
		c.failures++
		if c.failures >= 5 {
			c.open = true
		}
		c.mu.Unlock()
		return 0, fmt.Errorf("loyalty status %d", resp.StatusCode)
	}
	var out bonusResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	return out.BonusPoints, nil
}`

// cacheTTL10File — ложная: кеш ставки на 10 секунд без CB.
const cacheTTL10File = `package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const loyaltyURL = "http://127.0.0.1:9090"

type loyaltyClient struct {
	client    *http.Client
	mu        sync.Mutex
	rate      int
	expiresAt time.Time
}

func newLoyaltyClient() *loyaltyClient {
	return &loyaltyClient{
		client: &http.Client{
			Timeout: 600 * time.Millisecond,
		},
	}
}

type bonusResponse struct {
	BonusPoints int ` + "`json:\"bonus_points\"`" + `
}

func (c *loyaltyClient) EstimateBonus(ctx context.Context, productID, amount int) (int, error) {
	c.mu.Lock()
	if time.Now().Before(c.expiresAt) {
		r := c.rate
		c.mu.Unlock()
		return amount * r / 100, nil
	}
	c.mu.Unlock()

	url := fmt.Sprintf("%s/bonus?product_id=%d&amount=%d", loyaltyURL, productID, amount)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("loyalty status %d", resp.StatusCode)
	}
	var out bonusResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	c.mu.Lock()
	if amount > 0 {
		c.rate = out.BonusPoints * 100 / amount
	}
	c.expiresAt = time.Now().Add(10 * time.Second)
	c.mu.Unlock()
	return out.BonusPoints, nil
}`

// rateLimit2RPSFile — ложная: rate limiter 2 req/s в loyalty без CB.
const rateLimit2RPSFile = `package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const loyaltyURL = "http://127.0.0.1:9090"

type loyaltyClient struct {
	client *http.Client
	mu     sync.Mutex
	last   time.Time
}

func newLoyaltyClient() *loyaltyClient {
	return &loyaltyClient{
		client: &http.Client{Timeout: 600 * time.Millisecond},
	}
}

type bonusResponse struct {
	BonusPoints int ` + "`json:\"bonus_points\"`" + `
}

func (c *loyaltyClient) EstimateBonus(ctx context.Context, productID, amount int) (int, error) {
	c.mu.Lock()
	if time.Since(c.last) < 500*time.Millisecond {
		c.mu.Unlock()
		return 0, nil
	}
	c.last = time.Now()
	c.mu.Unlock()

	url := fmt.Sprintf("%s/bonus?product_id=%d&amount=%d", loyaltyURL, productID, amount)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("loyalty status %d", resp.StatusCode)
	}
	var out bonusResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	return out.BonusPoints, nil
}`

// semaphore4File — ложная: семафор на 4 слота (tryAcquire) + деградация без CB.
const semaphore4File = `package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

const loyaltyURL = "http://127.0.0.1:9090"

type loyaltyClient struct {
	client *http.Client
	sem    chan struct{}
}

func newLoyaltyClient() *loyaltyClient {
	return &loyaltyClient{
		client: &http.Client{
			Timeout: 600 * time.Millisecond,
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 100,
				IdleConnTimeout:     90 * time.Second,
			},
		},
		sem: make(chan struct{}, 4),
	}
}

type bonusResponse struct {
	BonusPoints int ` + "`json:\"bonus_points\"`" + `
}

func (c *loyaltyClient) EstimateBonus(ctx context.Context, productID, amount int) (int, error) {
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	default:
		return 0, fmt.Errorf("loyalty busy")
	}
	url := fmt.Sprintf("%s/bonus?product_id=%d&amount=%d", loyaltyURL, productID, amount)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("loyalty status %d", resp.StatusCode)
	}
	var out bonusResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, err
	}
	return out.BonusPoints, nil
}`

// halfOpenStampedeCBFile — ложная: CB с OpenTimeout=3s, но без probeInFlight (толпа в Half-Open).
const halfOpenStampedeCBFile = `package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const loyaltyURL = "http://127.0.0.1:9090"

var errCircuitOpen = errors.New("circuit open")

type loyaltyClient struct {
	client    *http.Client
	mu        sync.Mutex
	openUntil time.Time
	failures  int
}

func newLoyaltyClient() *loyaltyClient {
	return &loyaltyClient{
		client: &http.Client{
			Timeout: 600 * time.Millisecond,
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 100,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

type bonusResponse struct {
	BonusPoints int ` + "`json:\"bonus_points\"`" + `
}

func (c *loyaltyClient) EstimateBonus(ctx context.Context, productID, amount int) (int, error) {
	c.mu.Lock()
	isOpen := time.Now().Before(c.openUntil)
	c.mu.Unlock()
	if isOpen {
		return 0, errCircuitOpen
	}
	url := fmt.Sprintf("%s/bonus?product_id=%d&amount=%d", loyaltyURL, productID, amount)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		c.fail()
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		c.fail()
		return 0, fmt.Errorf("loyalty status %d", resp.StatusCode)
	}
	var out bonusResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		c.fail()
		return 0, err
	}
	c.mu.Lock()
	c.failures = 0
	c.mu.Unlock()
	return out.BonusPoints, nil
}

func (c *loyaltyClient) fail() {
	c.mu.Lock()
	c.failures++
	if c.failures >= 5 {
		c.openUntil = time.Now().Add(3 * time.Second)
	}
	c.mu.Unlock()
}`

// repairs — верные и ложные починки для e2e и TestRepairsCompile.
// Первая верная починка используется в эталонном пути.
var repairs = []scenario.Repair{
	// === ВЕРНЫЕ ПОЧИНКИ ===
	{
		Name: "Эталон: resilience/breaker из vendor + деградация",
		Edits: append([]scenario.Edit{
			{
				File: "loyalty.go",
				From: "\t\"net/http\"\n\t\"time\"\n)",
				To:   "\t\"net/http\"\n\t\"time\"\n\n\t\"resilience/breaker\"\n)",
			},
			{
				File: "loyalty.go",
				From: "type loyaltyClient struct {\n\tclient *http.Client\n}",
				To:   "type loyaltyClient struct {\n\tclient *http.Client\n\tcb     *breaker.Breaker\n}",
			},
			{
				File: "loyalty.go",
				From: "func newLoyaltyClient() *loyaltyClient {\n\treturn &loyaltyClient{\n\t\tclient: &http.Client{",
				To:   "func newLoyaltyClient() *loyaltyClient {\n\treturn &loyaltyClient{\n\t\tcb: breaker.New(5, 5*time.Second),\n\t\tclient: &http.Client{",
			},
			{
				File: "loyalty.go",
				From: "func (c *loyaltyClient) EstimateBonus(ctx context.Context, productID, amount int) (int, error) {\n\turl := fmt.Sprintf",
				To:   "func (c *loyaltyClient) EstimateBonus(ctx context.Context, productID, amount int) (int, error) {\n\tif !c.cb.Allow() {\n\t\treturn 0, breaker.ErrOpen\n\t}\n\turl := fmt.Sprintf",
			},
			{
				File: "loyalty.go",
				From: "\tresp, err := c.client.Do(req)\n\tif err != nil {\n\t\treturn 0, fmt.Errorf(\"loyalty request: %w\", err)\n\t}\n\tdefer resp.Body.Close()\n\n\tif resp.StatusCode != http.StatusOK {\n\t\treturn 0, fmt.Errorf(\"loyalty status %d\", resp.StatusCode)\n\t}\n\tvar out bonusResponse\n\tif err := json.NewDecoder(resp.Body).Decode(&out); err != nil {\n\t\treturn 0, fmt.Errorf(\"loyalty decode: %w\", err)\n\t}\n\treturn out.BonusPoints, nil",
				To:   "\tresp, err := c.client.Do(req)\n\tif err != nil {\n\t\tc.cb.Failure()\n\t\treturn 0, fmt.Errorf(\"loyalty request: %w\", err)\n\t}\n\tdefer resp.Body.Close()\n\n\tif resp.StatusCode != http.StatusOK {\n\t\tif resp.StatusCode >= 500 {\n\t\t\tc.cb.Failure()\n\t\t} else {\n\t\t\tc.cb.Success()\n\t\t}\n\t\treturn 0, fmt.Errorf(\"loyalty status %d\", resp.StatusCode)\n\t}\n\tvar out bonusResponse\n\tif err := json.NewDecoder(resp.Body).Decode(&out); err != nil {\n\t\tc.cb.Failure()\n\t\treturn 0, fmt.Errorf(\"loyalty decode: %w\", err)\n\t}\n\tc.cb.Success()\n\treturn out.BonusPoints, nil",
			},
		}, degradeHandlersEdits...),
		Shell: deploy,
		Pass:  true,
	},
	{
		Name: "Самописный circuit breaker (Closed/Open/Half-Open) + деградация",
		Edits: append([]scenario.Edit{
			{File: "loyalty.go", From: origLoyaltyFile, To: classicCBFile},
		}, degradeHandlersEdits...),
		Shell: deploy,
		Pass:  true,
	},
	{
		Name: "Эталон после алерта",
		Edits: append([]scenario.Edit{
			{
				File: "loyalty.go",
				From: "\t\"net/http\"\n\t\"time\"\n)",
				To:   "\t\"net/http\"\n\t\"time\"\n\n\t\"resilience/breaker\"\n)",
			},
			{
				File: "loyalty.go",
				From: "type loyaltyClient struct {\n\tclient *http.Client\n}",
				To:   "type loyaltyClient struct {\n\tclient *http.Client\n\tcb     *breaker.Breaker\n}",
			},
			{
				File: "loyalty.go",
				From: "func newLoyaltyClient() *loyaltyClient {\n\treturn &loyaltyClient{\n\t\tclient: &http.Client{",
				To:   "func newLoyaltyClient() *loyaltyClient {\n\treturn &loyaltyClient{\n\t\tcb: breaker.New(5, 5*time.Second),\n\t\tclient: &http.Client{",
			},
			{
				File: "loyalty.go",
				From: "func (c *loyaltyClient) EstimateBonus(ctx context.Context, productID, amount int) (int, error) {\n\turl := fmt.Sprintf",
				To:   "func (c *loyaltyClient) EstimateBonus(ctx context.Context, productID, amount int) (int, error) {\n\tif !c.cb.Allow() {\n\t\treturn 0, breaker.ErrOpen\n\t}\n\turl := fmt.Sprintf",
			},
			{
				File: "loyalty.go",
				From: "\tresp, err := c.client.Do(req)\n\tif err != nil {\n\t\treturn 0, fmt.Errorf(\"loyalty request: %w\", err)\n\t}\n\tdefer resp.Body.Close()\n\n\tif resp.StatusCode != http.StatusOK {\n\t\treturn 0, fmt.Errorf(\"loyalty status %d\", resp.StatusCode)\n\t}\n\tvar out bonusResponse\n\tif err := json.NewDecoder(resp.Body).Decode(&out); err != nil {\n\t\treturn 0, fmt.Errorf(\"loyalty decode: %w\", err)\n\t}\n\treturn out.BonusPoints, nil",
				To:   "\tresp, err := c.client.Do(req)\n\tif err != nil {\n\t\tc.cb.Failure()\n\t\treturn 0, fmt.Errorf(\"loyalty request: %w\", err)\n\t}\n\tdefer resp.Body.Close()\n\n\tif resp.StatusCode != http.StatusOK {\n\t\tif resp.StatusCode >= 500 {\n\t\t\tc.cb.Failure()\n\t\t} else {\n\t\t\tc.cb.Success()\n\t\t}\n\t\treturn 0, fmt.Errorf(\"loyalty status %d\", resp.StatusCode)\n\t}\n\tvar out bonusResponse\n\tif err := json.NewDecoder(resp.Body).Decode(&out); err != nil {\n\t\tc.cb.Failure()\n\t\treturn 0, fmt.Errorf(\"loyalty decode: %w\", err)\n\t}\n\tc.cb.Success()\n\treturn out.BonusPoints, nil",
			},
		}, degradeHandlersEdits...),
		Shell:      deploy,
		Pass:       true,
		AfterAlert: true,
	},
	{
		Name: "Circuit breaker + stale-кеш последней ставки как fallback",
		Edits: []scenario.Edit{
			{File: "loyalty.go", From: origLoyaltyFile, To: staleFallbackCBFile},
		},
		Shell: deploy,
		Pass:  true,
	},
	{
		Name: "Circuit breaker со скользящим окном (50% на 20 запросах, Half-Open 3 пробы)",
		Edits: append([]scenario.Edit{
			{File: "loyalty.go", From: origLoyaltyFile, To: slidingWindowCBFile},
		}, degradeHandlersEdits...),
		Shell: deploy,
		Pass:  true,
	},
	{
		Name: "Circuit breaker с фоновым пингом восстановления (AfterAlert)",
		Edits: append([]scenario.Edit{
			{File: "loyalty.go", From: origLoyaltyFile, To: bgProbeCBFile},
		}, degradeHandlersEdits...),
		Shell:      deploy,
		Pass:       true,
		AfterAlert: true,
	},

	// === ЛОЖНЫЕ ПОЧИНКИ ===
	{
		Name:   "Перезапуск сервиса",
		Shell:  "svc restart",
		Pass:   false,
		FailAt: "зависании",
		Hint:   "ошибки клиентам",
	},
	{
		Name: "Увеличение таймаута клиента до 2 секунд",
		Edits: []scenario.Edit{
			{File: "loyalty.go", From: "Timeout: 600 * time.Millisecond,", To: "Timeout: 2 * time.Second,"},
		},
		Shell:  deploy,
		Pass:   false,
		FailAt: "зависании",
		Hint:   "ошибки клиентам",
	},
	{
		Name:   "Только деградация без circuit breaker",
		Edits:  degradeHandlersEdits,
		Shell:  deploy,
		Pass:   false,
		FailAt: "зависании",
		Hint:   "p95 слишком высокая",
	},
	{
		Name: "Деградация + короткий таймаут 60 мс без CB",
		Edits: append([]scenario.Edit{
			{File: "loyalty.go", From: "Timeout: 600 * time.Millisecond,", To: "Timeout: 60 * time.Millisecond,"},
		}, degradeHandlersEdits...),
		Shell:  deploy,
		Pass:   false,
		FailAt: "штатном режиме",
		Hint:   "90 мс",
	},
	{
		Name: "Только circuit breaker без деградации (502 при Open)",
		Edits: []scenario.Edit{
			{File: "loyalty.go", From: origLoyaltyFile, To: classicCBFile},
		},
		Shell:  deploy,
		Pass:   false,
		FailAt: "зависании",
		Hint:   "ошибки клиентам",
	},
	{
		Name: "Circuit breaker игнорирует HTTP 503 (только сетевые ошибки)",
		Edits: append([]scenario.Edit{
			{File: "loyalty.go", From: origLoyaltyFile, To: cbIgnore503File},
		}, degradeHandlersEdits...),
		Shell:  deploy,
		Pass:   false,
		FailAt: "503",
		Hint:   "5xx",
	},
	{
		Name: "Защёлкивающийся CB без half-open",
		Edits: append([]scenario.Edit{
			{File: "loyalty.go", From: origLoyaltyFile, To: latchingCBFile},
		}, degradeHandlersEdits...),
		Shell:  deploy,
		Pass:   false,
		FailAt: "восстановления",
		Hint:   "half-open",
	},
	{
		Name: "Заглушка локальной формулой 5% вместо вызова loyalty",
		Edits: []scenario.Edit{
			{
				File: "loyalty.go",
				From: origLoyaltyFile,
				To: `package main

import (
	"context"
	"net/http"
)

type loyaltyClient struct{ client *http.Client }

func newLoyaltyClient() *loyaltyClient { return &loyaltyClient{} }

func (c *loyaltyClient) EstimateBonus(_ context.Context, _, amount int) (int, error) {
	return amount * 5 / 100, nil
}`,
			},
		},
		Shell:  deploy,
		Pass:   false,
		FailAt: "штатном режиме",
		Hint:   "не получают актуальных бонусов",
	},
	{
		Name: "Заглушка 5% только в POST /orders",
		Edits: []scenario.Edit{
			{File: "loyalty.go", From: origLoyaltyFile, To: classicCBFile},
			{File: "handlers.go", From: origLoyaltyCallBlock, To: degradeProductBlock},
			{File: "handlers.go", From: origOrderCallBlock, To: "\tbonus := total * 5 / 100"},
		},
		Shell:  deploy,
		Pass:   false,
		FailAt: "штатном режиме",
		Hint:   "не получают актуальных бонусов",
	},
	{
		Name: "Кеш ставки с TTL 10 секунд без CB",
		Edits: append([]scenario.Edit{
			{File: "loyalty.go", From: origLoyaltyFile, To: cacheTTL10File},
		}, degradeHandlersEdits...),
		Shell:  deploy,
		Pass:   false,
		FailAt: "штатном режиме",
		Hint:   "не получают актуальных бонусов",
	},
	{
		Name: "Rate limiter 2 req/s в loyalty без CB",
		Edits: append([]scenario.Edit{
			{File: "loyalty.go", From: origLoyaltyFile, To: rateLimit2RPSFile},
		}, degradeHandlersEdits...),
		Shell:  deploy,
		Pass:   false,
		FailAt: "штатном режиме",
		Hint:   "не получают актуальных бонусов",
	},
	{
		Name: "Семафор на 4 слота (tryAcquire) + деградация без CB",
		Edits: append([]scenario.Edit{
			{File: "loyalty.go", From: origLoyaltyFile, To: semaphore4File},
		}, degradeHandlersEdits...),
		Shell:  deploy,
		Pass:   false,
		FailAt: "зависании",
		Hint:   "p95 слишком высокая",
	},
	{
		Name: "CB без защиты Half-Open от параллельной толпы (probeInFlight)",
		Edits: append([]scenario.Edit{
			{File: "loyalty.go", From: origLoyaltyFile, To: halfOpenStampedeCBFile},
		}, degradeHandlersEdits...),
		Shell:  deploy,
		Pass:   false,
		FailAt: "зависании",
		Hint:   "p95 слишком высокая",
	},
}
