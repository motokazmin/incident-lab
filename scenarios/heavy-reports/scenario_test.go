package heavyreports

import (
	"context"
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
	stats     scenario.Stats
	overloads []int64
	ovIdx     int

	mu            sync.Mutex
	reportStatus  int
	reportStale   bool
	directStale   bool
	stock         int
	stockNoChange bool
	cat3Orders    int
	cat3Qty       int
	cat3Rev       int64
	cat4Orders    int
	cat4Qty       int
	cat4Rev       int64
	orderID       int64
}

func newCleanEnv() *fakeEnv {
	return &fakeEnv{
		stats:        scenario.Stats{Sent: 800, OK: 800, Failed: 0, P95: 25 * time.Millisecond},
		reportStatus: http.StatusOK,
		stock:        100000,
		cat3Orders:   50,
		cat3Qty:      100,
		cat3Rev:      80000,
		cat4Orders:   50,
		cat4Qty:      100,
		cat4Rev:      90000,
		orderID:      1000,
	}
}

func (e *fakeEnv) RunLoad(context.Context, scenario.LoadProfile, time.Duration) (scenario.Stats, error) {
	return e.stats, nil
}

func (e *fakeEnv) Do(ctx context.Context, method, path, body string, _ ...scenario.Header) (int, []byte, error) {
	if ctx.Err() != nil {
		return 0, nil, ctx.Err()
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	switch {
	case method == http.MethodGet && strings.HasPrefix(path, "/reports/sales?category="):
		time.Sleep(time.Millisecond)
		if e.reportStatus != http.StatusOK {
			return e.reportStatus, []byte(`{"error":"off"}`), nil
		}
		cat, _ := strconv.Atoi(strings.TrimPrefix(path, "/reports/sales?category="))
		switch cat {
		case 3:
			return http.StatusOK, []byte(fmt.Sprintf(`{"category":3,"orders_count":%d,"qty":%d,"revenue":%d}`, e.cat3Orders, e.cat3Qty, e.cat3Rev)), nil
		case 4:
			return http.StatusOK, []byte(fmt.Sprintf(`{"category":4,"orders_count":%d,"qty":%d,"revenue":%d}`, e.cat4Orders, e.cat4Qty, e.cat4Rev)), nil
		default:
			return http.StatusOK, []byte(fmt.Sprintf(`{"category":%d,"orders_count":50,"qty":100,"revenue":50000}`, cat)), nil
		}

	case method == http.MethodPost && path == "/orders":
		if strings.Contains(body, `"product_id":3`) {
			if !e.reportStale {
				e.cat3Orders++
				e.cat3Qty += reportCat3Qty
				e.cat3Rev += int64(reportCat3Qty * reportCat3Price)
			}
			e.orderID++
			return http.StatusCreated, []byte(fmt.Sprintf(`{"order_id":%d}`, e.orderID)), nil
		}
		if strings.Contains(body, `"product_id":5`) {
			if !e.stockNoChange {
				e.stock -= orderProbeQty
			}
			e.orderID++
			return http.StatusCreated, []byte(fmt.Sprintf(`{"order_id":%d}`, e.orderID)), nil
		}
		return http.StatusCreated, []byte(`{"order_id":1}`), nil

	case method == http.MethodGet && strings.HasPrefix(path, "/products/"):
		id, _ := strconv.Atoi(strings.TrimPrefix(path, "/products/"))
		return http.StatusOK, []byte(fmt.Sprintf(`{"id":%d,"stock":%d}`, id, e.stock)), nil

	case method == http.MethodGet && strings.HasPrefix(path, "/orders/"):
		return http.StatusOK, []byte(fmt.Sprintf(`{"order_id":%d,"product_id":%d,"qty":%d,"total":%d}`,
			e.orderID, orderProbeProduct, orderProbeQty, orderProbeQty*orderProbePrice)), nil
	}
	return http.StatusNotFound, nil, nil
}

func (e *fakeEnv) Action(_ context.Context, name string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch name {
	case "erp-overloads":
		if len(e.overloads) == 0 {
			return "0\n", nil
		}
		i := min(e.ovIdx, len(e.overloads)-1)
		e.ovIdx++
		return fmt.Sprintf("%d\n", e.overloads[i]), nil
	case "erp-direct-order":
		if !e.directStale && !e.reportStale {
			e.cat4Orders++
			e.cat4Qty += directCat4Qty
			e.cat4Rev += int64(directCat4Qty * directCat4Price)
		}
		return `{"order_id":2000}`, nil
	case "restart-service":
		return "ok", nil
	}
	return "", fmt.Errorf("нет действия %s", name)
}

func TestOrdersUnderFloodHints(t *testing.T) {
	floodWarmup, floodTime, floodCooldown, floodMinStep = time.Millisecond, 5*time.Millisecond, time.Millisecond, 0
	ok := scenario.Stats{Sent: 800, OK: 800, Failed: 0, P95: 25 * time.Millisecond}
	slow := scenario.Stats{Sent: 800, OK: 500, Failed: 300, P95: 900 * time.Millisecond}
	fastFail := scenario.Stats{Sent: 800, OK: 400, Failed: 400, P95: 5 * time.Millisecond}

	for _, c := range []struct {
		name      string
		stats     scenario.Stats
		overloads []int64
		pass      bool
		hint      string
	}{
		{"чисто", ok, []int64{0, 0}, true, ""},
		{"общий пул: очередь и высокий p95", slow, []int64{0, 0}, false, hintSharedPool},
		{"пробит предел ERP (большой пул)", fastFail, []int64{0, 42}, false, hintBigPool},
		{"пробит предел ERP и высокий p95", slow, []int64{5, 25}, false, hintBigPool},
		{"быстрые 500 без очереди и без перегрузки ERP", fastFail, []int64{0, 0}, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := newCleanEnv()
			env.stats = c.stats
			env.overloads = c.overloads
			res := checkOrdersUnderFlood(context.Background(), env)
			if res.Pass != c.pass || res.Hint != c.hint {
				t.Fatalf("%+v", res)
			}
		})
	}
}

