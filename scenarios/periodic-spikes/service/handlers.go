package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

const cacheTTL = 10 * time.Second

func (s *server) health(w http.ResponseWriter, r *http.Request) {
	if err := s.rdb.Ping(r.Context()).Err(); err != nil {
		writeError(w, http.StatusServiceUnavailable, "redis unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) getCategory(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id < 1 || id > 20 {
		writeError(w, http.StatusBadRequest, "bad category id")
		return
	}

	data, status, err := s.loadCategory(r.Context(), id)
	if err != nil {
		log.Printf("category %d: %v", id, err)
		writeError(w, http.StatusServiceUnavailable, "upstream error")
		return
	}
	if status != http.StatusOK {
		log.Printf("pricing GET /categories/%d: status=%d", id, status)
		writeError(w, status, "upstream error")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *server) loadCategory(ctx context.Context, id int) ([]byte, int, error) {
	key := fmt.Sprintf("cat:%d", id)
	data, err := s.rdb.Get(ctx, key).Bytes()
	if err == nil {
		return data, http.StatusOK, nil
	}
	if !errors.Is(err, redis.Nil) {
		log.Printf("redis GET %s: %v", key, err)
	}

	data, status, err := s.fetchCategory(ctx, id)
	if err != nil || status != http.StatusOK {
		return nil, status, err
	}
	if err := s.rdb.Set(ctx, key, data, cacheTTL).Err(); err != nil {
		log.Printf("redis SET %s: %v", key, err)
	}
	return data, http.StatusOK, nil
}

func (s *server) fetchCategory(ctx context.Context, id int) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/categories/%d", pricingURL, id), nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, err
	}
	return data, resp.StatusCode, nil
}
