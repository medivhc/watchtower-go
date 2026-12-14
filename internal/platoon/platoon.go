// Package platoon 是向排级调度器（platoon）重派工作包的 HTTP 客户端。
package platoon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Request 是 POST /api/redispatch 的请求体。
type Request struct {
	WorkPackage string `json:"work_package"`
	Reason      string `json:"reason"`
	Service     string `json:"service"`
	Detail      string `json:"detail"`
}

// Response 是一次（含重试的）重派尝试结果。
type Response struct {
	OK         bool   `json:"ok"`
	StatusCode int    `json:"status_code,omitempty"`
	Attempts   int    `json:"attempts"`
	Error      string `json:"error,omitempty"`
	Body       string `json:"body,omitempty"`
}

// Client 调用 platoon 的 /api/redispatch。
type Client struct {
	BaseURL     string
	Token       string
	HTTPClient  *http.Client
	MaxAttempts int
	Backoff     time.Duration
}

// New 创建客户端。maxAttempts 是总尝试次数（含首次），<1 时按 1 处理。
func New(baseURL, token string, httpClient *http.Client, maxAttempts int, backoff time.Duration) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	if backoff < 0 {
		backoff = 0
	}
	return &Client{
		BaseURL:     strings.TrimRight(baseURL, "/"),
		Token:       token,
		HTTPClient:  httpClient,
		MaxAttempts: maxAttempts,
		Backoff:     backoff,
	}
}

// Redispatch 发送重派请求。网络错误、429 与 5xx 会按 Backoff 重试；
// 其余 4xx 直接失败。每次尝试都记录在 Response.Attempts 中。
func (c *Client) Redispatch(ctx context.Context, req Request) Response {
	body, err := json.Marshal(req)
	if err != nil {
		return Response{Error: fmt.Sprintf("编码请求: %v", err)}
	}
	endpoint := c.BaseURL + "/api/redispatch"
	var last Response
	for attempt := 1; attempt <= c.MaxAttempts; attempt++ {
		last = c.once(ctx, endpoint, body)
		last.Attempts = attempt
		if last.OK {
			return last
		}
		if !retryable(last) || attempt == c.MaxAttempts {
			return last
		}
		if !sleepContext(ctx, c.Backoff*time.Duration(attempt)) {
			return last
		}
	}
	return last
}

func (c *Client) once(ctx context.Context, endpoint string, body []byte) Response {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return Response{Error: fmt.Sprintf("构造请求: %v", err)}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if c.Token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.Token)
	}

	resp, err := c.HTTPClient.Do(httpReq)
	if err != nil {
		return Response{Error: err.Error()}
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	result := Response{
		StatusCode: resp.StatusCode,
		Body:       strings.TrimSpace(string(respBody)),
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		result.OK = true
		return result
	}
	result.Error = fmt.Sprintf("platoon 返回 HTTP %d", resp.StatusCode)
	return result
}

func retryable(r Response) bool {
	if r.StatusCode == 0 {
		return true // 网络错误
	}
	return r.StatusCode == http.StatusTooManyRequests || r.StatusCode >= 500
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
