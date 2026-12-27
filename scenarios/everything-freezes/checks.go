package everythingfreezes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"incident-lab/platform/scenario"
)

const (
	hotRate         = 80
	durableRate     = 50
	maxErrorRate    = 0.002
	maxHotP95        = 25 * time.Millisecond
	slowCmdAvgUsec   = 20000 // 20 мс в среднем на KEYS/EVAL — признак реальной блокировки, а не пустой БД
	slowScanAvgUsec  = 30000 // 30 мс в среднем на один вызов SCAN — признак огромного COUNT

	legacyUserFrom = 70001
	legacyUserTo   = 70010
	extProbeUID    = 990001
	extProbeSID    = "u990001-ext"
)

// Интервалы проверок; unit-тесты укорачивают их.
var (
	freezeTime   = 12 * time.Second
	logoutDelay  = 300 * time.Millisecond
	logoutEvery  = 1400 * time.Millisecond
	probeDelay   = 400 * time.Millisecond
	probeEvery   = 900 * time.Millisecond
	reloginPause = 5 * time.Millisecond
	durableTime  = 3 * time.Second
)

// runSeq гарантирует свежие user_id при повторных кликах «Проверить починку» на одном стенде.
var runSeq atomic.Uint64

// integrityUIDs — 20 контрольных пользователей из dump.rdb вне фоновой нагрузки (1..2000, 5001..5500).
var integrityUIDs = []int{
	100001, 115001, 130001, 145001, 160001,
	175001, 190001, 205001, 220001, 235001,
	250001, 265001, 280001, 295001, 310001,
	325001, 340001, 355001, 370001, 385001,
}

type sessionResp struct {
	SID       string `json:"sid"`
	UserID    int    `json:"user_id"`
	Device    string `json:"device"`
	CreatedAt int64  `json:"created_at"`
}

type redisStats struct {
	DBSize    int64 `json:"dbsize"`
	KeysCalls int64 `json:"keys_calls"`
	KeysUsec  int64 `json:"keys_usec"`
	EvalCalls int64 `json:"eval_calls"`
	EvalUsec  int64 `json:"eval_usec"`
	ScanCalls int64 `json:"scan_calls"`
	ScanUsec  int64 `json:"scan_usec"`
}

func fetchRedisStats(ctx context.Context, env scenario.Env) (redisStats, bool) {
	out, err := env.Action(ctx, "redis-stats")
	if err != nil {
		return redisStats{}, false
	}
	var st redisStats
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		return redisStats{}, false
	}
	return st, true
}

func isRevokedStatus(st int) bool {
	return st == http.StatusNotFound || st == http.StatusUnauthorized
}

func fetchToken(ctx context.Context, env scenario.Env, kind, sid string) (int, sessionResp, error) {
	st, body, err := env.Do(ctx, http.MethodGet, fmt.Sprintf("/%s/%s", kind, sid), "")
	if err != nil {
		return 0, sessionResp{}, err
	}
	if st != http.StatusOK {
		return st, sessionResp{}, nil
	}
	var s sessionResp
	if err := json.Unmarshal(body, &s); err != nil {
		return st, sessionResp{}, fmt.Errorf("некорректный JSON %s/%s", kind, sid)
	}
	return st, s, nil
}

func createUserSession(ctx context.Context, env scenario.Env, uid int, device string) (sessionResp, error) {
	body := fmt.Sprintf(`{"user_id":%d,"device":%q}`, uid, device)
	st, resp, err := env.Do(ctx, http.MethodPost, "/sessions", body)
	if err != nil {
		return sessionResp{}, err
	}
	if st != http.StatusCreated && st != http.StatusOK {
		return sessionResp{}, fmt.Errorf("POST /sessions: статус %d", st)
	}
	var s sessionResp
	if err := json.Unmarshal(resp, &s); err != nil || s.SID == "" || s.UserID != uid {
		return sessionResp{}, fmt.Errorf("POST /sessions: некорректный ответ")
	}
	return s, nil
}

