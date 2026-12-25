package dependencydown

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"incident-lab/platform/scenario"
)

type fakeEnv struct {
	mu          sync.Mutex
	loadStats   []scenario.Stats
	loadIdx     int
	mode        string
	rate        int
	stats       loyaltyStats
	bypassLoad  bool // имитирует кеш / заглушку в штатном режиме
	cancelLoad  bool // имитирует слишком короткий таймаут (canceled > 0)
	bypassPost  bool // имитирует заглушку только в POST /orders
	outageRatio float64
	staleRate   int // если > 0, всегда отдаёт эту ставку вместо текущей
	brokenOrder bool
	restartFail bool
}

func newCleanEnv() *fakeEnv {
	return &fakeEnv{
		loadStats: []scenario.Stats{
			{Sent: 100, OK: 100, Failed: 0, P95: 45 * time.Millisecond},
		},
		mode:        "normal",
		rate:        5,
		outageRatio: 0.02,
	}
}

func (e *fakeEnv) RunLoad(context.Context, scenario.LoadProfile, time.Duration) (scenario.Stats, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.loadStats) == 0 {
		return scenario.Stats{}, nil
	}
	i := min(e.loadIdx, len(e.loadStats)-1)
	e.loadIdx++
	st := e.loadStats[i]

	switch e.mode {
	case "normal":
		if e.cancelLoad {
			e.stats.Requests += int64(st.Sent)
			e.stats.Succeeded += int64(st.OK) * 80 / 100
			e.stats.Canceled += int64(st.OK) * 20 / 100
		} else if !e.bypassLoad {
			e.stats.Requests += int64(st.Sent)
			e.stats.Succeeded += int64(st.OK)
		}
	default: // hang / error503
		reqs := int64(float64(st.Sent) * e.outageRatio)
		e.stats.Requests += reqs
		e.stats.Errors += reqs
	}
	return st, nil
}

