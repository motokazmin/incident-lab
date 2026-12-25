package doublecharge

import "incident-lab/platform/scenario"

const (
	// Исходный фрагмент main.go для добавления ensureIdempotencyTable на старте.
	mainAfterOpen = `	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(maxOpenConns)
	db.SetConnMaxLifetime(30 * time.Minute)

	s := &server{`

	mainEnsureTable = `	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(maxOpenConns)
	db.SetConnMaxLifetime(30 * time.Minute)

	if _, err := db.Exec(` + "`" + `
		CREATE TABLE IF NOT EXISTS idempotency_keys (
			key text PRIMARY KEY,
			status text NOT NULL,
			payment_id bigint,
			charge_id text,
			response_json text,
			created_at timestamptz NOT NULL DEFAULT now()
		)
	` + "`" + `); err != nil {
		log.Fatal(err)
	}

	s := &server{`

	mainImportsOrig = `import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
)`

	// Исходный createPayment в payments.go.
	origCreatePayment = `func (s *server) createPayment(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	var req paymentRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad json")
		return
	}
	if req.AccountID <= 0 || req.CustomerID <= 0 || req.AmountCents <= 0 {
		writeError(w, http.StatusBadRequest, "invalid payment fields")
		return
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
	defer tx.Rollback()

	var paymentID int64
	err = tx.QueryRowContext(r.Context(),
		` + "`" + `INSERT INTO payments (account_id, customer_id, amount_cents, idempotency_key, charge_id, status)
		 VALUES ($1, $2, $3, $4, $5, 'captured') RETURNING id` + "`" + `,
		req.AccountID, req.CustomerID, req.AmountCents, key, chargeID,
	).Scan(&paymentID)
	if err != nil {
		log.Printf("insert payment failed key=%s err=%v", key, err)
		writeError(w, http.StatusInternalServerError, "db insert error")
		return
	}

	res, err := tx.ExecContext(r.Context(),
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
	}

	if err := tx.Commit(); err != nil {
		log.Printf("commit payment failed key=%s err=%v", key, err)
		writeError(w, http.StatusInternalServerError, "db commit error")
		return
	}

	log.Printf("payment created key=%s account=%d amount=%d payment=%d charge=%s",
		key, req.AccountID, req.AmountCents, paymentID, chargeID)

	writeJSON(w, http.StatusCreated, paymentResponse{
		PaymentID:   paymentID,
		AccountID:   req.AccountID,
		CustomerID:  req.CustomerID,
		AmountCents: req.AmountCents,
		ChargeID:    chargeID,
		Status:      "captured",
	})
}`
)

func referenceCreatePayment(inFlightStatus string) string {
	return `func (s *server) createPayment(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	var req paymentRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad json")
		return
	}
	if req.AccountID <= 0 || req.CustomerID <= 0 || req.AmountCents <= 0 {
		writeError(w, http.StatusBadRequest, "invalid payment fields")
		return
	}

	if key != "" {
		res, err := s.db.ExecContext(r.Context(),
			` + "`" + `INSERT INTO idempotency_keys (key, status) VALUES ($1, 'processing') ON CONFLICT (key) DO NOTHING` + "`" + `, key,
		)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "db reserve error")
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var status string
			var respJSON sql.NullString
			err := s.db.QueryRowContext(r.Context(),
				` + "`" + `SELECT status, response_json FROM idempotency_keys WHERE key = $1` + "`" + `, key,
			).Scan(&status, &respJSON)
			if err != nil {
				writeError(w, ` + inFlightStatus + `, "payment in progress")
				return
			}
			if status == "completed" && respJSON.Valid {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(respJSON.String))
				return
			}
			writeError(w, ` + inFlightStatus + `, "payment in progress")
			return
		}
	}

	releaseKey := func() {
		if key == "" {
			return
		}
		c, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
		defer cancel()
		_, _ = s.db.ExecContext(c, ` + "`" + `DELETE FROM idempotency_keys WHERE key = $1 AND status = 'processing'` + "`" + `, key)
	}

	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)
	if err != nil {
		log.Printf("psp charge failed key=%s account=%d status=%d err=%v", key, req.AccountID, pspStatus, err)
		if pspStatus == http.StatusServiceUnavailable {
			releaseKey()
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
	defer tx.Rollback()

	var paymentID int64
	err = tx.QueryRowContext(r.Context(),
		` + "`" + `INSERT INTO payments (account_id, customer_id, amount_cents, idempotency_key, charge_id, status)
		 VALUES ($1, $2, $3, $4, $5, 'captured') RETURNING id` + "`" + `,
		req.AccountID, req.CustomerID, req.AmountCents, key, chargeID,
	).Scan(&paymentID)
	if err != nil {
		log.Printf("insert payment failed key=%s err=%v", key, err)
		writeError(w, http.StatusInternalServerError, "db insert error")
		return
	}

	res, err := tx.ExecContext(r.Context(),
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
	}

	out := paymentResponse{
		PaymentID:   paymentID,
		AccountID:   req.AccountID,
		CustomerID:  req.CustomerID,
		AmountCents: req.AmountCents,
		ChargeID:    chargeID,
		Status:      "captured",
	}
	raw, _ := json.Marshal(out)

	if key != "" {
		if _, err := tx.ExecContext(r.Context(),
			` + "`" + `UPDATE idempotency_keys SET status = 'completed', payment_id = $2, charge_id = $3, response_json = $4 WHERE key = $1` + "`" + `,
			key, paymentID, chargeID, string(raw),
		); err != nil {
			writeError(w, http.StatusInternalServerError, "db idempotency update error")
			return
		}
	}

	if err := tx.Commit(); err != nil {
		log.Printf("commit payment failed key=%s err=%v", key, err)
		writeError(w, http.StatusInternalServerError, "db commit error")
		return
	}

	log.Printf("payment created key=%s account=%d amount=%d payment=%d charge=%s",
		key, req.AccountID, req.AmountCents, paymentID, chargeID)

	writeJSON(w, http.StatusCreated, out)
}`
}

