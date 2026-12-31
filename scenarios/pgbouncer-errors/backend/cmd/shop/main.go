package main

import (
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/lib/pq"
)

type product struct {
	ID    int    `json:"id"`
	Name  string `json:"name"`
	Price int    `json:"price"`
	Stock int    `json:"stock"`
}

type order struct {
	ID         int    `json:"id"`
	CustomerID int    `json:"customer_id,omitempty"`
	ProductID  int    `json:"product_id"`
	Qty        int    `json:"qty"`
	Total      int    `json:"total"`
	CreatedAt  string `json:"created_at,omitempty"`
}

type createOrderReq struct {
	CustomerID int `json:"customer_id"`
	ProductID  int `json:"product_id"`
	Qty        int `json:"qty"`
}

const (
	qGetProduct  = `SELECT id, name, price, stock FROM products WHERE id = $1`
	qListOrders  = `SELECT id, product_id, qty, total, to_char(created_at, 'YYYY-MM-DD"T"HH24:MI:SS"Z"') FROM orders WHERE customer_id = $1 ORDER BY id DESC LIMIT $2`
	qLockProduct = `SELECT price, stock FROM products WHERE id = $1 AND stock >= $2 FOR UPDATE`
	qDecStock    = `UPDATE products SET stock = stock - $1 WHERE id = $2 AND stock >= $3`
	qInsertOrder = `INSERT INTO orders (customer_id, product_id, qty, total) VALUES ($1, $2, $3, $4) RETURNING id`
)

type app struct {
	db    *sql.DB
	mu    sync.Mutex
	stmts map[string]*sql.Stmt
}

func (a *app) stmt(query string) (*sql.Stmt, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s, ok := a.stmts[query]; ok {
		return s, nil
	}
	s, err := a.db.Prepare(query)
	if err != nil {
		return nil, err
	}
	a.stmts[query] = s
	return s, nil
}

func main() {
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	dsn := os.Getenv("DB_URL")
	if dsn == "" {
		dsn = "postgres://app@127.0.0.1:6432/shop?sslmode=disable"
	}

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		log.Fatalf("sql.Open: %v", err)
	}
	db.SetMaxOpenConns(40)
	db.SetMaxIdleConns(40)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)

	a := &app{db: db, stmts: make(map[string]*sql.Stmt, 5)}

	api := http.NewServeMux()
	api.HandleFunc("GET /products/{id}", a.handleGetProduct)
	api.HandleFunc("GET /orders", a.handleListOrders)
	api.HandleFunc("POST /orders", a.handleCreateOrder)

	root := http.NewServeMux()
	root.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	root.Handle("/", logWrap(http.TimeoutHandler(api, 4*time.Second, "request timeout\n")))

	log.Printf("shop listening on :8080 (dsn=%s)", dsn)
	if err := http.ListenAndServe("127.0.0.1:8080", root); err != nil {
		log.Fatalf("listen: %v", err)
	}
}

func (a *app) handleGetProduct(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id <= 0 {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	st, err := a.stmt(qGetProduct)
	if err != nil {
		log.Printf("GET /products/%d prepare error: %v", id, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var p product
	err = st.QueryRowContext(r.Context(), id).Scan(&p.ID, &p.Name, &p.Price, &p.Stock)
	if err == sql.ErrNoRows {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		log.Printf("GET /products/%d db error: %v", id, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (a *app) handleListOrders(w http.ResponseWriter, r *http.Request) {
	cid, err := strconv.Atoi(r.URL.Query().Get("customer_id"))
	if err != nil || cid <= 0 {
		http.Error(w, "bad customer_id", http.StatusBadRequest)
		return
	}
	st, err := a.stmt(qListOrders)
	if err != nil {
		log.Printf("GET /orders?customer_id=%d prepare error: %v", cid, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	rows, err := st.QueryContext(r.Context(), cid, 20)
	if err != nil {
		log.Printf("GET /orders?customer_id=%d db error: %v", cid, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	list := make([]order, 0, 8)
	for rows.Next() {
		var o order
		if err := rows.Scan(&o.ID, &o.ProductID, &o.Qty, &o.Total, &o.CreatedAt); err != nil {
			log.Printf("GET /orders?customer_id=%d scan error: %v", cid, err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		list = append(list, o)
	}
	if err := rows.Err(); err != nil {
		log.Printf("GET /orders?customer_id=%d rows error: %v", cid, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (a *app) handleCreateOrder(w http.ResponseWriter, r *http.Request) {
	var req createOrderReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.CustomerID <= 0 || req.ProductID <= 0 || req.Qty <= 0 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	sLock, err := a.stmt(qLockProduct)
	if err != nil {
		log.Printf("POST /orders prepare lock error: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sDec, err := a.stmt(qDecStock)
	if err != nil {
		log.Printf("POST /orders prepare dec error: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sIns, err := a.stmt(qInsertOrder)
	if err != nil {
		log.Printf("POST /orders prepare ins error: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	ctx := r.Context()
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("POST /orders begin error: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()

	var price, stock int
	err = tx.StmtContext(ctx, sLock).QueryRowContext(ctx, req.ProductID, req.Qty).Scan(&price, &stock)
	if err == sql.ErrNoRows {
		http.Error(w, "out of stock", http.StatusConflict)
		return
	}
	if err != nil {
		log.Printf("POST /orders lock error: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if _, err := tx.StmtContext(ctx, sDec).ExecContext(ctx, req.Qty, req.ProductID, req.Qty); err != nil {
		log.Printf("POST /orders update error: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	total := price * req.Qty
	var orderID int
	if err := tx.StmtContext(ctx, sIns).QueryRowContext(ctx, req.CustomerID, req.ProductID, req.Qty, total).Scan(&orderID); err != nil {
		log.Printf("POST /orders insert error: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if err := tx.Commit(); err != nil {
		log.Printf("POST /orders commit error: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusCreated, order{
		ID:         orderID,
		CustomerID: req.CustomerID,
		ProductID:  req.ProductID,
		Qty:        req.Qty,
		Total:      total,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) {
	w.code = code
	w.ResponseWriter.WriteHeader(code)
}

func logWrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(sw, r)
		dur := time.Since(start).Round(time.Millisecond)
		path := r.URL.Path
		if r.URL.RawQuery != "" && !strings.Contains(r.URL.RawQuery, "\n") {
			path += "?" + r.URL.RawQuery
		}
		log.Printf("%s %s status=%d dur=%s", r.Method, path, sw.code, dur)
	})
}
