package everythingfreezes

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
	statsSeq    []redisStats
	statsIdx    int
	sessions    map[string]sessionResp
	refresh     map[string]sessionResp
	revokedUIDs map[int]int64
	logoutFail  bool
	noRevoke    bool
	noLegacy    bool
	onlySession bool
	permBan     bool
	fake200     bool
	ignoreExt   bool
	restartFail bool
	memIndex    bool
	memRevoked  bool
}

func newCleanEnv() *fakeEnv {
	e := &fakeEnv{
		loadStats:   []scenario.Stats{{Sent: 960, OK: 960, Failed: 0, P95: 3 * time.Millisecond}},
		statsSeq:    []redisStats{{DBSize: 800020}, {DBSize: 800020, ScanCalls: 800, ScanUsec: 400000}},
		sessions:    map[string]sessionResp{},
		refresh:     map[string]sessionResp{},
		revokedUIDs: map[int]int64{},
	}
	add := func(uid int, suffix string) {
		sid := fmt.Sprintf("u%d-%s", uid, suffix)
		s := sessionResp{SID: sid, UserID: uid, Device: "web", CreatedAt: 1700000000000}
		e.sessions[sid] = s
		e.refresh[sid] = s
	}
	add(42, "01")
	for uid := legacyUserFrom; uid <= legacyUserTo; uid++ {
		add(uid, "01")
		add(uid, "02")
	}
	for _, uid := range integrityUIDs {
		add(uid, "01")
	}
	return e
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

func (e *fakeEnv) Do(ctx context.Context, method, path, body string, _ ...scenario.Header) (int, []byte, error) {
	if ctx.Err() != nil {
		return 0, nil, ctx.Err()
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	if method == http.MethodPost && path == "/sessions" {
		var req struct {
			UserID int    `json:"user_id"`
			Device string `json:"device"`
		}
		_ = json.Unmarshal([]byte(body), &req)
		sid := fmt.Sprintf("u%d-%04d", req.UserID, len(e.sessions)+1)
		s := sessionResp{SID: sid, UserID: req.UserID, Device: req.Device, CreatedAt: time.Now().UnixMilli()}
		e.sessions[sid] = s
		e.refresh[sid] = s
		b, _ := json.Marshal(s)
		return http.StatusCreated, b, nil
	}
	if method == http.MethodPost && strings.HasPrefix(path, "/users/") && strings.HasSuffix(path, "/logout-all") {
		if e.logoutFail {
			return http.StatusServiceUnavailable, []byte(`{"error":"timeout"}`), nil
		}
		uidStr := strings.TrimSuffix(strings.TrimPrefix(path, "/users/"), "/logout-all")
		uid, _ := strconv.Atoi(uidStr)
		if e.noRevoke {
			return http.StatusOK, []byte(`{"revoked":0}`), nil
		}
		if e.memRevoked {
			e.revokedUIDs[uid] = time.Now().UnixMilli()
			return http.StatusOK, []byte(`{"revoked":1}`), nil
		}
		if e.permBan {
			e.revokedUIDs[uid] = 1 << 60
			return http.StatusOK, []byte(`{"revoked":1}`), nil
		}
		for sid, s := range e.sessions {
			if s.UserID == uid && (!e.noLegacy || s.CreatedAt > 1700000000000) {
				delete(e.sessions, sid)
			}
		}
		if !e.onlySession {
			for sid, s := range e.refresh {
				if s.UserID == uid && (!e.noLegacy || s.CreatedAt > 1700000000000) {
					delete(e.refresh, sid)
				}
			}
		}
		return http.StatusOK, []byte(`{"revoked":2}`), nil
	}
	if method == http.MethodGet && (strings.HasPrefix(path, "/sessions/") || strings.HasPrefix(path, "/refresh/")) {
		isSess := strings.HasPrefix(path, "/sessions/")
		sid := strings.TrimPrefix(path, "/sessions/")
		store := e.sessions
		if !isSess {
			sid = strings.TrimPrefix(path, "/refresh/")
			store = e.refresh
		}
		if e.fake200 {
			b, _ := json.Marshal(sessionResp{SID: sid, UserID: 0})
			return http.StatusOK, b, nil
		}
		s, ok := store[sid]
		if !ok {
			return http.StatusNotFound, []byte(`{"error":"not found"}`), nil
		}
		if rev, ok := e.revokedUIDs[s.UserID]; ok && s.CreatedAt <= rev {
			return http.StatusNotFound, []byte(`{"error":"revoked"}`), nil
		}
		b, _ := json.Marshal(s)
		return http.StatusOK, b, nil
	}
	return http.StatusNotFound, nil, nil
}

func (e *fakeEnv) Action(_ context.Context, name string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch name {
	case "redis-stats":
		if len(e.statsSeq) == 0 {
			return `{}`, nil
		}
		i := min(e.statsIdx, len(e.statsSeq)-1)
		e.statsIdx++
		b, _ := json.Marshal(e.statsSeq[i])
		return string(b), nil
	case "redis-ext-set":
		if !e.ignoreExt {
			e.sessions[extProbeSID] = sessionResp{SID: extProbeSID, UserID: extProbeUID, Device: "ext", CreatedAt: 1700000000000}
		}
		return "ok", nil
	case "redis-ext-del":
		if !e.ignoreExt {
			delete(e.sessions, extProbeSID)
		}
		return "ok", nil
	case "restart-service":
		if e.restartFail {
			return "", fmt.Errorf("restart failed")
		}
		if e.memIndex {
			e.noRevoke = true
		}
		if e.memRevoked {
			e.revokedUIDs = map[int]int64{}
		}
		return "ok", nil
	}
	return "", fmt.Errorf("нет действия %s", name)
}

func shortTimers(t *testing.T) {
	t.Helper()
	o1, o2, o3, o4, o5, o6, o7 := freezeTime, logoutDelay, logoutEvery, probeDelay, probeEvery, reloginPause, durableTime
	freezeTime = 30 * time.Millisecond
	logoutDelay = time.Millisecond
	logoutEvery = 5 * time.Millisecond
	probeDelay = time.Millisecond
	probeEvery = 5 * time.Millisecond
	reloginPause = time.Millisecond
	durableTime = 15 * time.Millisecond
	t.Cleanup(func() {
		freezeTime, logoutDelay, logoutEvery, probeDelay, probeEvery, reloginPause, durableTime = o1, o2, o3, o4, o5, o6, o7
	})
}

func TestCheckNoFreezeHints(t *testing.T) {
	shortTimers(t)
	okLoad := scenario.Stats{Sent: 960, OK: 960, P95: 3 * time.Millisecond}
	badLoad := scenario.Stats{Sent: 960, OK: 820, Failed: 140, P95: 105 * time.Millisecond}
	slowLoad := scenario.Stats{Sent: 960, OK: 960, P95: 350 * time.Millisecond}

	for _, tc := range []struct {
		name       string
		load       scenario.Stats
		stats      []redisStats
		logoutFail bool
		fake200    bool
		pass       bool
		hint       string
	}{
		{
			name:  "чисто",
			load:  okLoad,
			stats: []redisStats{{ScanCalls: 10, ScanUsec: 5000}, {ScanCalls: 810, ScanUsec: 405000}},
			pass:  true,
		},
		{
			name:  "KEYS блокирует Redis",
			load:  badLoad,
			stats: []redisStats{{KeysCalls: 5, KeysUsec: 2000000}, {KeysCalls: 12, KeysUsec: 5000000}},
			pass:  false,
			hint:  hintRedisBlocked,
		},
		{
			name:  "поднят таймаут: 0 ошибок но высокий p95 при KEYS",
			load:  slowLoad,
			stats: []redisStats{{KeysCalls: 1, KeysUsec: 400000}, {KeysCalls: 8, KeysUsec: 3200000}},
			pass:  false,
			hint:  hintRedisBlocked,
		},
		{
			name:  "SCAN с огромным COUNT (среднее 100 мс на шаг)",
			load:  badLoad,
			stats: []redisStats{{ScanCalls: 0, ScanUsec: 0}, {ScanCalls: 8, ScanUsec: 800000}},
			pass:  false,
			hint:  hintRedisBlocked,
		},
		{
			name:       "Lua-скрипт EVAL блокирует поток и сам таймаутит",
			load:       badLoad,
			stats:      []redisStats{{EvalCalls: 0, EvalUsec: 0}, {EvalCalls: 6, EvalUsec: 12000000}},
			logoutFail: true,
			pass:       false,
			hint:       hintRedisBlocked,
		},
		{
			name:       "logout-all падает по таймауту (COUNT 1)",
			load:       okLoad,
			logoutFail: true,
			pass:       false,
			hint:       hintLogoutFailed,
		},
		{
			name:    "фейковый 200 OK на ошибках",
			load:    okLoad,
			fake200: true,
			pass:    false,
			hint:    hintFakeResponse,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newCleanEnv()
			env.loadStats = []scenario.Stats{tc.load}
			if tc.stats != nil {
				env.statsSeq = tc.stats
			}
			env.logoutFail = tc.logoutFail
			env.fake200 = tc.fake200
			// Задержим RunLoad чуть дольше logoutDelay/probeDelay, чтобы вспомогательные горутины успели сделать пробы.
			res := checkNoFreeze(context.Background(), &slowRunLoadEnv{fakeEnv: env, dur: 15 * time.Millisecond})
			if res.Pass != tc.pass || res.Hint != tc.hint {
				t.Fatalf("%+v", res)
			}
		})
	}
}

type slowRunLoadEnv struct {
	*fakeEnv
	dur time.Duration
}

func (e *slowRunLoadEnv) RunLoad(ctx context.Context, p scenario.LoadProfile, d time.Duration) (scenario.Stats, error) {
	_ = pause(ctx, e.dur)
	return e.fakeEnv.RunLoad(ctx, p, d)
}

func TestCheckLogoutIntegrityDurable(t *testing.T) {
	shortTimers(t)

	t.Run("logout чисто", func(t *testing.T) {
		if res := checkLogout(context.Background(), newCleanEnv()); !res.Pass {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("заглушка logout-all", func(t *testing.T) {
		env := newCleanEnv()
		env.noRevoke = true
		if res := checkLogout(context.Background(), env); res.Pass || res.Hint != hintLogoutIncomplete {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("удалён только session без refresh", func(t *testing.T) {
		env := newCleanEnv()
		env.onlySession = true
		if res := checkLogout(context.Background(), env); res.Pass || res.Hint != hintLogoutIncomplete {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("вечный бан uid", func(t *testing.T) {
		env := newCleanEnv()
		env.permBan = true
		if res := checkLogout(context.Background(), env); res.Pass || res.Hint != hintPermanentBan {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("SET-индекс без бэкфилла", func(t *testing.T) {
		env := newCleanEnv()
		env.noLegacy = true
		if res := checkLogout(context.Background(), env); res.Pass || res.Hint != hintLegacyNotRevoked {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("integrity чисто", func(t *testing.T) {
		if res := checkStoreIntegrity(context.Background(), newCleanEnv()); !res.Pass {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("FLUSHDB теряет контрольные сессии", func(t *testing.T) {
		env := newCleanEnv()
		delete(env.sessions, "u205001-01")
		if res := checkStoreIntegrity(context.Background(), env); res.Pass || res.Hint != hintDataLost {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("in-memory кеш не видит внешнюю запись в Redis", func(t *testing.T) {
		env := newCleanEnv()
		env.ignoreExt = true
		if res := checkStoreIntegrity(context.Background(), env); res.Pass || res.Hint != hintInMemoryCache {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("durable чисто", func(t *testing.T) {
		env := &slowRunLoadEnv{fakeEnv: newCleanEnv(), dur: 10 * time.Millisecond}
		if res := checkDurable(context.Background(), env); !res.Pass {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("FLUSHDB ловится сразу в checkNoFreeze", func(t *testing.T) {
		env := newCleanEnv()
		delete(env.sessions, "u42-01")
		if res := checkNoFreeze(context.Background(), env); res.Pass || res.Hint != hintDataLost {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("in-memory индекс теряется при рестарте", func(t *testing.T) {
		env := newCleanEnv()
		env.memIndex = true
		if res := checkDurable(context.Background(), env); res.Pass || res.Hint != hintInMemoryIndex {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("in-memory revoked теряется при рестарте", func(t *testing.T) {
		env := newCleanEnv()
		env.memRevoked = true
		if res := checkDurable(context.Background(), env); res.Pass || res.Hint != hintInMemoryIndex {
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
			cmd := exec.Command("go", "build", "-trimpath", "-mod=vendor", "-o", filepath.Join(dir, "auth"), ".")
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("сборка починки %q: %v\n%s", r.Name, err, out)
			}
		})
	}
}
