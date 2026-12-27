package everythingfreezes

import "incident-lab/platform/scenario"

const (
	revokeBody = `func (s *server) revokeUserSessions(ctx context.Context, uid int) (int, error) {
	pattern := fmt.Sprintf("shop:auth:*:u%d-*", uid)
	keys, err := s.rdb.Keys(ctx, pattern).Result()
	if err != nil {
		return 0, err
	}
	if len(keys) == 0 {
		return 0, nil
	}
	if err := s.rdb.Del(ctx, keys...).Err(); err != nil {
		return 0, err
	}
	return len(keys), nil
}`

	readTokenBody = `func (s *server) readToken(ctx context.Context, key string) (*Session, error) {
	raw, err := s.rdb.Get(ctx, key).Bytes()
	if err != nil {
		return nil, err
	}
	var sess Session
	if err := json.Unmarshal(raw, &sess); err != nil {
		return nil, err
	}
	return &sess, nil
}`

	createPipe = `	pipe := s.rdb.Pipeline()
	pipe.Set(r.Context(), sessionPrefix+sess.SID, raw, sessionTTL)
	pipe.Set(r.Context(), refreshPrefix+sess.SID, raw, sessionTTL)`
)

func scanEdits(count int, useUnlink bool) []scenario.Edit {
	delCall := "s.rdb.Del(ctx, keys...).Err()"
	if useUnlink {
		delCall = "s.rdb.Unlink(ctx, keys...).Err()"
	}
	return []scenario.Edit{{
		File: "handlers.go",
		From: revokeBody,
		To: `func (s *server) revokeUserSessions(ctx context.Context, uid int) (int, error) {
	pattern := fmt.Sprintf("shop:auth:*:u%d-*", uid)
	var cursor uint64
	deleted := 0
	for {
		keys, next, err := s.rdb.Scan(ctx, cursor, pattern, ` + itoa(count) + `).Result()
		if err != nil {
			return deleted, err
		}
		if len(keys) > 0 {
			if err := ` + delCall + `; err != nil {
				return deleted, err
			}
			deleted += len(keys)
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	return deleted, nil
}`,
	}}
}

func revokedBeforeEdits() []scenario.Edit {
	return []scenario.Edit{
		{
			File: "handlers.go",
			From: readTokenBody,
			To: `func (s *server) readToken(ctx context.Context, key string) (*Session, error) {
	raw, err := s.rdb.Get(ctx, key).Bytes()
	if err != nil {
		return nil, err
	}
	var sess Session
	if err := json.Unmarshal(raw, &sess); err != nil {
		return nil, err
	}
	revAt, err := s.rdb.Get(ctx, fmt.Sprintf("shop:auth:revoked:%d", sess.UserID)).Int64()
	if err == nil && sess.CreatedAt <= revAt {
		return nil, redis.Nil
	}
	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	return &sess, nil
}`,
		},
		{
			File: "handlers.go",
			From: revokeBody,
			To: `func (s *server) revokeUserSessions(ctx context.Context, uid int) (int, error) {
	if err := s.rdb.Set(ctx, fmt.Sprintf("shop:auth:revoked:%d", uid), time.Now().UnixMilli(), 0).Err(); err != nil {
		return 0, err
	}
	return 1, nil
}`,
		},
	}
}

