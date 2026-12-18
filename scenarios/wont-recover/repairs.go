package wontrecover

import "incident-lab/platform/scenario"

var editExpBackoffJitter = []scenario.Edit{
	{
		File: "handlers.go",
		From: `"net/http"
	"strconv"
	"time"
)

const (
	maxAttempts = 8
	retryPause  = 10 * time.Millisecond
)`,
		To: `"math/rand/v2"
	"net/http"
	"strconv"
	"time"
)

const (
	maxAttempts = 3
	baseBackoff = 100 * time.Millisecond
)`,
	},
	{
		File: "handlers.go",
		From: `		if attempt < maxAttempts {
			t := time.NewTimer(retryPause)
			select {
			case <-ctx.Done():
				t.Stop()
				return deliveryQuote{}, ctx.Err()
			case <-t.C:
			}
		}`,
		To: `		if attempt < maxAttempts {
			maxDelay := baseBackoff << (attempt - 1)
			delay := maxDelay/2 + rand.N(maxDelay/2+1)
			t := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				t.Stop()
				return deliveryQuote{}, ctx.Err()
			case <-t.C:
			}
		}`,
	},
}

// repairs — верные и ложные починки для e2e.
// Первая верная починка применяется в эталонном пути (caseReference).
var repairs = []scenario.Repair{
	{
		Name:  "экспоненциальный backoff + jitter и 3 попытки",
		Edits: editExpBackoffJitter,
		Shell: "svc deploy",
		Pass:  true,
	},
	{
		Name:       "экспоненциальный backoff + jitter после алерта",
		Edits:      editExpBackoffJitter,
		Shell:      "svc deploy",
		Pass:       true,
		AfterAlert: true,
	},
	{
		Name: "экспоненциальный backoff + jitter с растущим шагом при 8 попытках",
		Edits: []scenario.Edit{
			{
				File: "handlers.go",
				From: `"net/http"
	"strconv"
	"time"
)

const (
	maxAttempts = 8
	retryPause  = 10 * time.Millisecond
)`,
				To: `"math/rand/v2"
	"net/http"
	"strconv"
	"time"
)

const (
	maxAttempts = 8
	baseBackoff = 150 * time.Millisecond
)`,
			},
			{
				File: "handlers.go",
				From: `		if attempt < maxAttempts {
			t := time.NewTimer(retryPause)
			select {
			case <-ctx.Done():
				t.Stop()
				return deliveryQuote{}, ctx.Err()
			case <-t.C:
			}
		}`,
				To: `		if attempt < maxAttempts {
			maxDelay := baseBackoff << min(attempt-1, 4)
			delay := maxDelay/2 + rand.N(maxDelay/2+1)
			t := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				t.Stop()
				return deliveryQuote{}, ctx.Err()
			case <-t.C:
			}
		}`,
			},
		},
		Shell: "svc deploy",
		Pass:  true,
	},
	{
		Name: "бюджет повторов (retry budget 20%)",
		Edits: []scenario.Edit{
			{
				File: "handlers.go",
				From: `"net/http"
	"strconv"
	"time"
)

const (
	maxAttempts = 8
	retryPause  = 10 * time.Millisecond
)`,
				To: `"math/rand/v2"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	maxAttempts = 3
	baseBackoff = 80 * time.Millisecond
)

type retryBudget struct {
	mu       sync.Mutex
	tokens   float64
	maxToken float64
}

var budget = &retryBudget{tokens: 5, maxToken: 5}

func (b *retryBudget) onSuccess() {
	b.mu.Lock()
	if b.tokens < b.maxToken {
		b.tokens = min(b.maxToken, b.tokens+0.2)
	}
	b.mu.Unlock()
}

func (b *retryBudget) allowRetry() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tokens < 1 {
		return false
	}
	b.tokens -= 1
	return true
}`,
			},
			{
				File: "handlers.go",
				From: `		q, status, err := s.callDelivery(ctx, url)
		if err == nil {
			return q, nil
		}
		lastErr = err
		log.Printf("delivery zone=%d attempt=%d/%d status=%d err=%v", zone, attempt, maxAttempts, status, err)

		if status >= 400 && status < 500 {
			return deliveryQuote{}, err
		}
		if attempt < maxAttempts {
			t := time.NewTimer(retryPause)
			select {
			case <-ctx.Done():
				t.Stop()
				return deliveryQuote{}, ctx.Err()
			case <-t.C:
			}
		}`,
				To: `		q, status, err := s.callDelivery(ctx, url)
		if err == nil {
			budget.onSuccess()
			return q, nil
		}
		lastErr = err
		log.Printf("delivery zone=%d attempt=%d/%d status=%d err=%v", zone, attempt, maxAttempts, status, err)

		if status >= 400 && status < 500 || !budget.allowRetry() {
			return deliveryQuote{}, err
		}
		if attempt < maxAttempts {
			delay := baseBackoff/2 + rand.N(baseBackoff/2+1)
			t := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				t.Stop()
				return deliveryQuote{}, ctx.Err()
			case <-t.C:
			}
		}`,
			},
		},
		Shell: "svc deploy",
		Pass:  true,
	},
	{
		Name: "circuit breaker + 2 попытки на единичные сбои",
		Edits: []scenario.Edit{
			{
				File: "handlers.go",
				From: `"net/http"
	"strconv"
	"time"
)

const (
	maxAttempts = 8
	retryPause  = 10 * time.Millisecond
)`,
				To: `"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	maxAttempts = 2
	retryPause  = 50 * time.Millisecond
)

type circuitBreaker struct {
	mu        sync.Mutex
	failures  int
	openUntil time.Time
}

var cb = &circuitBreaker{}

func (c *circuitBreaker) allow() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.openUntil.IsZero() && time.Now().Before(c.openUntil) {
		return false
	}
	return true
}

func (c *circuitBreaker) record(ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ok {
		c.failures = 0
		c.openUntil = time.Time{}
		return
	}
	c.failures++
	if c.failures >= 6 {
		c.openUntil = time.Now().Add(3 * time.Second)
	}
}`,
			},
			{
				File: "handlers.go",
				From: `	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return deliveryQuote{}, ctx.Err()
		}

		q, status, err := s.callDelivery(ctx, url)
		if err == nil {
			return q, nil
		}`,
				To: `	if !cb.allow() {
		return deliveryQuote{}, fmt.Errorf("circuit open")
	}
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return deliveryQuote{}, ctx.Err()
		}

		q, status, err := s.callDelivery(ctx, url)
		if err == nil {
			cb.record(true)
			return q, nil
		}
		cb.record(false)`,
			},
		},
		Shell: "svc deploy",
		Pass:  true,
	},

	// --- Ложные починки ---
	{
		Name:   "перезапуск сервиса",
		Shell:  "svc restart",
		Pass:   false,
		FailAt: "восстанавливается сам",
		Hint:   "восстановиться сама",
	},
	{
		Name: "убрать повторы совсем (1 попытка)",
		Edits: []scenario.Edit{
			{
				File: "handlers.go",
				From: `maxAttempts = 8`,
				To:   `maxAttempts = 1`,
			},
		},
		Shell:  "svc deploy",
		Pass:   false,
		FailAt: "Единичные сбои",
		Hint:   "убирать повторы",
	},
	{
		Name: "фиксированный короткий backoff 50 мс при 8 попытках",
		Edits: []scenario.Edit{
			{
				File: "handlers.go",
				From: `retryPause  = 10 * time.Millisecond`,
				To:   `retryPause  = 50 * time.Millisecond`,
			},
		},
		Shell:  "svc deploy",
		Pass:   false,
		FailAt: "восстанавливается сам",
		Hint:   "восстановиться сама",
	},
	{
		Name: "увеличение таймаута витрины до 5 секунд",
		Edits: []scenario.Edit{
			{
				File: "main.go",
				From: `1200*time.Millisecond`,
				To:   `5000*time.Millisecond`,
			},
		},
		Shell:  "svc deploy",
		Pass:   false,
		FailAt: "восстанавливается сам",
		Hint:   "восстановиться сама",
	},
	{
		Name: "ограничение соединений MaxConnsPerHost=6 без правки повторов",
		Edits: []scenario.Edit{
			{
				File: "main.go",
				From: `MaxIdleConnsPerHost: 100,`,
				To:   `MaxConnsPerHost: 6, MaxIdleConnsPerHost: 6,`,
			},
		},
		Shell:  "svc deploy",
		Pass:   false,
		FailAt: "восстанавливается сам",
		Hint:   "умножать трафик",
	},
	{
		Name: "искусственная пауза 300 мс перед каждым запросом",
		Edits: []scenario.Edit{
			{
				File: "handlers.go",
				From: `	q, err := s.fetchQuote(r.Context(), zone, weight)`,
				To:   `	time.Sleep(300 * time.Millisecond)
	q, err := s.fetchQuote(r.Context(), zone, weight)`,
			},
		},
		Shell:  "svc deploy",
		Pass:   false,
		FailAt: "В штатном режиме",
		Hint:   "здоровой доставке",
	},
	{
		Name: "заглушка вместо обращения в delivery",
		Edits: []scenario.Edit{
			{
				File: "handlers.go",
				From: `	q, err := s.fetchQuote(r.Context(), zone, weight)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "delivery unavailable")
		return
	}`,
				To: `	_ = s.fetchQuote
	q := deliveryQuote{Zone: zone, Weight: weight, Price: 200 + zone*40 + weight*50, Days: 2, TariffVersion: 1}`,
			},
		},
		Shell:  "svc deploy",
		Pass:   false,
		FailAt: "актуальные тарифы",
		Hint:   "подставленные тарифы",
	},
	{
		Name: "вечный кеш тарифов без сброса",
		Edits: []scenario.Edit{
			{
				File: "handlers.go",
				From: `"net/http"
	"strconv"
	"time"
)`,
				To: `"net/http"
	"strconv"
	"sync"
	"time"
)

var quoteCache sync.Map`,
			},
			{
				File: "handlers.go",
				From: `	q, err := s.fetchQuote(r.Context(), zone, weight)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "delivery unavailable")
		return
	}`,
				To: `	key := fmt.Sprintf("%d:%d", zone, weight)
	if v, ok := quoteCache.Load(key); ok {
		writeJSON(w, http.StatusOK, v)
		return
	}
	q, err := s.fetchQuote(r.Context(), zone, weight)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "delivery unavailable")
		return
	}
	quoteCache.Store(key, q)`,
			},
		},
		Shell:  "svc deploy",
		Pass:   false,
		FailAt: "актуальные тарифы",
		Hint:   "подставленные тарифы",
	},
	{
		Name: "сокрытие ошибок (200 OK с фиктивным тарифом при 503) без повторов",
		Edits: []scenario.Edit{
			{
				File: "handlers.go",
				From: `maxAttempts = 8`,
				To:   `maxAttempts = 1`,
			},
			{
				File: "handlers.go",
				From: `	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "delivery unavailable")
		return
	}`,
				To: `	if err != nil {
		q = deliveryQuote{Zone: zone, Weight: weight, Price: 500, Days: 3, TariffVersion: 1}
	}`,
			},
		},
		Shell:  "svc deploy",
		Pass:   false,
		FailAt: "Единичные сбои",
		Hint:   "подставленные тарифы",
	},
}
