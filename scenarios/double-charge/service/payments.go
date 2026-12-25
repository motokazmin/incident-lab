package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
)

type paymentRequest struct {
	AccountID   int64 `json:"account_id"`
	CustomerID  int64 `json:"customer_id"`
	AmountCents int64 `json:"amount_cents"`
}

type paymentResponse struct {
	PaymentID   int64  `json:"payment_id"`
	AccountID   int64  `json:"account_id"`
	CustomerID  int64  `json:"customer_id"`
	AmountCents int64  `json:"amount_cents"`
	ChargeID    string `json:"charge_id"`
	Status      string `json:"status"`
}

type pspChargeReq struct {
	AccountID   int64  `json:"account_id"`
	CustomerID  int64  `json:"customer_id"`
	AmountCents int64  `json:"amount_cents"`
	Reference   string `json:"reference"`
}

type pspChargeResp struct {
	ChargeID string `json:"charge_id"`
	Status   string `json:"status"`
}

// chargePSP списывает средства через legacy платёжный шлюз.
// Шлюз принимает reference только для сверки и НЕ дедуплицирует вызовы сам.
// Ответ 503 от шлюза гарантирует, что списание не произошло и повтор безопасен.
func (s *server) chargePSP(ctx context.Context, req paymentRequest, reference string) (string, int, error) {
	payload, err := json.Marshal(pspChargeReq{
		AccountID:   req.AccountID,
		CustomerID:  req.CustomerID,
		AmountCents: req.AmountCents,
		Reference:   reference,
	})
	if err != nil {
		return "", 0, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, pspURL+"/charge", bytes.NewReader(payload))
	if err != nil {
		return "", 0, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := s.psp.Do(httpReq)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil {
		return "", resp.StatusCode, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode, fmt.Errorf("psp status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out pspChargeResp
	if err := json.Unmarshal(body, &out); err != nil || out.ChargeID == "" {
		return "", resp.StatusCode, fmt.Errorf("invalid psp response")
	}
	return out.ChargeID, resp.StatusCode, nil
}

func (s *server) findIdempotent(ctx context.Context, key string) (status, raw string, ok bool) {
	var respJSON sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT status, response_json FROM idempotency_keys WHERE key = $1`, key,
	).Scan(&status, &respJSON)
	if err != nil {
		return "", "", false
	}
	return status, respJSON.String, true
}

func writeRawJSON(w http.ResponseWriter, status int, raw string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(raw))
}

func (s *server) createPayment(w http.ResponseWriter, r *http.Request) {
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
	defer tx.Rollback()

	var paymentID int64
	err = tx.QueryRowContext(r.Context(),
		`INSERT INTO payments (account_id, customer_id, amount_cents, idempotency_key, charge_id, status)
		 VALUES ($1, $2, $3, $4, $5, 'captured') RETURNING id`,
		req.AccountID, req.CustomerID, req.AmountCents, key, chargeID,
	).Scan(&paymentID)
	if err != nil {
		log.Printf("insert payment failed key=%s err=%v", key, err)
		writeError(w, http.StatusInternalServerError, "db insert error")
		return
	}

	res, err := tx.ExecContext(r.Context(),
		`UPDATE accounts SET balance_cents = balance_cents + $1, updated_at = now() WHERE id = $2`,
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
			`INSERT INTO idempotency_keys (key, status, response_json) VALUES ($1, 'completed', $2) ON CONFLICT (key) DO NOTHING`,
			key, string(raw),
		); err != nil {
			log.Printf("save idempotency key failed key=%s err=%v", key, err)
			writeError(w, http.StatusInternalServerError, "db idempotency error")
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
}
