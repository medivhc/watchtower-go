package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/medivhc/watchtower-go/internal/registry"
)

type Result struct {
	Name      string    `json:"name"`
	BaseURL   string    `json:"base_url"`
	OK        bool      `json:"ok"`
	Status    string    `json:"status,omitempty"`
	Version   string    `json:"version,omitempty"`
	LatencyMS float64   `json:"latency_ms"`
	Error     string    `json:"error,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

type Prober struct {
	Client *http.Client
}

func New(timeout time.Duration) *Prober {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	return &Prober{Client: &http.Client{Timeout: timeout}}
}

func (p *Prober) Probe(ctx context.Context, svc registry.Service) Result {
	res := Result{Name: svc.Name, BaseURL: svc.BaseURL, CheckedAt: time.Now().UTC()}
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, svc.BaseURL+svc.HealthPath, nil)
	if err != nil {
		res.Error = err.Error()
		res.LatencyMS = sinceMS(start)
		return res
	}
	resp, err := p.Client.Do(req)
	if err != nil {
		res.Error = err.Error()
		res.LatencyMS = sinceMS(start)
		return res
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	res.LatencyMS = sinceMS(start)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		res.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
		return res
	}
	var h struct {
		OK      *bool  `json:"ok"`
		Status  string `json:"status"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(body, &h); err != nil {
		res.Error = "invalid health JSON: " + err.Error()
		return res
	}
	res.Version = h.Version
	res.Status = h.Status
	res.OK = (h.OK == nil || *h.OK) && (h.Status == "" || h.Status == "ok")
	if !res.OK {
		if h.Status != "" {
			res.Error = "status=" + h.Status
		} else {
			res.Error = "health reported not ok"
		}
	}
	return res
}

func sinceMS(t time.Time) float64 { return float64(time.Since(t).Microseconds()) / 1000 }
