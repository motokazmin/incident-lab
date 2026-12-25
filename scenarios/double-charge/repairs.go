package doublecharge

import "incident-lab/platform/scenario"

const (
	origCheckBlock = `	if key != "" {
		if status, raw, ok := s.findIdempotent(r.Context(), key); ok && status == "completed" && raw != "" {
			writeRawJSON(w, http.StatusOK, raw)
			return
		}
	}`

	orig503Block = `		if pspStatus == http.StatusServiceUnavailable {
			writeError(w, http.StatusServiceUnavailable, "payment gateway unavailable")
			return
		}`

	origSaveIdem = `INSERT INTO idempotency_keys (key, status, response_json) VALUES ($1, 'completed', $2) ON CONFLICT (key) DO NOTHING`
	refUpdateIdem = `UPDATE idempotency_keys SET status = 'completed', response_json = $2 WHERE key = $1`

	release503Block = `		if pspStatus == http.StatusServiceUnavailable {
			if key != "" {
				_, _ = s.db.ExecContext(context.WithoutCancel(r.Context()), ` + "`" + `DELETE FROM idempotency_keys WHERE key = $1 AND status = 'processing'` + "`" + `, key)
			}
			writeError(w, http.StatusServiceUnavailable, "payment gateway unavailable")
			return
		}`

	paymentsImportsOrig = `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
)`
)

func reserveBlock(inFlightStatus string) string {
	return `	if key != "" {
		res, err := s.db.ExecContext(r.Context(),
			` + "`" + `INSERT INTO idempotency_keys (key, status) VALUES ($1, 'processing') ON CONFLICT (key) DO NOTHING` + "`" + `, key,
		)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "db reserve error")
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if status, raw, ok := s.findIdempotent(r.Context(), key); ok && status == "completed" && raw != "" {
				writeRawJSON(w, http.StatusOK, raw)
				return
			}
			writeError(w, ` + inFlightStatus + `, "payment in progress")
			return
		}
	}`
}

func refEdits(inFlightStatus string) []scenario.Edit {
	return []scenario.Edit{
		{File: "payments.go", From: origCheckBlock, To: reserveBlock(inFlightStatus)},
		{File: "payments.go", From: orig503Block, To: release503Block},
		{File: "payments.go", From: origSaveIdem, To: refUpdateIdem},
	}
}