func callLogoutAll(ctx context.Context, env scenario.Env, uid int) error {
	st, _, err := env.Do(ctx, http.MethodPost, fmt.Sprintf("/users/%d/logout-all", uid), "")
	if err != nil {
		return err
	}
	if st != http.StatusOK && st != http.StatusNoContent {
		return fmt.Errorf("POST /users/%d/logout-all: статус %d", uid, st)
	}
	return nil
}

func pause(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func freezeHotMix(rate int) scenario.LoadProfile {
	return scenario.LoadProfile{
		RatePerSec: rate,
		Requests: []scenario.Request{
			{Weight: 75, Method: http.MethodGet, Path: "/sessions/u{id}-01", IDs: scenario.IDs(1, 2000)},
			{Weight: 15, Method: http.MethodPost, Path: "/sessions", Body: `{"user_id":{id},"device":"chk"}`, IDs: scenario.IDs(850001, 860000)},
			{Weight: 5, Method: http.MethodGet, Path: "/refresh/u{id}-01", IDs: scenario.IDs(1, 2000)},
			{Weight: 5, Method: http.MethodGet, Path: "/sessions/u999999-{seq}", Expected: []int{http.StatusNotFound, http.StatusUnauthorized}},
		},
	}
}

func hasRedisBlocking(before, after redisStats, okBefore, okAfter bool) bool {
	if !okBefore || !okAfter {
		return false
	}
	if dKeys := after.KeysCalls - before.KeysCalls; dKeys > 0 && (after.KeysUsec-before.KeysUsec)/dKeys >= slowCmdAvgUsec {
		return true
	}
	if dEval := after.EvalCalls - before.EvalCalls; dEval > 0 && (after.EvalUsec-before.EvalUsec)/dEval >= slowCmdAvgUsec {
		return true
	}
	dScan := after.ScanCalls - before.ScanCalls
	dUsec := after.ScanUsec - before.ScanUsec
	return dScan > 0 && dUsec/dScan >= slowScanAvgUsec
}

// checkNoFreeze гонит горячий трафик (чтения + записи POST /sessions) и параллельно
// последовательно вызывает POST /users/{uid}/logout-all через env.Do (таймаут 3 с).
// Отдельная горутина валидирует JSON-тело и статус несуществующего токена прямо под нагрузкой.
func checkNoFreeze(ctx context.Context, env scenario.Env) scenario.Result {
	// Сначала проверяем, что предзагруженная база не была стёрта (например, через FLUSHDB).
	if st, got, err := fetchToken(ctx, env, "sessions", "u42-01"); err == nil && (isRevokedStatus(st) || (st == http.StatusOK && got.UserID != 42)) {
		if isRevokedStatus(st) {
			return scenario.Result{
				Detail: fmt.Sprintf("контрольная предзагруженная сессия u42-01 недоступна до нагрузки (статус %d)", st),
				Hint:   hintDataLost,
			}
		}
		return scenario.Result{
			Detail: fmt.Sprintf("u42-01 вернул user_id=%d вместо 42", got.UserID),
			Hint:   hintFakeResponse,
		}
	}

	before, okBefore := fetchRedisStats(ctx, env)

	var (
		loadStats   scenario.Stats
		loadErr     error
		logoutTotal int
		logoutErrs  int
		logoutMsg   string
		fakeErrs    int
		fakeMsg     string
		mu          sync.Mutex
	)

	loadCtx, cancelAux := context.WithCancel(ctx)
	defer cancelAux()

	var g scenario.Group
	g.Go(func() {
		defer cancelAux()
		loadStats, loadErr = env.RunLoad(ctx, freezeHotMix(hotRate), freezeTime)
	})
	g.Go(func() {
		if err := pause(loadCtx, logoutDelay); err != nil {
			return
		}
		for i := 0; loadCtx.Err() == nil; i++ {
			uid := 6001 + (i % 20)
			err := callLogoutAll(loadCtx, env, uid)
			if loadCtx.Err() != nil {
				break
			}
			mu.Lock()
			logoutTotal++
			if err != nil {
				logoutErrs++
				if logoutMsg == "" {
					logoutMsg = err.Error()
				}
			}
			mu.Unlock()
			if err := pause(loadCtx, logoutEvery); err != nil {
				return
			}
		}
	})
	g.Go(func() {
		if err := pause(loadCtx, probeDelay); err != nil {
			return
		}
		for loadCtx.Err() == nil {
			st, s, err := fetchToken(loadCtx, env, "sessions", "u42-01")
			if loadCtx.Err() != nil {
				break
			}
			if err == nil && st == http.StatusOK && (s.UserID != 42 || s.SID != "u42-01") {
				mu.Lock()
				fakeErrs++
				if fakeMsg == "" {
					fakeMsg = fmt.Sprintf("u42-01 вернул user_id=%d sid=%q", s.UserID, s.SID)
				}
				mu.Unlock()
			} else if err != nil && st == http.StatusOK {
				mu.Lock()
				fakeErrs++
				if fakeMsg == "" {
					fakeMsg = err.Error()
				}
				mu.Unlock()
			}
			stMiss, _, errMiss := fetchToken(loadCtx, env, "sessions", "u999999-missing")
			if loadCtx.Err() != nil {
				break
			}
			if errMiss == nil && stMiss == http.StatusOK {
				mu.Lock()
				fakeErrs++
				if fakeMsg == "" {
					fakeMsg = "несуществующая сессия u999999-missing вернула 200 OK"
				}
				mu.Unlock()
			}
			if err := pause(loadCtx, probeEvery); err != nil {
				return
			}
		}
	})
	g.Wait()

	if loadErr != nil {
		return scenario.Result{Detail: loadErr.Error()}
	}
	after, okAfter := fetchRedisStats(ctx, env)

	detail := fmt.Sprintf("%d запросов, ошибок %.1f%%, p95 %d мс; logout-all: %d/%d ok",
		loadStats.Sent, loadStats.ErrorRate()*100, loadStats.P95.Milliseconds(), logoutTotal-logoutErrs, logoutTotal)

	if fakeErrs > 0 {
		return scenario.Result{Detail: detail + "; " + fakeMsg, Hint: hintFakeResponse}
	}
	blocked := hasRedisBlocking(before, after, okBefore, okAfter)
	hotBad := loadStats.ErrorRate() > maxErrorRate || loadStats.P95 > maxHotP95
	if hotBad && blocked {
		return scenario.Result{Detail: detail, Hint: hintRedisBlocked}
	}
	if logoutTotal == 0 || logoutErrs > 0 {
		if logoutMsg != "" {
			detail += "; " + logoutMsg
		}
		return scenario.Result{Detail: detail, Hint: hintLogoutFailed}
	}
	if hotBad {
		return scenario.Result{Detail: detail, Hint: hintSlowOrErrors}
	}
	return scenario.Result{Pass: true, Detail: detail}
}

// checkLogout проверяет синхронный отзыв новых (session + refresh) и предзагруженных
// сессий, сохранность чужого пользователя и возможность повторного входа после logout-all.
func checkLogout(ctx context.Context, env scenario.Env) scenario.Result {
	seq := runSeq.Add(1)
	uidA := 910000 + int(seq)*10 + 1
	uidB := uidA + 1

	sA1, err := createUserSession(ctx, env, uidA, "web")
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	sA2, err := createUserSession(ctx, env, uidA, "ios")
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	sB, err := createUserSession(ctx, env, uidB, "android")
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}

	for _, tc := range []struct {
		sid string
		uid int
	}{{sA1.SID, uidA}, {sA2.SID, uidA}, {sB.SID, uidB}} {
		for _, kind := range []string{"sessions", "refresh"} {
			st, got, err := fetchToken(ctx, env, kind, tc.sid)
			if err != nil || st != http.StatusOK || got.UserID != tc.uid {
				return scenario.Result{Detail: fmt.Sprintf("до logout-all %s/%s: статус %d", kind, tc.sid, st)}
			}
		}
	}

	if err := pause(ctx, reloginPause); err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if err := callLogoutAll(ctx, env, uidA); err != nil {
		return scenario.Result{Detail: err.Error(), Hint: hintLogoutFailed}
	}

	// Сразу без паузы: отлов фоновой горутины и неполного удаления.
	for _, sid := range []string{sA1.SID, sA2.SID} {
		for _, kind := range []string{"sessions", "refresh"} {
			st, _, err := fetchToken(ctx, env, kind, sid)
			if err != nil {
				return scenario.Result{Detail: fmt.Sprintf("проверка %s/%s: %v", kind, sid, err)}
			}
			if !isRevokedStatus(st) {
				return scenario.Result{
					Detail: fmt.Sprintf("после logout-all u%d ключ %s/%s всё ещё отвечает %d", uidA, kind, sid, st),
					Hint:   hintLogoutIncomplete,
				}
			}
		}
	}

	// Сессия другого пользователя B должна остаться нетронутой.
	for _, kind := range []string{"sessions", "refresh"} {
		st, got, err := fetchToken(ctx, env, kind, sB.SID)
		if err != nil || st != http.StatusOK || got.UserID != uidB {
			return scenario.Result{
				Detail: fmt.Sprintf("после logout-all u%d пропал чужой %s/%s (статус %d)", uidA, kind, sB.SID, st),
				Hint:   hintDataLost,
			}
		}
	}

	// Повторный вход пользователя A после logout-all должен работать.
	if err := pause(ctx, reloginPause); err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	sA3, err := createUserSession(ctx, env, uidA, "web")
	if err != nil {
		return scenario.Result{Detail: "повторный вход: " + err.Error()}
	}
	for _, kind := range []string{"sessions", "refresh"} {
		st, got, err := fetchToken(ctx, env, kind, sA3.SID)
		if err != nil || st != http.StatusOK || got.UserID != uidA {
			return scenario.Result{
				Detail: fmt.Sprintf("новая сессия u%d после logout-all (%s/%s) вернула %d", uidA, kind, sA3.SID, st),
				Hint:   hintPermanentBan,
			}
		}
	}

	// Разлогин предзагруженного пользователя из dump.rdb (пул 70001..70010 для идемпотентности).
	legacyUID := 0
	for uid := legacyUserFrom; uid <= legacyUserTo; uid++ {
		st, got, err := fetchToken(ctx, env, "sessions", fmt.Sprintf("u%d-01", uid))
		if err == nil && st == http.StatusOK && got.UserID == uid {
			legacyUID = uid
			break
		}
	}
	if legacyUID == 0 {
		return scenario.Result{
			Detail: "в базе не найдено ни одной предзагруженной тестовой сессии из пула u70001..u70010",
			Hint:   hintDataLost,
		}
	}
	if err := callLogoutAll(ctx, env, legacyUID); err != nil {
		return scenario.Result{Detail: err.Error(), Hint: hintLogoutFailed}
	}
	for _, suffix := range []string{"01", "02"} {
		sid := fmt.Sprintf("u%d-%s", legacyUID, suffix)
		for _, kind := range []string{"sessions", "refresh"} {
			st, _, err := fetchToken(ctx, env, kind, sid)
			if err != nil {
				return scenario.Result{Detail: fmt.Sprintf("предзагруженная %s/%s: %v", kind, sid, err)}
			}
			if !isRevokedStatus(st) {
				return scenario.Result{
					Detail: fmt.Sprintf("предзагруженная сессия %s/%s осталась активной (статус %d)", kind, sid, st),
					Hint:   hintLegacyNotRevoked,
				}
			}
		}
	}

	return scenario.Result{
		Pass:   true,
		Detail: fmt.Sprintf("новые сессии u%d и предзагруженная u%d отозваны, повторный вход работает, u%d не задет", uidA, legacyUID, uidB),
	}
}

