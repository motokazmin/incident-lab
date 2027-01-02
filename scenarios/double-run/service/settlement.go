package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"time"

	"github.com/lib/pq"
)

type unsettledOrder struct {
	id          int64
	sellerID    int
	amountCents int64
}

type sellerBatch struct {
	sellerID    int
	orderIDs    []int64
	amountCents int64
}

type transferRequest struct {
	InstanceID  string  `json:"instance_id"`
	SellerID    int     `json:"seller_id"`
	OrderIDs    []int64 `json:"order_ids"`
	AmountCents int64   `json:"amount_cents"`
}

// startScheduler запускает периодический расчёт выплат на границах интервала,
// как cron в продакшене (на учебном стенде период сжат до 3 секунд).
func (s *Server) startScheduler(ctx context.Context) {
	for {
		next := time.Now().Truncate(s.interval).Add(s.interval)
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if err := s.runSettlement(ctx); err != nil && ctx.Err() == nil {
			log.Printf("instance=%s settlement error: %v", s.instanceID, err)
		}
	}
}

// runSettlement собирает невыплаченные заказы, переводит суммы продавцам через банк
// и фиксирует расчётный цикл в PostgreSQL.
func (s *Server) runSettlement(ctx context.Context) error {
	// Защита от наложения запусков внутри одного процесса.
	if !s.settleMu.TryLock() {
		return nil
	}
	defer s.settleMu.Unlock()

	started := time.Now()
	orders, err := s.loadUnsettledOrders(ctx)
	if err != nil {
		return fmt.Errorf("load orders: %w", err)
	}
	if len(orders) == 0 {
		return nil
	}

	batches := groupBySeller(orders)
	var totalCents int64
	for _, b := range batches {
		totalCents += b.amountCents
	}
	log.Printf("instance=%s settlement start orders=%d sellers=%d total=%d",
		s.instanceID, len(orders), len(batches), totalCents)

	for _, b := range batches {
		if err := s.sendTransfer(ctx, b); err != nil {
			return fmt.Errorf("transfer seller=%d: %w", b.sellerID, err)
		}
	}

	runID, err := s.recordSettlement(ctx, orders, batches, totalCents, started)
	if err != nil {
		return fmt.Errorf("record settlement: %w", err)
	}
	log.Printf("instance=%s settlement done run_id=%d orders=%d total=%d dur=%s",
		s.instanceID, runID, len(orders), totalCents, time.Since(started).Round(time.Millisecond))
	return nil
}

func (s *Server) loadUnsettledOrders(ctx context.Context) ([]unsettledOrder, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT id, seller_id, amount_cents FROM orders WHERE NOT settled ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []unsettledOrder
	for rows.Next() {
		var o unsettledOrder
		if err := rows.Scan(&o.id, &o.sellerID, &o.amountCents); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func groupBySeller(orders []unsettledOrder) []sellerBatch {
	bySeller := make(map[int]*sellerBatch)
	for _, o := range orders {
		b, ok := bySeller[o.sellerID]
		if !ok {
			b = &sellerBatch{sellerID: o.sellerID}
			bySeller[o.sellerID] = b
		}
		b.orderIDs = append(b.orderIDs, o.id)
		b.amountCents += o.amountCents
	}
	out := make([]sellerBatch, 0, len(bySeller))
	for _, b := range bySeller {
		out = append(out, *b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].sellerID < out[j].sellerID })
	return out
}

func (s *Server) sendTransfer(ctx context.Context, b sellerBatch) error {
	payload, err := json.Marshal(transferRequest{
		InstanceID:  s.instanceID,
		SellerID:    b.sellerID,
		OrderIDs:    b.orderIDs,
		AmountCents: b.amountCents,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.bankURL+"/transfers", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("bank status %d", resp.StatusCode)
	}
	return nil
}

func (s *Server) recordSettlement(ctx context.Context, orders []unsettledOrder, batches []sellerBatch, totalCents int64, started time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var runID int64
	err = tx.QueryRowContext(ctx, `
		INSERT INTO settlement_runs (instance_id, orders_count, sellers_count, total_cents, started_at)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id`,
		s.instanceID, len(orders), len(batches), totalCents, started,
	).Scan(&runID)
	if err != nil {
		return 0, err
	}

	for _, b := range batches {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO payouts (run_id, instance_id, seller_id, orders_count, amount_cents)
			VALUES ($1, $2, $3, $4, $5)`,
			runID, s.instanceID, b.sellerID, len(b.orderIDs), b.amountCents,
		)
		if err != nil {
			return 0, err
		}
	}

	orderIDs := make([]int64, len(orders))
	for i, o := range orders {
		orderIDs[i] = o.id
	}
	_, err = tx.ExecContext(ctx,
		"UPDATE orders SET settled = true, settled_at = now() WHERE id = ANY($1)",
		pq.Array(orderIDs),
	)
	if err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return runID, nil
}
