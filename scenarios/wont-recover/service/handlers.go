package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"
)

const (
	maxAttempts = 8
	retryPause  = 10 * time.Millisecond
)

type deliveryQuote struct {
	Zone          int `json:"zone"`
	Weight        int `json:"weight"`
	Price         int `json:"price"`
	Days          int `json:"days"`
	TariffVersion int `json:"tariff_version"`
}

func (s *server) shippingQuote(w http.ResponseWriter, r *http.Request) {
	zone, err := strconv.Atoi(r.URL.Query().Get("zone"))
	if err != nil || zone < 1 || zone > 20 {
		writeError(w, http.StatusBadRequest, "bad zone")
		return
	}
	weight, err := strconv.Atoi(r.URL.Query().Get("weight"))
	if err != nil || weight < 1 || weight > 100 {
		writeError(w, http.StatusBadRequest, "bad weight")
		return
	}

	q, err := s.fetchQuote(r.Context(), zone, weight)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "delivery unavailable")
		return
	}
	writeJSON(w, http.StatusOK, q)
}

func (s *server) fetchQuote(ctx context.Context, zone, weight int) (deliveryQuote, error) {
	url := fmt.Sprintf("%s/quote?zone=%d&weight=%d", deliveryURL, zone, weight)
	var lastErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return deliveryQuote{}, ctx.Err()
		}

		q, status, err := s.callDelivery(ctx, url)
		if err == nil {
			return q, nil
		}
		lastErr = err
		log.Printf("delivery zone=%d attempt=%d/%d status=%d err=%v", zone, attempt, maxAttempts, status, err)

		if status >= 400 && status < 500 {
			return deliveryQuote{}, err
		}
		if attempt < maxAttempts {
			t := time.NewTimer(retryPause)
			select {
			case <-ctx.Done():
				t.Stop()
				return deliveryQuote{}, ctx.Err()
			case <-t.C:
			}
		}
	}
	return deliveryQuote{}, lastErr
}

func (s *server) callDelivery(ctx context.Context, url string) (deliveryQuote, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return deliveryQuote{}, 0, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return deliveryQuote{}, 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return deliveryQuote{}, resp.StatusCode, fmt.Errorf("status %d", resp.StatusCode)
	}
	var q deliveryQuote
	if err := json.NewDecoder(resp.Body).Decode(&q); err != nil {
		return deliveryQuote{}, resp.StatusCode, err
	}
	return q, resp.StatusCode, nil
}