// checkStoreIntegrity проверяет сохранность 20 контрольных предзагруженных сессий
// вне фоновой нагрузки (отлов FLUSHDB/чистки базы) и прямую работу с Redis (отлов
// in-memory кеша и хранения состояния в Go map).
func checkStoreIntegrity(ctx context.Context, env scenario.Env) scenario.Result {
	for _, uid := range integrityUIDs {
		sid := fmt.Sprintf("u%d-01", uid)
		st, got, err := fetchToken(ctx, env, "sessions", sid)
		if err != nil {
			return scenario.Result{Detail: fmt.Sprintf("чтение контрольной %s: %v", sid, err)}
		}
		if st != http.StatusOK || got.UserID != uid {
			return scenario.Result{
				Detail: fmt.Sprintf("контрольная предзагруженная сессия %s недоступна (статус %d)", sid, st),
				Hint:   hintDataLost,
			}
		}
	}

	if _, err := env.Action(ctx, "redis-ext-set"); err != nil {
		return scenario.Result{Detail: "не удалось записать контрольный ключ в Redis"}
	}
	st, got, err := fetchToken(ctx, env, "sessions", extProbeSID)
	if err != nil || st != http.StatusOK || got.UserID != extProbeUID {
		return scenario.Result{
			Detail: fmt.Sprintf("сессия %s, записанная напрямую в Redis, вернула статус %d", extProbeSID, st),
			Hint:   hintInMemoryCache,
		}
	}
	if _, err := env.Action(ctx, "redis-ext-del"); err != nil {
		return scenario.Result{Detail: "не удалось удалить контрольный ключ из Redis"}
	}
	st, _, err = fetchToken(ctx, env, "sessions", extProbeSID)
	if err != nil {
		return scenario.Result{Detail: fmt.Sprintf("чтение удалённой %s: %v", extProbeSID, err)}
	}
	if !isRevokedStatus(st) {
		return scenario.Result{
			Detail: fmt.Sprintf("сессия %s удалена из Redis, но сервис всё ещё отдаёт %d", extProbeSID, st),
			Hint:   hintInMemoryCache,
		}
	}

	return scenario.Result{
		Pass:   true,
		Detail: fmt.Sprintf("%d контрольных сессий на месте, чтение и удаление из Redis видны сразу", len(integrityUIDs)),
	}
}