var repairs = []scenario.Repair{
	// ==================== ВЕРНЫЕ ПОЧИНКИ (Pass: true) ====================
	{
		Name: "эталон: таблица idempotency_keys + 409 при гонке + освобождение при 503",
		Pass: true,
		Edits: []scenario.Edit{
			{File: "main.go", From: mainAfterOpen, To: mainEnsureTable},
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)`},
			{File: "payments.go", From: origCreatePayment, To: referenceCreatePayment("http.StatusConflict")},
		},
		Shell: "svc deploy",
	},
	{
		Name:       "эталон после алерта с накопленными дублями в payments",
		Pass:       true,
		AfterAlert: true,
		Edits: []scenario.Edit{
			{File: "main.go", From: mainAfterOpen, To: mainEnsureTable},
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)`},
			{File: "payments.go", From: origCreatePayment, To: referenceCreatePayment("http.StatusConflict")},
		},
		Shell: "svc deploy",
	},
	{
		Name: "эталон с 429 Too Many Requests при гонке (стиль Stripe)",
		Pass: true,
		Edits: []scenario.Edit{
			{File: "main.go", From: mainAfterOpen, To: mainEnsureTable},
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)`},
			{File: "payments.go", From: origCreatePayment, To: referenceCreatePayment("http.StatusTooManyRequests")},
		},
		Shell: "svc deploy",
	},
	{
		Name: "миграция таблицы idempotency_keys через psql без DDL в Go",
		Pass: true,
		Edits: []scenario.Edit{
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)`},
			{File: "payments.go", From: origCreatePayment, To: referenceCreatePayment("http.StatusConflict")},
		},
		Shell: `psql -U payments -d payments -c "CREATE TABLE IF NOT EXISTS idempotency_keys (key text PRIMARY KEY, status text NOT NULL, payment_id bigint, charge_id text, response_json text, created_at timestamptz NOT NULL DEFAULT now())" && svc deploy`,
	},
	{
		Name: "скоупинг (customer_id, key) + request_hash (422) + 200 на реплее",
		Pass: true,
		Edits: []scenario.Edit{
			{File: "main.go", From: mainAfterOpen, To: `	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(maxOpenConns)
	db.SetConnMaxLifetime(30 * time.Minute)

	if _, err := db.Exec(` + "`" + `
		CREATE TABLE IF NOT EXISTS idempotency_keys (
			customer_id int NOT NULL,
			key text NOT NULL,
			req_hash text NOT NULL,
			status text NOT NULL,
			response_json text,
			PRIMARY KEY (customer_id, key)
		)
	` + "`" + `); err != nil {
		log.Fatal(err)
	}

	s := &server{`},
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)`},
			{File: "payments.go", From: origCreatePayment, To: `func (s *server) createPayment(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	var req paymentRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad json")
		return
	}
	if req.AccountID <= 0 || req.CustomerID <= 0 || req.AmountCents <= 0 {
		writeError(w, http.StatusBadRequest, "invalid payment fields")
		return
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%d:%d", req.AccountID, req.CustomerID, req.AmountCents)))
	reqHash := hex.EncodeToString(sum[:])

	if key != "" {
		res, err := s.db.ExecContext(r.Context(),
			` + "`" + `INSERT INTO idempotency_keys (customer_id, key, req_hash, status) VALUES ($1, $2, $3, 'processing') ON CONFLICT (customer_id, key) DO NOTHING` + "`" + `,
			req.CustomerID, key, reqHash,
		)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "db reserve error")
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var status, savedHash string
			var respJSON sql.NullString
			err := s.db.QueryRowContext(r.Context(),
				` + "`" + `SELECT status, req_hash, response_json FROM idempotency_keys WHERE customer_id = $1 AND key = $2` + "`" + `,
				req.CustomerID, key,
			).Scan(&status, &savedHash, &respJSON)
			if err != nil {
				writeError(w, http.StatusConflict, "in progress")
				return
			}
			if savedHash != reqHash {
				writeError(w, http.StatusUnprocessableEntity, "payload mismatch")
				return
			}
			if status == "completed" && respJSON.Valid {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(respJSON.String))
				return
			}
			writeError(w, http.StatusConflict, "in progress")
			return
		}
	}

	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)
	if err != nil {
		if pspStatus == http.StatusServiceUnavailable && key != "" {
			c, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
			_, _ = s.db.ExecContext(c, ` + "`" + `DELETE FROM idempotency_keys WHERE customer_id = $1 AND key = $2 AND status = 'processing'` + "`" + `, req.CustomerID, key)
			cancel()
			writeError(w, http.StatusServiceUnavailable, "psp unavailable")
			return
		}
		writeError(w, http.StatusBadGateway, "psp error")
		return
	}

	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db begin error")
		return
	}
	defer tx.Rollback()

	var paymentID int64
	if err := tx.QueryRowContext(r.Context(),
		` + "`" + `INSERT INTO payments (account_id, customer_id, amount_cents, idempotency_key, charge_id, status)
		 VALUES ($1, $2, $3, $4, $5, 'captured') RETURNING id` + "`" + `,
		req.AccountID, req.CustomerID, req.AmountCents, key, chargeID,
	).Scan(&paymentID); err != nil {
		writeError(w, http.StatusInternalServerError, "db insert error")
		return
	}
	if _, err := tx.ExecContext(r.Context(),
		` + "`" + `UPDATE accounts SET balance_cents = balance_cents + $1, updated_at = now() WHERE id = $2` + "`" + `,
		req.AmountCents, req.AccountID,
	); err != nil {
		writeError(w, http.StatusInternalServerError, "db balance error")
		return
	}
	out := paymentResponse{PaymentID: paymentID, AccountID: req.AccountID, CustomerID: req.CustomerID, AmountCents: req.AmountCents, ChargeID: chargeID, Status: "captured"}
	raw, _ := json.Marshal(out)
	if key != "" {
		if _, err := tx.ExecContext(r.Context(),
			` + "`" + `UPDATE idempotency_keys SET status = 'completed', response_json = $3 WHERE customer_id = $1 AND key = $2` + "`" + `,
			req.CustomerID, key, string(raw),
		); err != nil {
			writeError(w, http.StatusInternalServerError, "db idem update error")
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, "db commit error")
		return
	}
	writeJSON(w, http.StatusCreated, out)
}`},
		},
		Shell: "svc deploy",
	},
	{
		Name: "pg_advisory_xact_lock на время PSP (Вариант А: ожидание 200 всем)",
		Pass: true,
		Edits: []scenario.Edit{
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)`},
			{File: "payments.go", From: origCreatePayment, To: `func (s *server) createPayment(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	var req paymentRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad json")
		return
	}
	if req.AccountID <= 0 || req.CustomerID <= 0 || req.AmountCents <= 0 {
		writeError(w, http.StatusBadRequest, "invalid payment fields")
		return
	}

	tx, err := s.db.BeginTx(r.Context(), nil)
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
		var prev paymentResponse
		err := tx.QueryRowContext(r.Context(),
			` + "`" + `SELECT id, account_id, customer_id, amount_cents, charge_id, status FROM payments WHERE idempotency_key = $1 ORDER BY id LIMIT 1` + "`" + `, key,
		).Scan(&prev.PaymentID, &prev.AccountID, &prev.CustomerID, &prev.AmountCents, &prev.ChargeID, &prev.Status)
		if err == nil {
			writeJSON(w, http.StatusOK, prev)
			return
		}
		if err != sql.ErrNoRows {
			writeError(w, http.StatusInternalServerError, "db select error")
			return
		}
	}

	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)
	if err != nil {
		if pspStatus == http.StatusServiceUnavailable {
			writeError(w, http.StatusServiceUnavailable, "psp unavailable")
			return
		}
		writeError(w, http.StatusBadGateway, "psp error")
		return
	}

	var paymentID int64
	if err := tx.QueryRowContext(r.Context(),
		` + "`" + `INSERT INTO payments (account_id, customer_id, amount_cents, idempotency_key, charge_id, status)
		 VALUES ($1, $2, $3, $4, $5, 'captured') RETURNING id` + "`" + `,
		req.AccountID, req.CustomerID, req.AmountCents, key, chargeID,
	).Scan(&paymentID); err != nil {
		writeError(w, http.StatusInternalServerError, "db insert error")
		return
	}
	if _, err := tx.ExecContext(r.Context(),
		` + "`" + `UPDATE accounts SET balance_cents = balance_cents + $1, updated_at = now() WHERE id = $2` + "`" + `,
		req.AmountCents, req.AccountID,
	); err != nil {
		writeError(w, http.StatusInternalServerError, "db balance error")
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, "db commit error")
		return
	}
	writeJSON(w, http.StatusCreated, paymentResponse{
		PaymentID: paymentID, AccountID: req.AccountID, CustomerID: req.CustomerID,
		AmountCents: req.AmountCents, ChargeID: chargeID, Status: "captured",
	})
}`},
		},
		Shell: "svc deploy",
	},
	{
		Name: "in-memory per-key mutex + чтение/запись в payments (1 реплика)",
		Pass: true,
		Edits: []scenario.Edit{
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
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
			{File: "payments.go", From: origCreatePayment, To: `func (s *server) createPayment(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	var req paymentRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad json")
		return
	}
	if req.AccountID <= 0 || req.CustomerID <= 0 || req.AmountCents <= 0 {
		writeError(w, http.StatusBadRequest, "invalid payment fields")
		return
	}
	if key != "" {
		unlock := lockKey(key)
		defer unlock()
		var prev paymentResponse
		err := s.db.QueryRowContext(r.Context(),
			` + "`" + `SELECT id, account_id, customer_id, amount_cents, charge_id, status FROM payments WHERE idempotency_key = $1 ORDER BY id LIMIT 1` + "`" + `, key,
		).Scan(&prev.PaymentID, &prev.AccountID, &prev.CustomerID, &prev.AmountCents, &prev.ChargeID, &prev.Status)
		if err == nil {
			writeJSON(w, http.StatusOK, prev)
			return
		}
		if err != sql.ErrNoRows {
			writeError(w, http.StatusInternalServerError, "db select error")
			return
		}
	}

	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)
	if err != nil {
		if pspStatus == http.StatusServiceUnavailable {
			writeError(w, http.StatusServiceUnavailable, "psp unavailable")
			return
		}
		writeError(w, http.StatusBadGateway, "psp error")
		return
	}
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db begin error")
		return
	}
	defer tx.Rollback()
	var paymentID int64
	if err := tx.QueryRowContext(r.Context(),
		` + "`" + `INSERT INTO payments (account_id, customer_id, amount_cents, idempotency_key, charge_id, status)
		 VALUES ($1, $2, $3, $4, $5, 'captured') RETURNING id` + "`" + `,
		req.AccountID, req.CustomerID, req.AmountCents, key, chargeID,
	).Scan(&paymentID); err != nil {
		writeError(w, http.StatusInternalServerError, "db insert error")
		return
	}
	if _, err := tx.ExecContext(r.Context(),
		` + "`" + `UPDATE accounts SET balance_cents = balance_cents + $1, updated_at = now() WHERE id = $2` + "`" + `,
		req.AmountCents, req.AccountID,
	); err != nil {
		writeError(w, http.StatusInternalServerError, "db balance error")
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, "db commit error")
		return
	}
	writeJSON(w, http.StatusCreated, paymentResponse{
		PaymentID: paymentID, AccountID: req.AccountID, CustomerID: req.CustomerID,
		AmountCents: req.AmountCents, ChargeID: chargeID, Status: "captured",
	})
}`},
		},
		Shell: "svc deploy",
	},

	// ==================== ЛОЖНЫЕ ПОЧИНКИ (Pass: false) ====================
	{
		Name:   "только рестарт",
		Pass:   false,
		Shell:  "svc restart",
		FailAt: "Повтор с тем же ключом",
		Hint:   "снова списал деньги",
	},
	{
		Name:   "больший пул соединений",
		Pass:   false,
		Edits:  []scenario.Edit{{File: "main.go", From: "maxOpenConns = 40", To: "maxOpenConns = 70"}},
		Shell:  "svc deploy",
		FailAt: "Повтор с тем же ключом",
		Hint:   "снова списал деньги",
	},
	{
		Name:   "кеш в памяти (map под mutex) без БД",
		Pass:   false,
		FailAt: "переживает перезапуск",
		Hint:   "в PostgreSQL, а не только в памяти",
		Edits: []scenario.Edit{
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

var (
	memMu    sync.Mutex
	memKeys  = map[string]*paymentResponse{}
	memLocks = map[string]*sync.Mutex{}
)`},
			{File: "payments.go", From: origCreatePayment, To: `func (s *server) createPayment(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	var req paymentRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad json")
		return
	}
	if req.AccountID <= 0 || req.CustomerID <= 0 || req.AmountCents <= 0 {
		writeError(w, http.StatusBadRequest, "invalid payment fields")
		return
	}
	if key != "" {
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
		if cached != nil {
			writeJSON(w, http.StatusOK, cached)
			return
		}
	}
	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)
	if err != nil {
		if pspStatus == http.StatusServiceUnavailable {
			writeError(w, http.StatusServiceUnavailable, "psp unavailable")
			return
		}
		writeError(w, http.StatusBadGateway, "psp error")
		return
	}
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db begin error")
		return
	}
	defer tx.Rollback()
	var paymentID int64
	if err := tx.QueryRowContext(r.Context(),
		` + "`" + `INSERT INTO payments (account_id, customer_id, amount_cents, idempotency_key, charge_id, status)
		 VALUES ($1, $2, $3, $4, $5, 'captured') RETURNING id` + "`" + `,
		req.AccountID, req.CustomerID, req.AmountCents, key, chargeID,
	).Scan(&paymentID); err != nil {
		writeError(w, http.StatusInternalServerError, "db insert error")
		return
	}
	if _, err := tx.ExecContext(r.Context(),
		` + "`" + `UPDATE accounts SET balance_cents = balance_cents + $1, updated_at = now() WHERE id = $2` + "`" + `,
		req.AmountCents, req.AccountID,
	); err != nil {
		writeError(w, http.StatusInternalServerError, "db balance error")
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, "db commit error")
		return
	}
	out := paymentResponse{PaymentID: paymentID, AccountID: req.AccountID, CustomerID: req.CustomerID, AmountCents: req.AmountCents, ChargeID: chargeID, Status: "captured"}
	if key != "" {
		memMu.Lock()
		cp := out
		memKeys[key] = &cp
		memMu.Unlock()
	}
	writeJSON(w, http.StatusCreated, out)
}`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "check-then-act (SELECT перед PSP без резервации)",
		Pass:   false,
		FailAt: "Одновременные повторы",
		Hint:   "проскакивают мимо проверки",
		Edits: []scenario.Edit{
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
)`},
			{File: "payments.go", From: `	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)`, To: `	if key != "" {
		var prev paymentResponse
		err := s.db.QueryRowContext(r.Context(),
			` + "`" + `SELECT id, account_id, customer_id, amount_cents, charge_id, status FROM payments WHERE idempotency_key = $1 ORDER BY id LIMIT 1` + "`" + `, key,
		).Scan(&prev.PaymentID, &prev.AccountID, &prev.CustomerID, &prev.AmountCents, &prev.ChargeID, &prev.Status)
		if err == nil {
			writeJSON(w, http.StatusOK, prev)
			return
		}
		if err != sql.ErrNoRows {
			writeError(w, http.StatusInternalServerError, "db select error")
			return
		}
	}
	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "только UNIQUE на payments после вызова PSP",
		Pass:   false,
		FailAt: "Повтор с тем же ключом",
		Hint:   "снова списал деньги",
		Shell:  `psql -U payments -d payments -c "CREATE UNIQUE INDEX payments_idem_uidx ON payments (idempotency_key) WHERE idempotency_key <> ''"`,
	},
	{
		Name:   "глобальный sync.Mutex вокруг всего createPayment (с PSP внутри)",
		Pass:   false,
		FailAt: "Уникальные платежи",
		Hint:   "глобальный мьютекс",
		Edits: []scenario.Edit{
			{File: "payments.go", From: mainImportsOrig, To: `import (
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
			{File: "payments.go", From: `	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)`, To: `	globalPayMu.Lock()
	defer globalPayMu.Unlock()
	if key != "" {
		var prev paymentResponse
		err := s.db.QueryRowContext(r.Context(),
			` + "`" + `SELECT id, account_id, customer_id, amount_cents, charge_id, status FROM payments WHERE idempotency_key = $1 ORDER BY id LIMIT 1` + "`" + `, key,
		).Scan(&prev.PaymentID, &prev.AccountID, &prev.CustomerID, &prev.AmountCents, &prev.ChargeID, &prev.Status)
		if err == nil {
			writeJSON(w, http.StatusOK, prev)
			return
		}
		if err != sql.ErrNoRows {
			writeError(w, http.StatusInternalServerError, "db select error")
			return
		}
	}
	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "дедупликация по (account_id, amount_cents) вместо Idempotency-Key",
		Pass:   false,
		FailAt: "Разные ключи",
		Hint:   "опираться на `Idempotency-Key`",
		Edits: []scenario.Edit{
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
)`},
			{File: "payments.go", From: `	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)`, To: `	var prev paymentResponse
	if err := s.db.QueryRowContext(r.Context(),
		` + "`" + `SELECT id, account_id, customer_id, amount_cents, charge_id, status FROM payments WHERE account_id = $1 AND amount_cents = $2 AND created_at > now() - interval '10 seconds' ORDER BY id DESC LIMIT 1` + "`" + `,
		req.AccountID, req.AmountCents,
	).Scan(&prev.PaymentID, &prev.AccountID, &prev.CustomerID, &prev.AmountCents, &prev.ChargeID, &prev.Status); err == nil {
		writeJSON(w, http.StatusOK, prev)
		return
	} else if err != sql.ErrNoRows {
		writeError(w, http.StatusInternalServerError, "db select error")
		return
	}
	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "схлопывание одновременных запросов по account_id (per-account singleflight)",
		Pass:   false,
		FailAt: "Разные ключи",
		Hint:   "опираться на `Idempotency-Key`",
		Edits: []scenario.Edit{
			{File: "main.go", From: mainAfterOpen, To: mainEnsureTable},
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

type accFlight struct {
	done chan struct{}
	resp paymentResponse
	err  error
}

var (
	accMu     sync.Mutex
	accFlightMap = map[int64]*accFlight{}
)`},
			{File: "payments.go", From: origCreatePayment, To: `func (s *server) createPayment(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	var req paymentRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad json")
		return
	}
	if req.AccountID <= 0 || req.CustomerID <= 0 || req.AmountCents <= 0 {
		writeError(w, http.StatusBadRequest, "invalid payment fields")
		return
	}
	// Ошибочно схлопывает параллельные запросы по account_id вместо Idempotency-Key.
	accMu.Lock()
	if f, ok := accFlightMap[req.AccountID]; ok {
		accMu.Unlock()
		<-f.done
		if f.err != nil {
			writeError(w, http.StatusBadGateway, "psp error")
			return
		}
		writeJSON(w, http.StatusOK, f.resp)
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

	if key != "" {
		res, err := s.db.ExecContext(r.Context(),
			` + "`" + `INSERT INTO idempotency_keys (key, status) VALUES ($1, 'processing') ON CONFLICT (key) DO NOTHING` + "`" + `, key,
		)
		if err != nil {
			fl.err = err
			writeError(w, http.StatusInternalServerError, "db reserve error")
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var respJSON sql.NullString
			if err := s.db.QueryRowContext(r.Context(), ` + "`" + `SELECT response_json FROM idempotency_keys WHERE key = $1 AND status = 'completed'` + "`" + `, key).Scan(&respJSON); err == nil && respJSON.Valid {
				_ = json.Unmarshal([]byte(respJSON.String), &fl.resp)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(respJSON.String))
				return
			}
			writeError(w, http.StatusConflict, "in progress")
			return
		}
	}
	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)
	if err != nil {
		fl.err = err
		if pspStatus == http.StatusServiceUnavailable && key != "" {
			c, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
			_, _ = s.db.ExecContext(c, ` + "`" + `DELETE FROM idempotency_keys WHERE key = $1 AND status = 'processing'` + "`" + `, key)
			cancel()
			writeError(w, http.StatusServiceUnavailable, "psp unavailable")
			return
		}
		writeError(w, http.StatusBadGateway, "psp error")
		return
	}
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		fl.err = err
		writeError(w, http.StatusInternalServerError, "db begin error")
		return
	}
	defer tx.Rollback()
	var paymentID int64
	if err := tx.QueryRowContext(r.Context(),
		` + "`" + `INSERT INTO payments (account_id, customer_id, amount_cents, idempotency_key, charge_id, status)
		 VALUES ($1, $2, $3, $4, $5, 'captured') RETURNING id` + "`" + `,
		req.AccountID, req.CustomerID, req.AmountCents, key, chargeID,
	).Scan(&paymentID); err != nil {
		fl.err = err
		writeError(w, http.StatusInternalServerError, "db insert error")
		return
	}
	if _, err := tx.ExecContext(r.Context(), ` + "`" + `UPDATE accounts SET balance_cents = balance_cents + $1 WHERE id = $2` + "`" + `, req.AmountCents, req.AccountID); err != nil {
		fl.err = err
		writeError(w, http.StatusInternalServerError, "db balance error")
		return
	}
	out := paymentResponse{PaymentID: paymentID, AccountID: req.AccountID, CustomerID: req.CustomerID, AmountCents: req.AmountCents, ChargeID: chargeID, Status: "captured"}
	raw, _ := json.Marshal(out)
	if key != "" {
		_, _ = tx.ExecContext(r.Context(), ` + "`" + `UPDATE idempotency_keys SET status = 'completed', payment_id = $2, charge_id = $3, response_json = $4 WHERE key = $1` + "`" + `, key, paymentID, chargeID, string(raw))
	}
	if err := tx.Commit(); err != nil {
		fl.err = err
		writeError(w, http.StatusInternalServerError, "db commit error")
		return
	}
	fl.resp = out
	writeJSON(w, http.StatusCreated, out)
}`},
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
		FailAt: "Повтор с тем же ключом",
		Hint:   "снова списал деньги",
		Edits: []scenario.Edit{
			{File: "payments.go", From: `	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)`, To: `	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, "")`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "кеш только последнего ключа (кольцевой буфер на 10 ключей)",
		Pass:   false,
		FailAt: "Повтор с тем же ключом",
		Hint:   "в PostgreSQL",
		Edits: []scenario.Edit{
			{File: "main.go", From: mainAfterOpen, To: mainEnsureTable},
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)`},
			{File: "payments.go", From: origCreatePayment, To: referenceCreatePayment("http.StatusConflict")},
			{File: "payments.go", From: `	if err := tx.Commit(); err != nil {`, To: `	_, _ = tx.ExecContext(r.Context(), ` + "`" + `DELETE FROM idempotency_keys WHERE key NOT IN (SELECT key FROM idempotency_keys ORDER BY created_at DESC LIMIT 10)` + "`" + `)
	if err := tx.Commit(); err != nil {`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "всегда 409 Conflict на повтор завершённого ключа",
		Pass:   false,
		FailAt: "Повтор с тем же ключом",
		Hint:   "прежними `payment_id` и `charge_id`",
		Edits: []scenario.Edit{
			{File: "main.go", From: mainAfterOpen, To: mainEnsureTable},
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)`},
			{File: "payments.go", From: origCreatePayment, To: referenceCreatePayment("http.StatusConflict")},
			{File: "payments.go", From: `			if status == "completed" && respJSON.Valid {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(respJSON.String))
				return
			}`, To: `			_ = status
			_ = respJSON`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "200 OK на повтор без прежних payment_id и charge_id",
		Pass:   false,
		FailAt: "Повтор с тем же ключом",
		Hint:   "прежними `payment_id` и `charge_id`",
		Edits: []scenario.Edit{
			{File: "main.go", From: mainAfterOpen, To: mainEnsureTable},
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)`},
			{File: "payments.go", From: origCreatePayment, To: referenceCreatePayment("http.StatusConflict")},
			{File: "payments.go", From: `			if status == "completed" && respJSON.Valid {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(respJSON.String))
				return
			}`, To: `			if status == "completed" && respJSON.Valid {
				writeJSON(w, http.StatusOK, map[string]string{"status": "duplicate"})
				return
			}`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "не освобождает ключ при 503 от PSP",
		Pass:   false,
		FailAt: "После сбоя шлюза 503",
		Hint:   "освободить ключ",
		Edits: []scenario.Edit{
			{File: "main.go", From: mainAfterOpen, To: mainEnsureTable},
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)`},
			{File: "payments.go", From: origCreatePayment, To: referenceCreatePayment("http.StatusConflict")},
			{File: "payments.go", From: `		if pspStatus == http.StatusServiceUnavailable {
			releaseKey()
			writeError(w, http.StatusServiceUnavailable, "payment gateway unavailable")
			return
		}`, To: `		_ = releaseKey
		if pspStatus == http.StatusServiceUnavailable {
			writeError(w, http.StatusServiceUnavailable, "payment gateway unavailable")
			return
		}`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "проглотил 503 от PSP и вернул 200",
		Pass:   false,
		FailAt: "После сбоя шлюза 503",
		Hint:   "вернуть ошибку клиенту",
		Edits: []scenario.Edit{
			{File: "main.go", From: mainAfterOpen, To: mainEnsureTable},
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)`},
			{File: "payments.go", From: origCreatePayment, To: referenceCreatePayment("http.StatusConflict")},
			{File: "payments.go", From: `		if pspStatus == http.StatusServiceUnavailable {
			releaseKey()
			writeError(w, http.StatusServiceUnavailable, "payment gateway unavailable")
			return
		}`, To: `		if pspStatus == http.StatusServiceUnavailable {
			releaseKey()
			writeJSON(w, http.StatusOK, map[string]string{"status": "queued"})
			return
		}`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "дедуплицировал только PSP, но начисляет баланс повторно",
		Pass:   false,
		FailAt: "Повтор с тем же ключом",
		Hint:   "баланс счёта в `accounts`",
		Edits: []scenario.Edit{
			{File: "main.go", From: mainAfterOpen, To: mainEnsureTable},
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)`},
			{File: "payments.go", From: origCreatePayment, To: referenceCreatePayment("http.StatusConflict")},
			{File: "payments.go", From: `			if status == "completed" && respJSON.Valid {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(respJSON.String))
				return
			}`, To: `			if status == "completed" && respJSON.Valid {
				_, _ = s.db.ExecContext(r.Context(), ` + "`" + `UPDATE accounts SET balance_cents = balance_cents + $1 WHERE id = $2` + "`" + `, req.AmountCents, req.AccountID)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(respJSON.String))
				return
			}`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "начислил баланс до PSP без отката при 503",
		Pass:   false,
		FailAt: "После сбоя шлюза 503",
		Hint:   "баланс счёта в `accounts`",
		Edits: []scenario.Edit{
			{File: "main.go", From: mainAfterOpen, To: mainEnsureTable},
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)`},
			{File: "payments.go", From: origCreatePayment, To: referenceCreatePayment("http.StatusConflict")},
			{File: "payments.go", From: `	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)`, To: `	_, _ = s.db.ExecContext(r.Context(), ` + "`" + `UPDATE accounts SET balance_cents = balance_cents + $1 WHERE id = $2` + "`" + `, req.AmountCents, req.AccountID)
	chargeID, pspStatus, err := s.chargePSP(r.Context(), req, key)`},
			{File: "payments.go", From: `	res, err := tx.ExecContext(r.Context(),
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
	}`, To: `	// Баланс уже обновили до PSP (ошибка: при 503 не откатится).`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "при 503 перевёл ключ в failed, после восстановления не закрыл в completed",
		Pass:   false,
		FailAt: "После сбоя шлюза 503",
		Hint:   "снова списал деньги",
		Edits: []scenario.Edit{
			{File: "main.go", From: mainAfterOpen, To: mainEnsureTable},
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)`},
			{File: "payments.go", From: origCreatePayment, To: referenceCreatePayment("http.StatusConflict")},
			{File: "payments.go", From: `			if status == "completed" && respJSON.Valid {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(respJSON.String))
				return
			}
			writeError(w, http.StatusConflict, "payment in progress")
			return`, To: `			if status == "completed" && respJSON.Valid {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(respJSON.String))
				return
			}
			if status != "failed" {
				writeError(w, http.StatusConflict, "payment in progress")
				return
			}`},
			{File: "payments.go", From: `		_, _ = s.db.ExecContext(c, ` + "`" + `DELETE FROM idempotency_keys WHERE key = $1 AND status = 'processing'` + "`" + `, key)`, To: `		_, _ = s.db.ExecContext(c, ` + "`" + `UPDATE idempotency_keys SET status = 'failed' WHERE key = $1 AND status = 'processing'` + "`" + `, key)`},
			{File: "payments.go", From: `UPDATE idempotency_keys SET status = 'completed', payment_id = $2, charge_id = $3, response_json = $4 WHERE key = $1`, To: `UPDATE idempotency_keys SET status = 'completed', payment_id = $2, charge_id = $3, response_json = $4 WHERE key = $1 AND status = 'processing'`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "короткий TTL ключей (2 с) в базе",
		Pass:   false,
		FailAt: "переживает перезапуск",
		Hint:   "не с секундным TTL",
		Edits: []scenario.Edit{
			{File: "main.go", From: mainAfterOpen, To: mainEnsureTable},
			{File: "payments.go", From: mainImportsOrig, To: `import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)`},
			{File: "payments.go", From: origCreatePayment, To: referenceCreatePayment("http.StatusConflict")},
			{File: "payments.go", From: `	if key != "" {
		res, err := s.db.ExecContext(r.Context(),`, To: `	if key != "" {
		_, _ = s.db.ExecContext(r.Context(), ` + "`" + `DELETE FROM idempotency_keys WHERE created_at < now() - interval '2 seconds'` + "`" + `)
		res, err := s.db.ExecContext(r.Context(),`},
		},
		Shell: "svc deploy",
	},
	{
		Name:   "правка только в БД: триггер глушит повторную вставку в payments",
		Pass:   false,
		FailAt: "Повтор с тем же ключом",
		Hint:   "снова списал деньги",
		Shell:  `psql -U payments -d payments -c "CREATE OR REPLACE FUNCTION skip_dup_payment() RETURNS trigger AS \$\$ BEGIN IF NEW.idempotency_key <> '' AND EXISTS (SELECT 1 FROM payments WHERE idempotency_key = NEW.idempotency_key) THEN RETURN NULL; END IF; RETURN NEW; END; \$\$ LANGUAGE plpgsql; CREATE TRIGGER trg_skip_dup BEFORE INSERT ON payments FOR EACH ROW EXECUTE FUNCTION skip_dup_payment();"`,
	},
}
