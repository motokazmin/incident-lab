package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"

	"github.com/lib/pq"
)

const totalStockItems = 2000

type categorySummary struct {
	Category string `json:"category"`
	Count    int    `json:"count"`
	TotalQty int64  `json:"total_qty"`
}

type stockItem struct {
	ID       int    `json:"id"`
	Category string `json:"category"`
	SKU      string `json:"sku"`
	Name     string `json:"name"`
	Price    int    `json:"price"`
	Qty      int    `json:"qty"`
	Details  string `json:"details"`
}

func (s *server) getSummary(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.QueryContext(r.Context(), `
		SELECT category, count(*), coalesce(sum(qty), 0)
		FROM stock
		GROUP BY category
		ORDER BY category
	`)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	out := make([]categorySummary, 0, 10)
	for rows.Next() {
		var c categorySummary
		if err := rows.Scan(&c.Category, &c.Count, &c.TotalQty); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) getStock(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "bad id")
		return
	}
	var item stockItem
	err = s.db.QueryRowContext(r.Context(), `
		SELECT id, category, sku, name, price, qty, details
		FROM stock
		WHERE id = $1
	`, id).Scan(&item.ID, &item.Category, &item.SKU, &item.Name, &item.Price, &item.Qty, &item.Details)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, item)
}

type syncRequest struct {
	ID      int `json:"id"`
	Qty     int `json:"qty"`
	StartID int `json:"start_id"`
	Count   int `json:"count"`
	Delta   int `json:"delta"`
}

func (s *server) syncStock(w http.ResponseWriter, r *http.Request) {
	var req syncRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad json")
		return
	}

	// Точечное обновление конкретного товара.
	if req.ID > 0 {
		res, err := s.db.ExecContext(r.Context(), `
			UPDATE stock
			SET qty = $2, updated_at = now()
			WHERE id = $1
		`, req.ID, req.Qty)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		writeJSON(w, http.StatusOK, map[string]int64{"updated": n})
		return
	}

	// Пакетная синхронизация остатков с упорядоченной блокировкой (без дедлоков).
	count := req.Count
	if count <= 0 {
		count = 20
	}
	if count > 100 {
		count = 100
	}
	start := req.StartID
	if start <= 0 {
		start = 1
	}
	delta := req.Delta
	if delta == 0 {
		delta = 1
	}

	ids := make([]int, count)
	for i := 0; i < count; i++ {
		ids[i] = ((start - 1 + i) % totalStockItems) + 1
	}
	sort.Ints(ids)

	res, err := s.db.ExecContext(r.Context(), `
		WITH locked AS (
			SELECT id FROM stock WHERE id = ANY($1) ORDER BY id FOR UPDATE
		)
		UPDATE stock s
		SET qty = GREATEST(10, ((s.qty + $2) % 400) + 10), updated_at = now()
		FROM locked
		WHERE s.id = locked.id
	`, pq.Array(ids), delta)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	n, _ := res.RowsAffected()
	writeJSON(w, http.StatusOK, map[string]int64{"updated": n})
}

type orderRequest struct {
	StockID int `json:"stock_id"`
	Qty     int `json:"qty"`
}

func (s *server) createOrder(w http.ResponseWriter, r *http.Request) {
	var req orderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.StockID <= 0 || req.Qty <= 0 {
		writeError(w, http.StatusBadRequest, "bad json")
		return
	}

	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback()

	var currentQty int
	err = tx.QueryRowContext(r.Context(), `
		SELECT qty FROM stock WHERE id = $1 FOR UPDATE
	`, req.StockID).Scan(&currentQty)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	newQty := currentQty - req.Qty
	if newQty < 10 {
		newQty = 100
	}
	if _, err := tx.ExecContext(r.Context(), `
		UPDATE stock SET qty = $2, updated_at = now() WHERE id = $1
	`, req.StockID, newQty); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var orderID int64
	if err := tx.QueryRowContext(r.Context(), `
		INSERT INTO orders (stock_id, qty) VALUES ($1, $2) RETURNING id
	`, req.StockID, req.Qty).Scan(&orderID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"order_id": orderID,
		"stock_id": req.StockID,
		"qty":      req.Qty,
	})
}
