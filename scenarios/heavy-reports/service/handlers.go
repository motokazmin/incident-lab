package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
)

type orderRequest struct {
	ProductID int `json:"product_id"`
	Qty       int `json:"qty"`
}

func (s *server) proxy(w http.ResponseWriter, r *http.Request, client *http.Client, method, path string, body []byte) {
	var rd io.Reader
	if len(body) > 0 {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(r.Context(), method, erpURL+path, rd)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "bad upstream request")
		return
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("%s %s: %v", method, path, err)
		writeError(w, http.StatusServiceUnavailable, "upstream error")
		return
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Printf("%s %s: read: %v", method, path, err)
		writeError(w, http.StatusBadGateway, "upstream read error")
		return
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}

func (s *server) getProduct(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id < 1 {
		writeError(w, http.StatusBadRequest, "bad id")
		return
	}
	s.proxy(w, r, s.client, http.MethodGet, "/products/"+strconv.Itoa(id), nil)
}

func (s *server) createOrder(w http.ResponseWriter, r *http.Request) {
	var req orderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ProductID < 1 || req.Qty <= 0 {
		writeError(w, http.StatusBadRequest, "bad request")
		return
	}
	raw, _ := json.Marshal(req)
	s.proxy(w, r, s.client, http.MethodPost, "/orders", raw)
}

func (s *server) getOrder(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeError(w, http.StatusBadRequest, "bad id")
		return
	}
	s.proxy(w, r, s.client, http.MethodGet, "/orders/"+strconv.FormatInt(id, 10), nil)
}

func (s *server) salesReport(w http.ResponseWriter, r *http.Request) {
	cat, err := strconv.Atoi(r.URL.Query().Get("category"))
	if err != nil || cat < 1 {
		writeError(w, http.StatusBadRequest, "bad category")
		return
	}
	s.proxy(w, r, s.client, http.MethodGet, "/reports/sales?category="+strconv.Itoa(cat), nil)
}
