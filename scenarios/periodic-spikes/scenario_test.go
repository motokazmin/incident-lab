package periodicspikes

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
	statsSeq    []pricingStats
	statsIdx    int
	catVersion  int
	catPrice    int
	bumped      bool
	bumpStale   bool
	bumpAfter   int
	catReads    int
	catStatus   int
	restartFail bool
}

func newCleanEnv() *fakeEnv {
	return &fakeEnv{
		loadStats: []scenario.Stats{
			{Sent: 1900, OK: 1900, Failed: 0, P95: 4 * time.Millisecond},
		},
		statsSeq: []pricingStats{
			{Overloads: 0, Calls: map[string]int64{"11": 1, "12": 1, "14": 1}},
			{Overloads: 0, Calls: map[string]int64{"11": 3, "12": 3, "14": 1}},
		},
		catVersion: 1,
		catPrice:   1000,
		catStatus:  http.StatusOK,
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
	return e.loadStats[i], nil
}

func (e *fakeEnv) Do(ctx context.Context, method, path, _ string, _ ...scenario.Header) (int, []byte, error) {
	if ctx.Err() != nil {
		return 0, nil, ctx.Err()
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	if method == http.MethodGet && strings.HasPrefix(path, "/categories/") {
		id, _ := strconv.Atoi(strings.TrimPrefix(path, "/categories/"))
		if e.catStatus != http.StatusOK {
			return e.catStatus, []byte(`{"error":"down"}`), nil
		}
		ver, price := e.catVersion, e.catPrice
		if id == freshnessCat && e.bumped && !e.bumpStale {
			e.catReads++
			if e.catReads >= e.bumpAfter {
				ver++
				price += 100
			}
		}
		body := fmt.Sprintf(`{"id":%d,"name":"Категория %d","version":%d,"items":[{"id":%d,"name":"Товар","price":%d}]}`,
			id, id, ver, id*100+1, price)
		return http.StatusOK, []byte(body), nil
	}
	return http.StatusNotFound, nil, nil
}

func (e *fakeEnv) Action(_ context.Context, name string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch name {
	case "pricing-stats":
		if len(e.statsSeq) == 0 {
			return `{"overloads":0,"in_flight":0,"calls":{}}`, nil
		}
		i := min(e.statsIdx, len(e.statsSeq)-1)
		e.statsIdx++
		b, _ := json.Marshal(e.statsSeq[i])
		return string(b), nil
	case "pricing-bump-13":
		e.bumped = true
		return `{"id":13,"version":2}`, nil
	case "restart-service":
		if e.restartFail {
			return "", fmt.Errorf("restart failed")
		}
		return "ok", nil
	}
	return "", fmt.Errorf("нет действия %s", name)
}

func TestCheckStampedeHints(t *testing.T) {
	orig := stampedeTime
	stampedeTime = time.Millisecond
	t.Cleanup(func() { stampedeTime = orig })

	okStats := scenario.Stats{Sent: 1900, OK: 1900, Failed: 0, P95: 4 * time.Millisecond}
	failStats := scenario.Stats{Sent: 1900, OK: 1750, Failed: 150, P95: 900 * time.Millisecond}
	slowStats := scenario.Stats{Sent: 1900, OK: 1900, Failed: 0, P95: 120 * time.Millisecond}

	for _, tc := range []struct {
		name  string
		load  scenario.Stats
		stats []pricingStats
		pass  bool
		hint  string
	}{
		{
			name: "чисто",
			load: okStats,
			stats: []pricingStats{
				{Overloads: 0, Calls: map[string]int64{"11": 1, "12": 1}},
				{Overloads: 0, Calls: map[string]int64{"11": 3, "12": 3}},
			},
			pass: true,
		},
		{
			name: "стампид с перегрузками pricing",
			load: failStats,
			stats: []pricingStats{
				{Overloads: 5, Calls: map[string]int64{"11": 1, "12": 1}},
				{Overloads: 70, Calls: map[string]int64{"11": 11, "12": 3}},
			},
			pass: false,
			hint: hintStampede,
		},
		{
			name: "фоллбек при 503: снаружи 200 OK, но overloads выросли",
			load: okStats,
			stats: []pricingStats{
				{Overloads: 0, Calls: map[string]int64{"11": 1, "12": 1}},
				{Overloads: 40, Calls: map[string]int64{"11": 10, "12": 2}},
			},
			pass: false,
			hint: hintStampede,
		},
		{
			name: "лимит пула или семафор без дедупликации: overloads=0, calls>6",
			load: okStats,
			stats: []pricingStats{
				{Overloads: 0, Calls: map[string]int64{"11": 1, "12": 1}},
				{Overloads: 0, Calls: map[string]int64{"11": 16, "12": 3}},
			},
			pass: false,
			hint: hintNoDedupe,
		},
		{
			name: "высокий p95 без перегрузок и без лишних вызовов",
			load: slowStats,
			stats: []pricingStats{
				{Overloads: 0, Calls: map[string]int64{"11": 1, "12": 1}},
				{Overloads: 0, Calls: map[string]int64{"11": 3, "12": 2}},
			},
			pass: false,
			hint: hintSlowOrErrors,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newCleanEnv()
			env.loadStats = []scenario.Stats{tc.load}
			env.statsSeq = tc.stats
			res := checkStampede(context.Background(), env)
			if res.Pass != tc.pass || res.Hint != tc.hint {
				t.Fatalf("%+v", res)
			}
		})
	}
}

func TestCheckFreshness(t *testing.T) {
	origTimeout, origPoll := freshnessTimeout, freshnessPoll
	freshnessTimeout, freshnessPoll = 15*time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() { freshnessTimeout, freshnessPoll = origTimeout, origPoll })

	t.Run("обновилось вовремя", func(t *testing.T) {
		env := newCleanEnv()
		env.bumpAfter = 2
		res := checkFreshness(context.Background(), env)
		if !res.Pass {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("застряло на старой цене (большой TTL или заглушка)", func(t *testing.T) {
		env := newCleanEnv()
		env.bumpStale = true
		res := checkFreshness(context.Background(), env)
		if res.Pass || res.Hint != hintStale {
			t.Fatalf("%+v", res)
		}
	})
}

func TestCheckCacheUsedAndDurable(t *testing.T) {
	origCache, origDur := cacheCheckTime, durableCheckTime
	cacheCheckTime, durableCheckTime = time.Millisecond, time.Millisecond
	t.Cleanup(func() { cacheCheckTime, durableCheckTime = origCache, origDur })

	t.Run("кеш работает", func(t *testing.T) {
		env := newCleanEnv()
		env.loadStats = []scenario.Stats{{Sent: 300, OK: 300, P95: 3 * time.Millisecond}}
		env.statsSeq = []pricingStats{
			{Overloads: 0, Calls: map[string]int64{"14": 1}},
			{Overloads: 0, Calls: map[string]int64{"14": 1}},
		}
		if res := checkCacheUsed(context.Background(), env); !res.Pass {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("кеш отключён", func(t *testing.T) {
		env := newCleanEnv()
		env.loadStats = []scenario.Stats{{Sent: 300, OK: 300, P95: 10 * time.Millisecond}}
		env.statsSeq = []pricingStats{
			{Overloads: 0, Calls: map[string]int64{"14": 1}},
			{Overloads: 0, Calls: map[string]int64{"14": 50}},
		}
		res := checkCacheUsed(context.Background(), env)
		if res.Pass || res.Hint != hintNoCache {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("переживает перезапуск", func(t *testing.T) {
		env := newCleanEnv()
		env.loadStats = []scenario.Stats{{Sent: 50, OK: 50, P95: 2 * time.Millisecond}}
		env.statsSeq = []pricingStats{
			{Overloads: 0, Calls: map[string]int64{"14": 1}},
			{Overloads: 0, Calls: map[string]int64{"14": 1}},
		}
		if res := checkDurable(context.Background(), env); !res.Pass {
			t.Fatalf("%+v", res)
		}
	})
}

// TestRepairsCompile применяет каждую починку из repairs.go к копии service/ и собирает
// бинарник с -mod=vendor: любая ошибка компиляции или unused-импорт ловится за секунды до CI.
func TestRepairsCompile(t *testing.T) {
	srcFiles := []string{"go.mod", "go.sum", "main.go", "handlers.go"}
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
