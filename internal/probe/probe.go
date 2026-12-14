// Package probe 实现 HTTP 健康探测与“连续 N 次失败”计数。
package probe

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Result 是一次健康探测的结果。
type Result struct {
	OK         bool
	StatusCode int
	Error      string
	Latency    time.Duration
}

// Prober 用 HTTP GET 探测健康检查地址。
type Prober struct {
	Client *http.Client
	// ExpectStatus 是判定成功的状态码，默认 200。
	ExpectStatus int
}

// New 创建一个带超时的 Prober。
func New(timeout time.Duration) *Prober {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &Prober{
		Client:       &http.Client{Timeout: timeout},
		ExpectStatus: http.StatusOK,
	}
}

// Probe 执行一次 GET 探测。只有状态码符合预期才算成功。
func (p *Prober) Probe(ctx context.Context, rawURL string) Result {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return Result{Error: fmt.Sprintf("构造请求: %v", err), Latency: time.Since(start)}
	}
	resp, err := p.Client.Do(req)
	if err != nil {
		return Result{Error: err.Error(), Latency: time.Since(start)}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	latency := time.Since(start)

	want := p.ExpectStatus
	if want == 0 {
		want = http.StatusOK
	}
	if resp.StatusCode != want {
		return Result{
			StatusCode: resp.StatusCode,
			Error:      fmt.Sprintf("状态码 %d，期望 %d", resp.StatusCode, want),
			Latency:    latency,
		}
	}
	return Result{OK: true, StatusCode: resp.StatusCode, Latency: latency}
}

// Threshold 是每个服务独立的连续失败计数器。
// Observe 在失败次数“首次达到”阈值时返回 true，用于只触发一次重派。
type Threshold struct {
	limit    int
	failures int
}

// NewThreshold 创建阈值计数器，limit < 1 时按 1 处理。
func NewThreshold(limit int) *Threshold {
	if limit < 1 {
		limit = 1
	}
	return &Threshold{limit: limit}
}

// Observe 记录一次探测结果，返回本次是否首次达到失败阈值。
func (t *Threshold) Observe(ok bool) bool {
	if ok {
		t.failures = 0
		return false
	}
	t.failures++
	return t.failures == t.limit
}

// Failures 返回当前连续失败次数。
func (t *Threshold) Failures() int { return t.failures }

// Limit 返回阈值。
func (t *Threshold) Limit() int { return t.limit }
