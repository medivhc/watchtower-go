package platoon

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"
)

type Client struct {
	BaseURL string
	Token   string
	Client  *http.Client
}

func New(baseURL, token string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	return &Client{BaseURL: baseURL, Token: token, Client: &http.Client{Timeout: timeout}}
}

type RedispatchRequest struct {
	WorkPackage string `json:"work_package"`
	Reason      string `json:"reason"`
	Service     string `json:"service"`
	Detail      string `json:"detail"`
}

// Redispatch asks platoon to re-dispatch a work package for the failed service.
func (c *Client) Redispatch(ctx context.Context, req RedispatchRequest) error {
	body, _ := json.Marshal(req)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/redispatch", bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	if c.Token != "" {
		r.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.Client.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &HTTPError{Status: resp.StatusCode}
	}
	return nil
}

type HTTPError struct{ Status int }

func (e *HTTPError) Error() string { return http.StatusText(e.Status) }