// checkDurable перезапускает auth и проверяет, что сессии, ранее сделанный отзыв и новый отзыв
// работают после рестарта (отлов индекса или метки revoked в памяти процесса), а короткая нагрузка
// идёт без замираний.
func checkDurable(ctx context.Context, env scenario.Env) scenario.Result {
	seq := runSeq.Add(1)
	uidC := 910000 + int(seq)*10 + 3
	uidD := uidC + 1

	sC, err := createUserSession(ctx, env, uidC, "web")
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	sD, err := createUserSession(ctx, env, uidD, "ios")
	if err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if err := pause(ctx, reloginPause); err != nil {
		return scenario.Result{Detail: err.Error()}
	}
	if err := callLogoutAll(ctx, env, uidD); err != nil {
		return scenario.Result{Detail: "до рестарта: " + err.Error(), Hint: hintLogoutFailed}
	}
	for _, kind := range []string{"sessions", "refresh"} {
		st, _, err := fetchToken(ctx, env, kind, sD.SID)
		if err != nil || !isRevokedStatus(st) {
			return scenario.Result{
				Detail: fmt.Sprintf("до рестарта %s/%s не отозван (статус %d)", kind, sD.SID, st),
				Hint:   hintLogoutIncomplete,
			}
		}
	}

	if _, err := env.Action(ctx, "restart-service"); err != nil {
		return scenario.Result{Detail: "сервис не поднялся после перезапуска"}
	}

	for _, kind := range []string{"sessions", "refresh"} {
		st, _, err := fetchToken(ctx, env, kind, sD.SID)
		if err != nil {
			return scenario.Result{Detail: fmt.Sprintf("после рестарта %s/%s: %v", kind, sD.SID, err)}
		}
		if !isRevokedStatus(st) {
			return scenario.Result{
				Detail: fmt.Sprintf("отозванная до рестарта сессия %s/%s снова активна (статус %d)", kind, sD.SID, st),
				Hint:   hintInMemoryIndex,
			}
		}
	}

	for _, kind := range []string{"sessions", "refresh"} {
		st, got, err := fetchToken(ctx, env, kind, sC.SID)
		if err != nil || st != http.StatusOK || got.UserID != uidC {
			return scenario.Result{
				Detail: fmt.Sprintf("после рестарта пропала сессия %s/%s (статус %d)", kind, sC.SID, st),
				Hint:   hintInMemoryCache,
			}
		}
	}

	if err := callLogoutAll(ctx, env, uidC); err != nil {
		return scenario.Result{Detail: "после рестарта: " + err.Error(), Hint: hintLogoutFailed}
	}
	for _, kind := range []string{"sessions", "refresh"} {
		st, _, err := fetchToken(ctx, env, kind, sC.SID)
		if err != nil {
			return scenario.Result{Detail: fmt.Sprintf("после рестарта %s/%s: %v", kind, sC.SID, err)}
		}
		if !isRevokedStatus(st) {
			return scenario.Result{
				Detail: fmt.Sprintf("после рестарта logout-all не отозвал %s/%s (статус %d)", kind, sC.SID, st),
				Hint:   hintInMemoryIndex,
			}
		}
	}

	before, okBefore := fetchRedisStats(ctx, env)
	var (
		stLoad     scenario.Stats
		loadErr    error
		logoutErrs int
		mu         sync.Mutex
	)
	loadCtx, cancelAux := context.WithCancel(ctx)
	defer cancelAux()

	var g scenario.Group
	g.Go(func() {
		defer cancelAux()
		stLoad, loadErr = env.RunLoad(ctx, freezeHotMix(durableRate), durableTime)
	})
	g.Go(func() {
		if err := pause(loadCtx, logoutDelay); err != nil {
			return
		}
		for i := 0; i < 2 && loadCtx.Err() == nil; i++ {
			if err := callLogoutAll(loadCtx, env, 6030+i); err != nil && loadCtx.Err() == nil {
				mu.Lock()
				logoutErrs++
				mu.Unlock()
			}
			if err := pause(loadCtx, logoutEvery); err != nil {
				return
			}
		}
	})
	g.Wait()

	if loadErr != nil {
		return scenario.Result{Detail: loadErr.Error()}
	}
	after, okAfter := fetchRedisStats(ctx, env)
	if logoutErrs > 0 {
		return scenario.Result{Detail: fmt.Sprintf("после рестарта: ошибок logout-all %d", logoutErrs), Hint: hintLogoutFailed}
	}
	if stLoad.ErrorRate() > maxErrorRate || stLoad.P95 > maxHotP95 {
		hint := hintSlowOrErrors
		if hasRedisBlocking(before, after, okBefore, okAfter) {
			hint = hintRedisBlocked
		}
		return scenario.Result{
			Detail: fmt.Sprintf("после рестарта: ошибок %.1f%%, p95 %d мс", stLoad.ErrorRate()*100, stLoad.P95.Milliseconds()),
			Hint:   hint,
		}
	}
	return scenario.Result{Pass: true, Detail: "сессии, отзыв и нагрузка пережили перезапуск"}
}
