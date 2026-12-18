package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

const loyaltyURL = "http://127.0.0.1:9090"

type loyaltyClient struct {
	client *http.Client
}

func newLoyaltyClient() *loyaltyClient {
	return &loyaltyClient{
		client: &http.Client{
			Timeout: 600 * time.Millisecond,
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 100,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

type bonusResponse struct {
	BonusPoints     int `json:"bonus_points"`
	CampaignVersion int `json:"campaign_version"`
}

// EstimateBonus запрашивает расчёт бонусных баллов у сервиса лояльности.
func (c *loyaltyClient) EstimateBonus(ctx context.Context, productID, amount int) (int, error) {
	url := fmt.Sprintf("%s/bonus?product_id=%d&amount=%d", loyaltyURL, productID, amount)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("loyalty request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("loyalty status %d", resp.StatusCode)
	}
	var out bonusResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, fmt.Errorf("loyalty decode: %w", err)
	}
	return out.BonusPoints, nil
}