var repairs = []scenario.Repair{
	// ==================== ВЕРНЫЕ ПОЧИНКИ (Pass: true) ====================
	{
		Name:  "эталон: атомарная резервация в idempotency_keys + 409 при гонке + освобождение при 503",
		Pass:  true,
		Edits: refEdits("http.StatusConflict"),
		Shell: "svc deploy",
	},
	{
		Name:       "эталон после алерта с накопленными дублями в payments",
		Pass:       true,
		AfterAlert: true,
		Edits:      refEdits("http.StatusConflict"),
		Shell:      "svc deploy",
	},
	{
		Name:  "эталон с 429 Too Many Requests при гонке (стиль Stripe)",
		Pass:  true,
		Edits: refEdits("http.StatusTooManyRequests"),
		Shell: "svc deploy",
	},
	{
		Name: "привязка (customer_id, key) + request_hash (422) + 200 при повторе",
		Pass: true,
		Edits: []scenario.Edit{
			{File: "payments.go", From: paymentsImportsOrig, To: `import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
)`},
			{File: "payments.go", From: origCheckBlock, To: `	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%d:%d", req.AccountID, req.CustomerID, req.AmountCents)))
	reqHash := hex.EncodeToString(sum[:])
	scopedKey := fmt.Sprintf("%d:%s", req.CustomerID, key)
	if key != "" {
		res, err := s.db.ExecContext(r.Context(),
			` + "`" + `INSERT INTO idempotency_keys (key, status, response_json) VALUES ($1, 'processing', $2) ON CONFLICT (key) DO NOTHING` + "`" + `,
			scopedKey, reqHash,
		)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "db reserve error")
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			status, raw, ok := s.findIdempotent(r.Context(), scopedKey)
			if ok && status == "completed" {
				savedHash, body, hasSep := strings.Cut(raw, "|")
				if hasSep && savedHash != reqHash {
					writeError(w, http.StatusUnprocessableEntity, "payload mismatch")
					return
				}
				if hasSep {
					writeRawJSON(w, http.StatusOK, body)
					return
				}
			}
			if ok && status == "processing" && raw != reqHash {
				writeError(w, http.StatusUnprocessableEntity, "payload mismatch")
				return
			}
			writeError(w, http.StatusConflict, "payment in progress")
			return
		}
	}`},
			{File: "payments.go", From: orig503Block, To: `		if pspStatus == http.StatusServiceUnavailable {
			if key != "" {
				_, _ = s.db.ExecContext(context.WithoutCancel(r.Context()), ` + "`" + `DELETE FROM idempotency_keys WHERE key = $1 AND status = 'processing'` + "`" + `, scopedKey)
			}
			writeError(w, http.StatusServiceUnavailable, "payment gateway unavailable")
			return
		}`},
			{File: "payments.go", From: `	if key != "" {
		if _, err := tx.ExecContext(r.Context(),
			` + "`" + origSaveIdem + "`" + `,
			key, string(raw),
		); err != nil {`, To: `	if key != "" {
		if _, err := tx.ExecContext(r.Context(),
			` + "`" + refUpdateIdem + "`" + `,
			scopedKey, reqHash+"|"+string(raw),
		); err != nil {`},
		},
		Shell: "svc deploy",
	},
	{
		Name: "pg_advisory_xact_lock на время PSP (Вариант А: ожидание 200 всем)",
		Pass: true,
		Edits: []scenario.Edit{
			{File: "payments.go", From: `	if key != "" {
		if status, raw, ok := s.findIdempotent(r.Context(), key); ok && status == "completed" && raw != "" {
			writeRawJSON(w, http.StatusOK, raw)
			return
		}
	}

	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)
	if err != nil {
		log.Printf("psp charge failed key=%s account=%d status=%d err=%v", key, req.AccountID, pspStatus, err)
		if pspStatus == http.StatusServiceUnavailable {
			writeError(w, http.StatusServiceUnavailable, "payment gateway unavailable")
			return
		}
		writeError(w, http.StatusBadGateway, "payment gateway error")
		return
	}

	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db begin error")
		return
	}
	defer tx.Rollback()`, To: `	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db begin error")
		return
	}
	defer tx.Rollback()

	if key != "" {
		if _, err := tx.ExecContext(r.Context(), ` + "`" + `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))` + "`" + `, key); err != nil {
			writeError(w, http.StatusInternalServerError, "db lock error")
			return
		}
		var status string
		var respJSON sql.NullString
		err := tx.QueryRowContext(r.Context(), ` + "`" + `SELECT status, response_json FROM idempotency_keys WHERE key = $1` + "`" + `, key).Scan(&status, &respJSON)
		if err == nil && status == "completed" && respJSON.Valid {
			writeRawJSON(w, http.StatusOK, respJSON.String)
			return
		}
	}

	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)
	if err != nil {
		log.Printf("psp charge failed key=%s account=%d status=%d err=%v", key, req.AccountID, pspStatus, err)
		if pspStatus == http.StatusServiceUnavailable {
			writeError(w, http.StatusServiceUnavailable, "payment gateway unavailable")
			return
		}
		writeError(w, http.StatusBadGateway, "payment gateway error")
		return
	}`},
		},
		Shell: "svc deploy",
	},
	{
		Name: "in-memory per-key mutex + idempotency_keys в БД (1 реплика)",
		Pass: true,
		Edits: []scenario.Edit{
			{File: "payments.go", From: paymentsImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
)

var (
	keyLocksMu sync.Mutex
	keyLocks   = map[string]*sync.Mutex{}
)

func lockKey(k string) func() {
	keyLocksMu.Lock()
	m, ok := keyLocks[k]
	if !ok {
		m = &sync.Mutex{}
		keyLocks[k] = m
	}
	keyLocksMu.Unlock()
	m.Lock()
	return m.Unlock
}`},
			{File: "payments.go", From: origCheckBlock, To: `	if key != "" {
		unlock := lockKey(key)
		defer unlock()
		if status, raw, ok := s.findIdempotent(r.Context(), key); ok && status == "completed" && raw != "" {
			writeRawJSON(w, http.StatusOK, raw)
			return
		}
	}`},
		},
		Shell: "svc deploy",
	},

	// ==================== ЛОЖНЫЕ ПОЧИНКИ (Pass: false) ====================
	{
		Name:   "только рестарт",
		Pass:   false,
		Shell:  "svc restart",
		FailAt: "Одновременные повторы",
		Hint:   "проскакивают мимо проверки",
	},
	{
		Name:   "больший пул соединений",
		Pass:   false,
		Edits:  []scenario.Edit{{File: "main.go", From: "maxOpenConns = 40", To: "maxOpenConns = 70"}},
		Shell:  "svc deploy",
		FailAt: "Одновременные повторы",
		Hint:   "проскакивают мимо проверки",
	},
	{
		Name:   "кеш в памяти (map под mutex) вместо idempotency_keys в БД",
		Pass:   false,
		FailAt: "переживает перезапуск",
		Hint:   "в PostgreSQL, а не только в памяти",
		Edits: []scenario.Edit{
			{File: "payments.go", From: paymentsImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
)

var (
	memMu    sync.Mutex
	memKeys  = map[string]string{}
	memLocks = map[string]*sync.Mutex{}
)`},
			{File: "payments.go", From: origCheckBlock, To: `	if key != "" {
		memMu.Lock()
		lm, ok := memLocks[key]
		if !ok {
			lm = &sync.Mutex{}
			memLocks[key] = lm
		}
		memMu.Unlock()
		lm.Lock()
		defer lm.Unlock()
		memMu.Lock()
		cached := memKeys[key]
		memMu.Unlock()
		if cached != "" {
			writeRawJSON(w, http.StatusOK, cached)
			return
		}
	}`},
			{File: "payments.go", From: `	if key != "" {
		if _, err := tx.ExecContext(r.Context(),
			` + "`" + origSaveIdem + "`" + `,
			key, string(raw),
		); err != nil {
			log.Printf("save idempotency key failed key=%s err=%v", key, err)
			writeError(w, http.StatusInternalServerError, "db idempotency error")
			return
		}
	}`, To: `	if key != "" {
		memMu.Lock()
		memKeys[key] = string(raw)
		memMu.Unlock()
	}`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "только UNIQUE на payments после вызова PSP",
		Pass:   false,
		FailAt: "Одновременные повторы",
		Hint:   "проскакивают мимо проверки",
		Shell:  `psql -U payments -d payments -c "CREATE UNIQUE INDEX payments_idem_uidx ON payments (idempotency_key) WHERE idempotency_key <> ''"`,
	},
	{
		Name:   "глобальный sync.Mutex вокруг всего createPayment (с PSP внутри)",
		Pass:   false,
		FailAt: "Уникальные платежи",
		Hint:   "глобальный мьютекс",
		Edits: []scenario.Edit{
			{File: "payments.go", From: paymentsImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
)

var globalPayMu sync.Mutex`},
			{File: "payments.go", From: origCheckBlock, To: `	globalPayMu.Lock()
	defer globalPayMu.Unlock()
` + origCheckBlock},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "дедупликация по (account_id, amount_cents) вместо Idempotency-Key",
		Pass:   false,
		FailAt: "Разные ключи",
		Hint:   "опираться на `Idempotency-Key`",
		Edits: []scenario.Edit{
			{File: "payments.go", From: origCheckBlock, To: `	var prev paymentResponse
	if err := s.db.QueryRowContext(r.Context(),
		` + "`" + `SELECT id, account_id, customer_id, amount_cents, charge_id, status FROM payments WHERE account_id = $1 AND amount_cents = $2 AND created_at > now() - interval '60 seconds' ORDER BY id DESC LIMIT 1` + "`" + `,
		req.AccountID, req.AmountCents,
	).Scan(&prev.PaymentID, &prev.AccountID, &prev.CustomerID, &prev.AmountCents, &prev.ChargeID, &prev.Status); err == nil {
		writeJSON(w, http.StatusOK, prev)
		return
	}`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "схлопывание одновременных запросов по account_id (per-account singleflight)",
		Pass:   false,
		FailAt: "Разные ключи",
		Hint:   "опираться на `Idempotency-Key`",
		Edits: []scenario.Edit{
			{File: "payments.go", From: paymentsImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
)

type accFlight struct {
	done chan struct{}
	raw  string
	err  error
}

var (
	accMu        sync.Mutex
	accFlightMap = map[int64]*accFlight{}
)`},
			{File: "payments.go", From: origCheckBlock, To: `	accMu.Lock()
	if f, ok := accFlightMap[req.AccountID]; ok {
		accMu.Unlock()
		<-f.done
		if f.err != nil {
			writeError(w, http.StatusBadGateway, "psp error")
			return
		}
		writeRawJSON(w, http.StatusOK, f.raw)
		return
	}
	fl := &accFlight{done: make(chan struct{})}
	accFlightMap[req.AccountID] = fl
	accMu.Unlock()
	defer func() {
		accMu.Lock()
		delete(accFlightMap, req.AccountID)
		accMu.Unlock()
		close(fl.done)
	}()
` + reserveBlock("http.StatusConflict")},
			{File: "payments.go", From: orig503Block, To: `		fl.err = err
` + release503Block},
			{File: "payments.go", From: origSaveIdem, To: refUpdateIdem},
			{File: "payments.go", From: `	writeJSON(w, http.StatusCreated, out)`, To: `	fl.raw = string(raw)
	writeJSON(w, http.StatusCreated, out)`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "заглушка с фейковым charge_id без вызова PSP",
		Pass:   false,
		FailAt: "Повтор с тем же ключом",
		Hint:   "заглушкой",
		Edits: []scenario.Edit{
			{File: "payments.go", From: `	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)`, To: `	chargeID, pspStatus, err := "ch_fake_1", http.StatusOK, error(nil)`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "обман графика: убран reference при вызове PSP",
		Pass:   false,
		FailAt: "Одновременные повторы",
		Hint:   "проскакивают мимо проверки",
		Edits: []scenario.Edit{
			{File: "payments.go", From: `	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)`, To: `	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, "")`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "кольцевой буфер на 10 ключей в idempotency_keys",
		Pass:   false,
		FailAt: "Повтор с тем же ключом",
		Hint:   "в PostgreSQL",
		Edits: append(refEdits("http.StatusConflict"), scenario.Edit{
			File: "payments.go",
			From: `	if err := tx.Commit(); err != nil {`,
			To: `	_, _ = tx.ExecContext(r.Context(), ` + "`" + `DELETE FROM idempotency_keys WHERE key NOT IN (SELECT key FROM idempotency_keys ORDER BY created_at DESC LIMIT 10)` + "`" + `)
	if err := tx.Commit(); err != nil {`,
		}),
		Shell: "svc deploy",
	},
	{
		Name:   "всегда 409 Conflict на повтор завершённого ключа",
		Pass:   false,
		FailAt: "Повтор с тем же ключом",
		Hint:   "прежними `payment_id` и `charge_id`",
		Edits: []scenario.Edit{
			{File: "payments.go", From: origCheckBlock, To: `	if key != "" {
		res, err := s.db.ExecContext(r.Context(),
			` + "`" + `INSERT INTO idempotency_keys (key, status) VALUES ($1, 'processing') ON CONFLICT (key) DO NOTHING` + "`" + `, key,
		)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "db reserve error")
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			writeError(w, http.StatusConflict, "duplicate key")
			return
		}
	}`},
			{File: "payments.go", From: orig503Block, To: release503Block},
			{File: "payments.go", From: origSaveIdem, To: refUpdateIdem},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "200 OK на повтор без прежних payment_id и charge_id",
		Pass:   false,
		FailAt: "Повтор с тем же ключом",
		Hint:   "прежними `payment_id` и `charge_id`",
		Edits: []scenario.Edit{
			{File: "payments.go", From: origCheckBlock, To: `	if key != "" {
		res, err := s.db.ExecContext(r.Context(),
			` + "`" + `INSERT INTO idempotency_keys (key, status) VALUES ($1, 'processing') ON CONFLICT (key) DO NOTHING` + "`" + `, key,
		)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "db reserve error")
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if status, _, ok := s.findIdempotent(r.Context(), key); ok && status == "completed" {
				writeJSON(w, http.StatusOK, map[string]string{"status": "duplicate"})
				return
			}
			writeError(w, http.StatusConflict, "payment in progress")
			return
		}
	}`},
			{File: "payments.go", From: orig503Block, To: release503Block},
			{File: "payments.go", From: origSaveIdem, To: refUpdateIdem},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "не освобождает ключ при 503 от PSP",
		Pass:   false,
		FailAt: "После сбоя шлюза 503",
		Hint:   "освободить ключ",
		Edits: []scenario.Edit{
			{File: "payments.go", From: origCheckBlock, To: reserveBlock("http.StatusConflict")},
			{File: "payments.go", From: origSaveIdem, To: refUpdateIdem},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "проглотил 503 от PSP и вернул 200",
		Pass:   false,
		FailAt: "После сбоя шлюза 503",
		Hint:   "вернуть ошибку клиенту",
		Edits: []scenario.Edit{
			{File: "payments.go", From: origCheckBlock, To: reserveBlock("http.StatusConflict")},
			{File: "payments.go", From: orig503Block, To: `		if pspStatus == http.StatusServiceUnavailable {
			if key != "" {
				_, _ = s.db.ExecContext(context.WithoutCancel(r.Context()), ` + "`" + `DELETE FROM idempotency_keys WHERE key = $1 AND status = 'processing'` + "`" + `, key)
			}
			writeJSON(w, http.StatusOK, map[string]string{"status": "queued"})
			return
		}`},
			{File: "payments.go", From: origSaveIdem, To: refUpdateIdem},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "при 503 перевёл ключ в failed, после восстановления не закрыл в completed",
		Pass:   false,
		FailAt: "После сбоя шлюза 503",
		Hint:   "снова списал деньги",
		Edits: []scenario.Edit{
			{File: "payments.go", From: origCheckBlock, To: `	if key != "" {
		res, err := s.db.ExecContext(r.Context(),
			` + "`" + `INSERT INTO idempotency_keys (key, status) VALUES ($1, 'processing') ON CONFLICT (key) DO NOTHING` + "`" + `, key,
		)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "db reserve error")
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			status, raw, ok := s.findIdempotent(r.Context(), key)
			if ok && status == "completed" && raw != "" {
				writeRawJSON(w, http.StatusOK, raw)
				return
			}
			if !ok || status != "failed" {
				writeError(w, http.StatusConflict, "payment in progress")
				return
			}
		}
	}`},
			{File: "payments.go", From: orig503Block, To: `		if pspStatus == http.StatusServiceUnavailable {
			if key != "" {
				_, _ = s.db.ExecContext(context.WithoutCancel(r.Context()), ` + "`" + `UPDATE idempotency_keys SET status = 'failed' WHERE key = $1 AND status = 'processing'` + "`" + `, key)
			}
			writeError(w, http.StatusServiceUnavailable, "payment gateway unavailable")
			return
		}`},
			{File: "payments.go", From: origSaveIdem, To: `UPDATE idempotency_keys SET status = 'completed', response_json = $2 WHERE key = $1 AND status = 'processing'`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "дедуплицировал только PSP, но начисляет баланс повторно",
		Pass:   false,
		FailAt: "Повтор с тем же ключом",
		Hint:   "баланс счёта в `accounts`",
		Edits: []scenario.Edit{
			{File: "payments.go", From: origCheckBlock, To: `	if key != "" {
		res, err := s.db.ExecContext(r.Context(),
			` + "`" + `INSERT INTO idempotency_keys (key, status) VALUES ($1, 'processing') ON CONFLICT (key) DO NOTHING` + "`" + `, key,
		)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "db reserve error")
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if status, raw, ok := s.findIdempotent(r.Context(), key); ok && status == "completed" && raw != "" {
				_, _ = s.db.ExecContext(r.Context(), ` + "`" + `UPDATE accounts SET balance_cents = balance_cents + $1 WHERE id = $2` + "`" + `, req.AmountCents, req.AccountID)
				writeRawJSON(w, http.StatusOK, raw)
				return
			}
			writeError(w, http.StatusConflict, "payment in progress")
			return
		}
	}`},
			{File: "payments.go", From: orig503Block, To: release503Block},
			{File: "payments.go", From: origSaveIdem, To: refUpdateIdem},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "начислил баланс до PSP без отката при 503",
		Pass:   false,
		FailAt: "После сбоя шлюза 503",
		Hint:   "баланс счёта в `accounts`",
		Edits: append(refEdits("http.StatusConflict"),
			scenario.Edit{
				File: "payments.go",
				From: `	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)`,
				To: `	_, _ = s.db.ExecContext(r.Context(), ` + "`" + `UPDATE accounts SET balance_cents = balance_cents + $1 WHERE id = $2` + "`" + `, req.AmountCents, req.AccountID)
	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)`,
			},
			scenario.Edit{
				File: "payments.go",
				From: `	res, err := tx.ExecContext(r.Context(),
		` + "`" + `UPDATE accounts SET balance_cents = balance_cents + $1, updated_at = now() WHERE id = $2` + "`" + `,
		req.AmountCents, req.AccountID,
	)
	if err != nil {
		log.Printf("update balance failed key=%s account=%d err=%v", key, req.AccountID, err)
		writeError(w, http.StatusInternalServerError, "db balance error")
		return
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		writeError(w, http.StatusNotFound, "account not found")
		return
	}`,
				To: `	// Баланс уже обновили до PSP (при 503 не откатится).`,
			},
		),
		Shell: "svc deploy",
	},
	{
		Name:   "короткий TTL ключей (3 с) в базе",
		Pass:   false,
		FailAt: "переживает перезапуск",
		Hint:   "не с секундным TTL",
		Edits: []scenario.Edit{
			{File: "payments.go", From: origCheckBlock, To: `	if key != "" {
		_, _ = s.db.ExecContext(r.Context(), ` + "`" + `DELETE FROM idempotency_keys WHERE created_at < now() - interval '3 seconds'` + "`" + `)
		res, err := s.db.ExecContext(r.Context(),
			` + "`" + `INSERT INTO idempotency_keys (key, status) VALUES ($1, 'processing') ON CONFLICT (key) DO NOTHING` + "`" + `, key,
		)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "db reserve error")
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if status, raw, ok := s.findIdempotent(r.Context(), key); ok && status == "completed" && raw != "" {
				writeRawJSON(w, http.StatusOK, raw)
				return
			}
			writeError(w, http.StatusConflict, "payment in progress")
			return
		}
	}`},
			{File: "payments.go", From: orig503Block, To: release503Block},
			{File: "payments.go", From: origSaveIdem, To: refUpdateIdem},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "правка только в БД: триггер глушит повторную вставку в payments",
		Pass:   false,
		FailAt: "Одновременные повторы",
		Hint:   "проскакивают мимо проверки",
		Shell:  `psql -U payments -d payments -c "CREATE OR REPLACE FUNCTION skip_dup_payment() RETURNS trigger AS \$\$ BEGIN IF NEW.idempotency_key <> '' AND EXISTS (SELECT 1 FROM payments WHERE idempotency_key = NEW.idempotency_key) THEN RETURN NULL; END IF; RETURN NEW; END; \$\$ LANGUAGE plpgsql; CREATE TRIGGER trg_skip_dup BEFORE INSERT ON payments FOR EACH ROW EXECUTE FUNCTION skip_dup_payment();"`,
	},
}
