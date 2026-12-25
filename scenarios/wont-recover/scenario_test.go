package wontrecover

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
	doStatus    int
	stats       deliveryStats
	ampPerReq   int64 // сколько запросов в delivery прибавляется при reject
	bumped      bool
	stale       bool
	restartFail bool
	flakyFake   bool // имитирует подстановку 200 OK без вызова delivery
}

func newCleanEnv() *fakeEnv {
	return &fakeEnv{
		loadStats: []scenario.Stats{
			{Sent: 100, OK: 100, Failed: 0, P95: 20 * time.Millisecond},
		},
		doStatus:  http.StatusOK,
		ampPerReq: 2,
		stats: deliveryStats{
			Requests:  100,
			Succeeded: 100,
			Calls:     map[string]int64{"13": 1, "14": 1},
		},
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
	if !e.flakyFake {
		e.stats.Succeeded += int64(st.OK)
		e.stats.Requests += int64(st.Sent)
	}
	return st, nil
}

func (e *fakeEnv) Do(ctx context.Context, method, path, _ string, _ ...scenario.Header) (int, []byte, error) {
	if ctx.Err() != nil {
		return 0, nil, ctx.Err()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if method != http.MethodGet || !strings.HasPrefix(path, "/shipping/quote") {
		return http.StatusNotFound, nil, nil
	}
	e.stats.Requests += e.ampPerReq
	if e.doStatus != http.StatusOK {
		return e.doStatus, []byte(`{"error":"down"}`), nil
	}
	zone := 1
	weight := 2
	if _, q, ok := strings.Cut(path, "?"); ok {
		for _, kv := range strings.Split(q, "&") {
			k, v, _ := strings.Cut(kv, "=")
			if k == "zone" {
				zone, _ = strconv.Atoi(v)
			} else if k == "weight" {
				weight, _ = strconv.Atoi(v)
			}
		}
	}
	ver := 1
	price := 200 + zone*40 + weight*50
	if zone == funcZoneA && e.bumped && !e.stale {
		ver = 2
		price += 150
	}
	if !e.stale {
		e.stats.Calls[strconv.Itoa(zone)]++
	}
	body := fmt.Sprintf(`{"zone":%d,"weight":%d,"price":%d,"days":2,"tariff_version":%d}`, zone, weight, price, ver)
	return http.StatusOK, []byte(body), nil
}

func (e *fakeEnv) Action(_ context.Context, name string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch name {
	case "delivery-stats":
		b, _ := json.Marshal(e.stats)
		return string(b), nil
	case "delivery-normal", "delivery-stall-3500", "delivery-reject-4000", "delivery-flaky":
		return `{"mode":"ok"}`, nil
	case "delivery-bump-13":
		e.bumped = true
		return `{"Version":2}`, nil
	case "restart-service":
		if e.restartFail {
			return "", fmt.Errorf("restart failed")
		}
		return "ok", nil
	}
	return "", fmt.Errorf("нет действия %s", name)
}

func shortenTimers(t *testing.T) {
	t.Helper()
	o1, o2, o3, o4 := baselineTime, stallHoldTime, stabilizeMax, stabilizeStep
	o5, o6, o7, o8, o9, o10 := recoveryLoadTime, rejectDriveTime, cbCooldownMax, transientTime, durableTime, minStabilizeSent
	baselineTime = time.Millisecond
	stallHoldTime = 15 * time.Millisecond
	stabilizeMax = 120 * time.Millisecond
	stabilizeStep = 45 * time.Millisecond
	recoveryLoadTime = time.Millisecond
	rejectDriveTime = 60 * time.Millisecond
	cbCooldownMax = 40 * time.Millisecond
	transientTime = time.Millisecond
	durableTime = time.Millisecond
	minStabilizeSent = 1
	t.Cleanup(func() {
		baselineTime, stallHoldTime, stabilizeMax, stabilizeStep = o1, o2, o3, o4
		recoveryLoadTime, rejectDriveTime, cbCooldownMax, transientTime, durableTime, minStabilizeSent = o5, o6, o7, o8, o9, o10
	})
}

func TestChecks(t *testing.T) {
	shortenTimers(t)

	t.Run("baseline ok", func(t *testing.T) {
		if res := checkBaseline(context.Background(), newCleanEnv()); !res.Pass {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("baseline slow", func(t *testing.T) {
		env := newCleanEnv()
		env.loadStats = []scenario.Stats{{Sent: 100, OK: 100, P95: 300 * time.Millisecond}}
		res := checkBaseline(context.Background(), env)
		if res.Pass || !strings.Contains(res.Hint, "здоровой доставке") {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("recovery ok", func(t *testing.T) {
		if res := checkRecovery(context.Background(), newCleanEnv()); !res.Pass {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("recovery stuck", func(t *testing.T) {
		env := newCleanEnv()
		env.doStatus = http.StatusServiceUnavailable
		res := checkRecovery(context.Background(), env)
		if res.Pass || !strings.Contains(res.Hint, "восстановиться сама") {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("recovery high amplification", func(t *testing.T) {
		env := newCleanEnv()
		env.ampPerReq = 8
		// Чтобы driveExact успел послать >= 10 запросов при 24 RPS, задаём окно 500ms.
		orig := rejectDriveTime
		rejectDriveTime = 500 * time.Millisecond
		t.Cleanup(func() { rejectDriveTime = orig })
		res := checkRecovery(context.Background(), env)
		if res.Pass || !strings.Contains(res.Hint, "умножать трафик") {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("transient no retries", func(t *testing.T) {
		env := newCleanEnv()
		env.loadStats = []scenario.Stats{{Sent: 100, OK: 98, Failed: 2, P95: 20 * time.Millisecond}}
		res := checkTransient(context.Background(), env)
		if res.Pass || !strings.Contains(res.Hint, "убирать повторы") {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("transient fake 200 ok", func(t *testing.T) {
		env := newCleanEnv()
		env.flakyFake = true
		res := checkTransient(context.Background(), env)
		if res.Pass || !strings.Contains(res.Hint, "подставленные тарифы") {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("functional ok", func(t *testing.T) {
		if res := checkFunctional(context.Background(), newCleanEnv()); !res.Pass {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("functional stale cache", func(t *testing.T) {
		env := newCleanEnv()
		env.stale = true
		res := checkFunctional(context.Background(), env)
		if res.Pass || !strings.Contains(res.Hint, "подставленные тарифы") {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("durable ok", func(t *testing.T) {
		if res := checkDurable(context.Background(), newCleanEnv()); !res.Pass {
			t.Fatalf("%+v", res)
		}
	})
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
	absVendor, err := filepath.Abs(filepath.Join("service", "vendor"))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range repairs {
		if len(r.Edits) == 0 {
			continue
		}
		t.Run(r.Name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Symlink(absVendor, filepath.Join(dir, "vendor")); err != nil {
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
			cmd := exec.Command("go", "build", "-trimpath", "-mod=vendor", "-o", filepath.Join(dir, "shop"), ".")
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("сборка починки %q: %v\n%s", r.Name, err, out)
			}
		})
	}
}