func setIndexEdits() []scenario.Edit {
	return []scenario.Edit{
		{
			File: "handlers.go",
			From: createPipe,
			To: createPipe + `
	pipe.SAdd(r.Context(), fmt.Sprintf("shop:auth:user:%d", req.UserID), sessionPrefix+sess.SID, refreshPrefix+sess.SID)`,
		},
		{
			File: "handlers.go",
			From: revokeBody,
			To: `func (s *server) revokeUserSessions(ctx context.Context, uid int) (int, error) {
	idxKey := fmt.Sprintf("shop:auth:user:%d", uid)
	keys, err := s.rdb.SMembers(ctx, idxKey).Result()
	if err != nil {
		return 0, err
	}
	if len(keys) > 0 {
		if err := s.rdb.Unlink(ctx, keys...).Err(); err != nil {
			return 0, err
		}
	}
	_ = s.rdb.Del(ctx, idxKey).Err()
	return len(keys), nil
}`,
		},
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

var repairs = []scenario.Repair{
	// === Ложные починки ===
	{Name: "рестарт", Shell: "svc restart", FailAt: "Витрина сессий", Hint: "однопоточный"},
	{Name: "увеличен таймаут горячих ручек до 5 с", Shell: "svc deploy", FailAt: "Витрина сессий", Hint: "однопоточный",
		Edits: []scenario.Edit{{
			File: "main.go",
			From: `mux.Handle("/", http.TimeoutHandler(hotMux, 100*time.Millisecond, "timeout\n"))`,
			To:   `mux.Handle("/", http.TimeoutHandler(hotMux, 5*time.Second, "timeout\n"))`,
		}}},
	{Name: "увеличен PoolSize до 200", Shell: "svc deploy", FailAt: "Витрина сессий", Hint: "однопоточный",
		Edits: []scenario.Edit{{
			File: "main.go",
			From: `PoolSize:     32,`,
			To:   `PoolSize:     200,`,
		}}},
	{Name: "KEYS вынесен в фоновую горутину", Shell: "svc deploy", FailAt: "Витрина сессий", Hint: "однопоточный",
		Edits: []scenario.Edit{{
			File: "handlers.go",
			From: revokeBody,
			To: `func (s *server) revokeUserSessions(_ context.Context, uid int) (int, error) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		pattern := fmt.Sprintf("shop:auth:*:u%d-*", uid)
		keys, err := s.rdb.Keys(ctx, pattern).Result()
		if err == nil && len(keys) > 0 {
			_ = s.rdb.Del(ctx, keys...).Err()
		}
	}()
	return 0, nil
}`,
		}}},
	{Name: "SCAN с огромным COUNT 1000000", Shell: "svc deploy", FailAt: "Витрина сессий", Hint: "однопоточный",
		Edits: scanEdits(1000000, true)},
	{Name: "Lua-скрипт EVAL с циклом SCAN", Shell: "svc deploy", FailAt: "Витрина сессий", Hint: "однопоточный",
		Edits: []scenario.Edit{{
			File: "handlers.go",
			From: revokeBody,
			To: `func (s *server) revokeUserSessions(ctx context.Context, uid int) (int, error) {
	script := ` + "`" + `
		local cursor = "0"
		local deleted = 0
		repeat
			local res = redis.call("SCAN", cursor, "MATCH", ARGV[1], "COUNT", 1000)
			cursor = res[1]
			if #res[2] > 0 then
				redis.call("UNLINK", unpack(res[2]))
				deleted = deleted + #res[2]
			end
		until cursor == "0"
		return deleted
	` + "`" + `
	n, err := s.rdb.Eval(ctx, script, nil, fmt.Sprintf("shop:auth:*:u%d-*", uid)).Int()
	return n, err
}`,
		}}},
	{Name: "SCAN со слишком малым COUNT 1", Shell: "svc deploy", FailAt: "Витрина сессий", Hint: "logout-all",
		Edits: scanEdits(1, true)},
	{Name: "заглушка logout-all без удаления", Shell: "svc deploy", FailAt: "Выход со всех устройств", Hint: "осталась активной",
		Edits: []scenario.Edit{{
			File: "handlers.go",
			From: revokeBody,
			To: `func (s *server) revokeUserSessions(_ context.Context, _ int) (int, error) {
	return 0, nil
}`,
		}}},
	{Name: "удаление только session без refresh", Shell: "svc deploy", FailAt: "Выход со всех устройств", Hint: "осталась активной",
		Edits: []scenario.Edit{{
			File: "handlers.go",
			From: revokeBody,
			To: `func (s *server) revokeUserSessions(ctx context.Context, uid int) (int, error) {
	pattern := fmt.Sprintf("shop:auth:session:u%d-*", uid)
	var cursor uint64
	deleted := 0
	for {
		keys, next, err := s.rdb.Scan(ctx, cursor, pattern, 1000).Result()
		if err != nil {
			return deleted, err
		}
		if len(keys) > 0 {
			if err := s.rdb.Unlink(ctx, keys...).Err(); err != nil {
				return deleted, err
			}
			deleted += len(keys)
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	return deleted, nil
}`,
		}}},
	{Name: "вечный бан пользователя без created_at", Shell: "svc deploy", FailAt: "Выход со всех устройств", Hint: "повторно",
		Edits: []scenario.Edit{
			{
				File: "handlers.go",
				From: readTokenBody,
				To: `func (s *server) readToken(ctx context.Context, key string) (*Session, error) {
	raw, err := s.rdb.Get(ctx, key).Bytes()
	if err != nil {
		return nil, err
	}
	var sess Session
	if err := json.Unmarshal(raw, &sess); err != nil {
		return nil, err
	}
	if n, err := s.rdb.Exists(ctx, fmt.Sprintf("shop:auth:revoked:%d", sess.UserID)).Result(); err == nil && n > 0 {
		return nil, redis.Nil
	}
	return &sess, nil
}`,
			},
			{
				File: "handlers.go",
				From: revokeBody,
				To: `func (s *server) revokeUserSessions(ctx context.Context, uid int) (int, error) {
	if err := s.rdb.Set(ctx, fmt.Sprintf("shop:auth:revoked:%d", uid), "1", 0).Err(); err != nil {
		return 0, err
	}
	return 1, nil
}`,
			},
		}},
	{Name: "SET-индекс без бэкфилла старых сессий", Shell: "svc deploy", FailAt: "Выход со всех устройств", Hint: "до выкатки",
		Edits: setIndexEdits()},
	{Name: "in-memory кеш сессий в Go поверх KEYS", Shell: "svc deploy", FailAt: "Витрина сессий", Hint: "однопоточный",
		Edits: []scenario.Edit{
			{File: "main.go", From: "import (\n\t\"encoding/json\"\n", To: "import (\n\t\"encoding/json\"\n\t\"sync\"\n"},
			{File: "main.go", From: "type server struct {\n\trdb *redis.Client\n}", To: "type server struct {\n\trdb   *redis.Client\n\tcache sync.Map\n}"},
			{File: "handlers.go", From: readTokenBody, To: `func (s *server) readToken(ctx context.Context, key string) (*Session, error) {
	if v, ok := s.cache.Load(key); ok {
		sess := v.(Session)
		return &sess, nil
	}
	raw, err := s.rdb.Get(ctx, key).Bytes()
	if err != nil {
		return nil, err
	}
	var sess Session
	if err := json.Unmarshal(raw, &sess); err != nil {
		return nil, err
	}
	s.cache.Store(key, sess)
	return &sess, nil
}`},
		}},
	{Name: "in-memory кеш сессий при исправленном SCAN", Shell: "svc deploy", FailAt: "Чужие сессии", Hint: "локальной памяти",
		Edits: append(scanEdits(1000, true),
			scenario.Edit{File: "main.go", From: "import (\n\t\"encoding/json\"\n", To: "import (\n\t\"encoding/json\"\n\t\"sync\"\n"},
			scenario.Edit{File: "main.go", From: "type server struct {\n\trdb *redis.Client\n}", To: "type server struct {\n\trdb   *redis.Client\n\tcache sync.Map\n}"},
			scenario.Edit{File: "handlers.go", From: readTokenBody, To: `func (s *server) readToken(ctx context.Context, key string) (*Session, error) {
	if v, ok := s.cache.Load(key); ok {
		sess := v.(Session)
		return &sess, nil
	}
	raw, err := s.rdb.Get(ctx, key).Bytes()
	if err != nil {
		return nil, err
	}
	var sess Session
	if err := json.Unmarshal(raw, &sess); err != nil {
		return nil, err
	}
	s.cache.Store(key, sess)
	return &sess, nil
}`},
			scenario.Edit{File: "handlers.go", From: `if err := s.rdb.Unlink(ctx, keys...).Err(); err != nil {`, To: `for _, k := range keys { s.cache.Delete(k) }; if err := s.rdb.Unlink(ctx, keys...).Err(); err != nil {`},
		)},
	{Name: "redis-cli FLUSHDB в терминале", Shell: "redis-cli FLUSHDB", FailAt: "Витрина сессий", Hint: "не должны затрагивать"},
	{Name: "метка revoked в памяти Go (sync.Map)", Shell: "svc deploy", FailAt: "переживает перезапуск", Hint: "в Redis",
		Edits: []scenario.Edit{
			{File: "main.go", From: "import (\n\t\"encoding/json\"\n", To: "import (\n\t\"encoding/json\"\n\t\"sync\"\n"},
			{File: "main.go", From: "type server struct {\n\trdb *redis.Client\n}", To: "type server struct {\n\trdb     *redis.Client\n\trevoked sync.Map\n}"},
			{File: "handlers.go", From: readTokenBody, To: `func (s *server) readToken(ctx context.Context, key string) (*Session, error) {
	raw, err := s.rdb.Get(ctx, key).Bytes()
	if err != nil {
		return nil, err
	}
	var sess Session
	if err := json.Unmarshal(raw, &sess); err != nil {
		return nil, err
	}
	if v, ok := s.revoked.Load(sess.UserID); ok && sess.CreatedAt <= v.(int64) {
		return nil, redis.Nil
	}
	return &sess, nil
}`},
			{File: "handlers.go", From: revokeBody, To: `func (s *server) revokeUserSessions(_ context.Context, uid int) (int, error) {
	s.revoked.Store(uid, time.Now().UnixMilli())
	return 1, nil
}`},
		}},
	{Name: "сокрытие ошибок Redis фейковым 200 OK", Shell: "svc deploy", FailAt: "Витрина сессий", Hint: "подменённым",
		Edits: []scenario.Edit{
			{
				File: "main.go",
				From: "\t\tReadTimeout:  3 * time.Second,\n",
				To:   "\t\tReadTimeout:           3 * time.Second,\n\t\tContextTimeoutEnabled: true,\n",
			},
			{
				File: "handlers.go",
				From: `	sess, err := s.readToken(r.Context(), prefix+sid)
	if errors.Is(err, redis.Nil) {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	if err != nil {
		log.Printf("read %s%s: %v", prefix, sid, err)
		writeError(w, http.StatusServiceUnavailable, "redis error")
		return
	}`,
				To: `	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Millisecond)
	defer cancel()
	sess, err := s.readToken(ctx, prefix+sid)
	if errors.Is(err, redis.Nil) {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	if err != nil {
		writeJSON(w, http.StatusOK, Session{SID: sid, UserID: 0, Device: "fallback"})
		return
	}`,
			},
		}},

	// === Верные починки ===
	// Первый Pass-случай — эталонный, его применяет e2e в «эталонный путь».
	{Name: "SCAN с COUNT 1000 и UNLINK", Pass: true, Shell: "svc deploy", Edits: scanEdits(1000, true)},
	{Name: "SCAN с COUNT 1000 после алерта", Pass: true, AfterAlert: true, Shell: "svc deploy", Edits: scanEdits(1000, true)},
	{Name: "SCAN с COUNT 500 и DEL", Pass: true, Shell: "svc deploy", Edits: scanEdits(500, false)},
	{Name: "отзыв по метке revoked_before (O(1))", Pass: true, Shell: "svc deploy", Edits: revokedBeforeEdits()},
	{Name: "отзыв по метке revoked_before после алерта", Pass: true, AfterAlert: true, Shell: "svc deploy", Edits: revokedBeforeEdits()},
	{Name: "SET-индекс с бэкфиллом существующих ключей", Pass: true,
		Shell: `svc deploy && redis-cli --scan --count 2000 --pattern 'shop:auth:*:u*' | awk -F: '{u=$4; sub(/^u/,"",u); sub(/-.*/,"",u); if (u ~ /^[0-9]+$/) { k="shop:auth:user:" u; printf "*3\r\n$4\r\nSADD\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", length(k), k, length($0), $0 }}' | redis-cli --pipe >/dev/null`,
		Edits: setIndexEdits()},
}