func (e *fakeEnv) Do(ctx context.Context, method, path, body string, _ ...scenario.Header) (int, []byte, error) {
	if ctx.Err() != nil {
		return 0, nil, ctx.Err()
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	rate := e.rate
	if e.staleRate > 0 {
		rate = e.staleRate
	}
	if e.mode != "normal" {
		rate = 0
	}

	if method == http.MethodGet && strings.HasPrefix(path, "/products/") {
		id, _ := strconv.Atoi(strings.TrimPrefix(path, "/products/"))
		price := productPrice(id)
		if e.mode == "normal" && !e.bypassLoad {
			e.stats.Requests++
			e.stats.Succeeded++
		}
		resp := fmt.Sprintf(`{"id":%d,"name":"Товар #%d","price":%d,"bonus_points":%d}`,
			id, id, price, price*rate/100)
		return http.StatusOK, []byte(resp), nil
	}
	if method == http.MethodPost && path == "/orders" {
		var req struct {
			ProductID int `json:"product_id"`
			Qty       int `json:"qty"`
		}
		_ = json.Unmarshal([]byte(body), &req)
		price := productPrice(req.ProductID)
		total := price * req.Qty
		orderID := int64(1)
		if e.brokenOrder {
			orderID = 0
		}
		if e.mode == "normal" && !e.bypassLoad && !e.bypassPost {
			e.stats.Requests++
			e.stats.Succeeded++
		}
		resp := fmt.Sprintf(`{"order_id":%d,"product_id":%d,"qty":%d,"total":%d,"bonus_points":%d}`,
			orderID, req.ProductID, req.Qty, total, total*rate/100)
		return http.StatusCreated, []byte(resp), nil
	}
	return http.StatusNotFound, nil, nil
}

func (e *fakeEnv) Action(_ context.Context, name string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch name {
	case "loyalty-normal":
		e.mode = "normal"
		e.rate = 5
		return `{"mode":"normal","rate":5,"version":1}`, nil
	case "loyalty-hang":
		e.mode = "hang"
		return `{"mode":"hang"}`, nil
	case "loyalty-503":
		e.mode = "error503"
		return `{"mode":"error503"}`, nil
	case "loyalty-promo-10":
		e.mode = "normal"
		e.rate = 10
		return `{"mode":"normal","rate":10,"version":2}`, nil
	case "loyalty-stats":
		b, _ := json.Marshal(e.stats)
		return string(b), nil
	case "restart-service":
		if e.restartFail {
			return "", fmt.Errorf("restart failed")
		}
		return "ok", nil
	default:
		return "", fmt.Errorf("unknown action %s", name)
	}
}

func fastTimers(t *testing.T) {
	t.Helper()
	orig := []time.Duration{
		baselineTime, slowWarmupTime, slowMeasureTime,
		fastWarmupTime, fastMeasureTime, recoveryLoadTime,
		durableTime, healthyWaitMax, recoveryWaitMax, pollStep, drainWaitMax,
	}
	baselineTime = time.Millisecond
	slowWarmupTime = time.Millisecond
	slowMeasureTime = time.Millisecond
	fastWarmupTime = time.Millisecond
	fastMeasureTime = time.Millisecond
	recoveryLoadTime = time.Millisecond
	durableTime = time.Millisecond
	healthyWaitMax = 30 * time.Millisecond
	recoveryWaitMax = 30 * time.Millisecond
	pollStep = time.Millisecond
	drainWaitMax = 5 * time.Millisecond
	t.Cleanup(func() {
		baselineTime, slowWarmupTime, slowMeasureTime = orig[0], orig[1], orig[2]
		fastWarmupTime, fastMeasureTime, recoveryLoadTime = orig[3], orig[4], orig[5]
		durableTime, healthyWaitMax, recoveryWaitMax, pollStep, drainWaitMax = orig[6], orig[7], orig[8], orig[9], orig[10]
	})
}

func TestChecksPassAndFail(t *testing.T) {
	fastTimers(t)
	ctx := context.Background()

	t.Run("baseline passes", func(t *testing.T) {
		r := checkBaseline(ctx, newCleanEnv())
		if !r.Pass {
			t.Fatalf("ожидали Pass, получили: %s", r.Detail)
		}
	})

	t.Run("baseline catches short timeout", func(t *testing.T) {
		e := newCleanEnv()
		e.cancelLoad = true
		r := checkBaseline(ctx, e)
		if r.Pass || !strings.Contains(r.Hint, "90 мс") {
			t.Fatalf("ожидали провал с подсказкой про 90 мс: pass=%v hint=%q detail=%q", r.Pass, r.Hint, r.Detail)
		}
	})

	t.Run("baseline catches bypass in POST /orders", func(t *testing.T) {
		e := newCleanEnv()
		e.bypassPost = true
		r := checkBaseline(ctx, e)
		if r.Pass || !strings.Contains(r.Hint, "не получают актуальных бонусов") {
			t.Fatalf("ожидали провал с подсказкой про обход: pass=%v hint=%q detail=%q", r.Pass, r.Hint, r.Detail)
		}
	})

	t.Run("slow outage passes", func(t *testing.T) {
		e := newCleanEnv()
		e.loadStats = []scenario.Stats{
			{Sent: 120, OK: 120, Failed: 0, P95: 10 * time.Millisecond},
			{Sent: 300, OK: 300, Failed: 0, P95: 5 * time.Millisecond},
		}
		r := checkSlowOutage(ctx, e)
		if !r.Pass {
			t.Fatalf("ожидали Pass, получили: %s", r.Detail)
		}
	})

	t.Run("slow outage catches high p95", func(t *testing.T) {
		e := newCleanEnv()
		e.loadStats = []scenario.Stats{
			{Sent: 120, OK: 120, Failed: 0, P95: 600 * time.Millisecond},
			{Sent: 300, OK: 300, Failed: 0, P95: 600 * time.Millisecond},
		}
		r := checkSlowOutage(ctx, e)
		if r.Pass || !strings.Contains(r.Hint, "p95 слишком высокая") {
			t.Fatalf("ожидали провал по p95: pass=%v hint=%q detail=%q", r.Pass, r.Hint, r.Detail)
		}
	})

	t.Run("slow outage catches broken order payload", func(t *testing.T) {
		e := newCleanEnv()
		e.brokenOrder = true
		e.loadStats = []scenario.Stats{
			{Sent: 120, OK: 120, Failed: 0, P95: 5 * time.Millisecond},
			{Sent: 300, OK: 300, Failed: 0, P95: 5 * time.Millisecond},
		}
		r := checkSlowOutage(ctx, e)
		if r.Pass || !strings.Contains(r.Hint, "order_id") {
			t.Fatalf("ожидали провал по order_id: pass=%v hint=%q detail=%q", r.Pass, r.Hint, r.Detail)
		}
	})

	t.Run("recovery passes", func(t *testing.T) {
		r := checkRecovery(ctx, newCleanEnv())
		if !r.Pass {
			t.Fatalf("ожидали Pass, получили: %s", r.Detail)
		}
	})

	t.Run("recovery catches stale rate", func(t *testing.T) {
		e := newCleanEnv()
		e.staleRate = 5
		r := checkRecovery(ctx, e)
		if r.Pass || !strings.Contains(r.Hint, "half-open") {
			t.Fatalf("ожидали провал с подсказкой про half-open: pass=%v hint=%q detail=%q", r.Pass, r.Hint, r.Detail)
		}
	})

	t.Run("fast errors catches CB ignoring 503", func(t *testing.T) {
		e := newCleanEnv()
		e.outageRatio = 1.0
		e.loadStats = []scenario.Stats{
			{Sent: 90, OK: 90, Failed: 0, P95: 6 * time.Millisecond},
			{Sent: 200, OK: 200, Failed: 0, P95: 6 * time.Millisecond},
		}
		r := checkFastErrors(ctx, e)
		if r.Pass || !strings.Contains(r.Hint, "5xx") {
			t.Fatalf("ожидали провал по 5xx: pass=%v hint=%q detail=%q", r.Pass, r.Hint, r.Detail)
		}
	})

	t.Run("durable passes", func(t *testing.T) {
		r := checkDurable(ctx, newCleanEnv())
		if !r.Pass {
			t.Fatalf("ожидали Pass, получили: %s", r.Detail)
		}
	})
}

// TestRepairsCompile проверяет, что каждая правка из repairs.go точно ложится на service/
// и компилируется без ошибок.
func TestRepairsCompile(t *testing.T) {
	serviceDir, err := filepath.Abs("service")
	if err != nil {
		t.Fatal(err)
	}
	origFiles := make(map[string][]byte)
	if err := filepath.Walk(serviceDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(serviceDir, path)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		origFiles[rel] = b
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, rep := range repairs {
		t.Run(rep.Name, func(t *testing.T) {
			tmp := t.TempDir()
			for rel, data := range origFiles {
				dst := filepath.Join(tmp, rel)
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dst, data, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			for _, ed := range rep.Edits {
				p := filepath.Join(tmp, ed.File)
				b, err := os.ReadFile(p)
				if err != nil {
					t.Fatalf("файл %s: %v", ed.File, err)
				}
				src := string(b)
				if !strings.Contains(src, ed.From) {
					t.Fatalf("в %s не найден фрагмент From", ed.File)
				}
				dst := strings.Replace(src, ed.From, ed.To, 1)
				if err := os.WriteFile(p, []byte(dst), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("go", "build", "-mod=vendor", "-o", filepath.Join(tmp, "shop"), ".")
			cmd.Dir = tmp
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("go build: %v\n%s", err, out)
			}
		})
	}
}