func TestReportsWorkChecks(t *testing.T) {
	t.Run("чисто", func(t *testing.T) {
		res := checkReportsWork(context.Background(), newCleanEnv())
		if !res.Pass {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("отчёт выключен", func(t *testing.T) {
		env := newCleanEnv()
		env.reportStatus = http.StatusServiceUnavailable
		res := checkReportsWork(context.Background(), env)
		if res.Pass || res.Hint != "" {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("заглушка отчёта", func(t *testing.T) {
		env := newCleanEnv()
		env.reportStale = true
		res := checkReportsWork(context.Background(), env)
		if res.Pass || res.Hint != hintCache {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("кеш со сбросом только в createOrder", func(t *testing.T) {
		env := newCleanEnv()
		env.directStale = true
		res := checkReportsWork(context.Background(), env)
		if res.Pass || res.Hint != hintCache {
			t.Fatalf("%+v", res)
		}
	})
}

func TestOrdersFunctionalAndDurable(t *testing.T) {
	env := newCleanEnv()
	if res := checkOrdersFunctional(context.Background(), env); !res.Pass {
		t.Fatalf("functional: %+v", res)
	}
	if res := checkDurable(context.Background(), env); !res.Pass {
		t.Fatalf("durable: %+v", res)
	}
	env.stockNoChange = true
	if res := checkOrdersFunctional(context.Background(), env); res.Pass {
		t.Fatalf("должно упасть при неизменном остатке: %+v", res)
	}
}

// TestRepairsCompile применяет каждую починку из repairs.go к копии service/ и собирает
// бинарник с -mod=vendor: любая ошибка компиляции или unused-импорт ловится за секунды до CI.
func TestRepairsCompile(t *testing.T) {
	srcFiles := []string{"go.mod", "main.go", "handlers.go"}
	orig := map[string]string{}
	for _, f := range srcFiles {
		b, err := os.ReadFile(filepath.Join("service", f))
		if err != nil {
			t.Fatal(err)
		}
		orig[f] = string(b)
	}
	modulesTxt, err := os.ReadFile(filepath.Join("service", "vendor", "modules.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range repairs {
		if len(r.Edits) == 0 {
			continue
		}
		t.Run(r.Name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "vendor"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "vendor", "modules.txt"), modulesTxt, 0o644); err != nil {
				t.Fatal(err)
			}
			cur := map[string]string{}
			for k, v := range orig {
				cur[k] = v
			}
			for _, e := range r.Edits {
				if !strings.Contains(cur[e.File], e.From) {
					t.Fatalf("в %s нет %q", e.File, e.From)
				}
				cur[e.File] = strings.Replace(cur[e.File], e.From, e.To, 1)
			}
			for k, v := range cur {
				if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("go", "build", "-mod=vendor", "-o", filepath.Join(dir, "shop"), ".")
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("сборка починки %q: %v\n%s", r.Name, err, out)
			}
		})
	}
}
