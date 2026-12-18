package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
)

type product struct {
	ID    int
	Name  string
	Price int
}

type productResponse struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Price       int    `json:"price"`
	BonusPoints int    `json:"bonus_points"`
}

type orderRequest struct {
	ProductID int `json:"product_id"`
	Qty       int `json:"qty"`
}

type orderResponse struct {
	OrderID     int64 `json:"order_id"`
	ProductID   int   `json:"product_id"`
	Qty         int   `json:"qty"`
	Total       int   `json:"total"`
	BonusPoints int   `json:"bonus_points"`
}

func buildCatalog() map[int]product {
	items := make(map[int]product, 20)
	for id := 1; id <= 20; id++ {
		items[id] = product{
			ID:    id,
			Name:  fmt.Sprintf("Товар #%d", id),
			Price: 800 + id*200, // 1000..4800, кратно 100
		}
	}
	return items
}

func (s *server) getProduct(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid product id")
		return
	}
	p, ok := s.products[id]
	if !ok {
		writeError(w, http.StatusNotFound, "product not found")
		return
	}

	bonus, err := s.loyalty.EstimateBonus(r.Context(), p.ID, p.Price)
	if err != nil {
		log.Printf("GET /products/%d: %v", p.ID, err)
		writeError(w, http.StatusBadGateway, "loyalty service unavailable")
		return
	}

	writeJSON(w, http.StatusOK, productResponse{
		ID:          p.ID,
		Name:        p.Name,
		Price:       p.Price,
		BonusPoints: bonus,
	})
}

func (s *server) createOrder(w http.ResponseWriter, r *http.Request) {
	var req orderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.Qty <= 0 || req.Qty > 100 {
		writeError(w, http.StatusBadRequest, "invalid qty")
		return
	}
	p, ok := s.products[req.ProductID]
	if !ok {
		writeError(w, http.StatusNotFound, "product not found")
		return
	}

	total := p.Price * req.Qty
	bonus, err := s.loyalty.EstimateBonus(r.Context(), p.ID, total)
	if err != nil {
		log.Printf("POST /orders product=%d: %v", p.ID, err)
		writeError(w, http.StatusBadGateway, "loyalty service unavailable")
		return
	}

	orderID := s.nextOrderID.Add(1)
	writeJSON(w, http.StatusCreated, orderResponse{
		OrderID:     orderID,
		ProductID:   p.ID,
		Qty:         req.Qty,
		Total:       total,
		BonusPoints: bonus,
	})
}
