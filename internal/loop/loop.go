// Package loop 把注册表、健康探测、重派与状态回写串成巡检闭环。
package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/medivhc/watchtower-go/internal/platoon"
	"github.com/medivhc/watchtower-go/internal/probe"
	"github.com/medivhc/watchtower-go/internal/registry"
)

const reasonHealthCheckFailed = "health check failed"

// Prober 是健康探测器接口，便于测试替换。
type Prober interface {
	Probe(ctx context.Context, rawURL string) probe.Result
}

// Dispatcher 是重派客户端接口，便于测试替换。
type Dispatcher interface {
	Redispatch(ctx context.Context, req platoon.Request) platoon.Response
}

// Options 是巡检闭环的配置。
type Options struct {
	Services      []registry.Service
	FailThreshold int
	Interval      time.Duration
	Prober        Prober
	Dispatcher    Dispatcher
	StatePath     string
	Out           io.Writer
	Logger        *log.Logger
	Now           func() time.Time
}

// Loop 顺序巡检所有服务并维护每个服务的连续失败计数。
// 它不是并发安全的，Run/RunOnce 不应并发调用。
type Loop struct {
	services      []registry.Service
	failThreshold int
	interval      time.Duration
	prober        Prober
	dispatcher    Dispatcher
	statePath     string
	out           io.Writer
	logger        *log.Logger
	now           func() time.Time

	round        int
	thresholds   map[string]*probe.Threshold
	lastDispatch map[string]*RedispatchRecord
}

// RedispatchRecord 记录某个服务最近一次重派的结果。
type RedispatchRecord struct {
	At          time.Time `json:"at"`
	WorkPackage string    `json:"work_package"`
	Reason      string    `json:"reason"`
	OK          bool      `json:"ok"`
	StatusCode  int       `json:"status_code,omitempty"`
	Attempts    int       `json:"attempts"`
	Error       string    `json:"error,omitempty"`
}

// ServiceState 是单个服务在一轮巡检后的状态。
type ServiceState struct {
	Service             string            `json:"service"`
	HealthURL           string            `json:"health_url"`
	MetricsURL          string            `json:"metrics_url,omitempty"`
	TraceURL            string            `json:"trace_url,omitempty"`
	OK                  bool              `json:"ok"`
	StatusCode          int               `json:"status_code,omitempty"`
	Error               string            `json:"error,omitempty"`
	LatencyMS           int64             `json:"latency_ms"`
	CheckedAt           time.Time         `json:"checked_at"`
	ConsecutiveFailures int               `json:"consecutive_failures"`
	Unhealthy           bool              `json:"unhealthy"`
	Redispatch          *RedispatchRecord `json:"redispatch,omitempty"`
}

// Round 是一轮巡检的结果。
type Round struct {
	Round      int            `json:"round"`
	StartedAt  time.Time      `json:"started_at"`
	DurationMS int64          `json:"duration_ms"`
	Results    []ServiceState `json:"results"`
}

// State 是回写到 -state 文件的快照。
type State struct {
	SchemaVersion int            `json:"schema_version"`
	UpdatedAt     time.Time      `json:"updated_at"`
	FailThreshold int            `json:"fail_threshold"`
	Round         int            `json:"round"`
	Results       []ServiceState `json:"results"`
}

// New 创建巡检闭环。FailThreshold < 1 时按 1 处理，Interval <= 0 时按 30s 处理。
func New(opts Options) (*Loop, error) {
	if len(opts.Services) == 0 {
		return nil, fmt.Errorf("注册表中没有服务")
	}
	if opts.Prober == nil {
		return nil, fmt.Errorf("Prober 不能为空")
	}
	if opts.Dispatcher == nil {
		return nil, fmt.Errorf("Dispatcher 不能为空")
	}
	threshold := opts.FailThreshold
	if threshold < 1 {
		threshold = 1
	}
	interval := opts.Interval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	out := opts.Out
	if out == nil {
		out = io.Discard
	}
	logger := opts.Logger
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	l := &Loop{
		services:      opts.Services,
		failThreshold: threshold,
		interval:      interval,
		prober:        opts.Prober,
		dispatcher:    opts.Dispatcher,
		statePath:     opts.StatePath,
		out:           out,
		logger:        logger,
		now:           now,
		thresholds:    make(map[string]*probe.Threshold, len(opts.Services)),
		lastDispatch:  make(map[string]*RedispatchRecord),
	}
	for _, svc := range opts.Services {
		l.thresholds[svc.Name] = probe.NewThreshold(threshold)
	}
	return l, nil
}

// RunOnce 顺序巡检所有服务、按阈值触发重派、原子回写状态并输出 JSON 行。
func (l *Loop) RunOnce(ctx context.Context) (Round, error) {
	l.round++
	started := l.now()
	round := Round{Round: l.round, StartedAt: started}
	results := make([]ServiceState, 0, len(l.services))

	for _, svc := range l.services {
		healthURL := svc.HealthURL()
		res := l.prober.Probe(ctx, healthURL)
		th := l.thresholds[svc.Name]
		tripped := th.Observe(res.OK)

		st := ServiceState{
			Service:             svc.Name,
			HealthURL:           healthURL,
			MetricsURL:          svc.MetricsURL(),
			TraceURL:            svc.TraceURL(),
			OK:                  res.OK,
			StatusCode:          res.StatusCode,
			Error:               res.Error,
			LatencyMS:           res.Latency.Milliseconds(),
			CheckedAt:           l.now(),
			ConsecutiveFailures: th.Failures(),
			Unhealthy:           th.Failures() >= l.failThreshold,
		}

		if res.OK {
			delete(l.lastDispatch, svc.Name)
		} else if tripped {
			detail := fmt.Sprintf("GET %s: %s", healthURL, res.Error)
			dispatch := l.dispatcher.Redispatch(ctx, platoon.Request{
				WorkPackage: "watchtower:" + svc.Name,
				Reason:      reasonHealthCheckFailed,
				Service:     svc.Name,
				Detail:      detail,
			})
			rec := &RedispatchRecord{
				At:          l.now(),
				WorkPackage: "watchtower:" + svc.Name,
				Reason:      reasonHealthCheckFailed,
				OK:          dispatch.OK,
				StatusCode:  dispatch.StatusCode,
				Attempts:    dispatch.Attempts,
				Error:       dispatch.Error,
			}
			l.lastDispatch[svc.Name] = rec
			if err := l.emitRedispatch(round.Round, svc.Name, rec); err != nil {
				return round, err
			}
			if !dispatch.OK {
				l.logger.Printf("重派失败 service=%s attempts=%d: %s", svc.Name, dispatch.Attempts, dispatch.Error)
			}
		}

		if !res.OK {
			if rec := l.lastDispatch[svc.Name]; rec != nil {
				cp := *rec
				st.Redispatch = &cp
			}
		}

		if err := l.emitProbe(round.Round, st); err != nil {
			return round, err
		}
		results = append(results, st)
	}

	round.Results = results
	round.DurationMS = l.now().Sub(started).Milliseconds()

	state := State{
		SchemaVersion: 1,
		UpdatedAt:     l.now(),
		FailThreshold: l.failThreshold,
		Round:         round.Round,
		Results:       results,
	}
	if l.statePath != "" {
		if err := writeStateAtomic(l.statePath, state); err != nil {
			return round, err
		}
	}
	return round, nil
}

// Run 立即巡检一轮，之后按 Interval 周期巡检，直到 ctx 结束。
func (l *Loop) Run(ctx context.Context) error {
	if _, err := l.RunOnce(ctx); err != nil {
		l.logger.Printf("巡检失败: %v", err)
	}
	ticker := time.NewTicker(l.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if _, err := l.RunOnce(ctx); err != nil {
				l.logger.Printf("巡检失败: %v", err)
			}
		}
	}
}

type probeEvent struct {
	Kind                string    `json:"kind"`
	Round               int       `json:"round"`
	At                  time.Time `json:"at"`
	Service             string    `json:"service"`
	URL                 string    `json:"url"`
	OK                  bool      `json:"ok"`
	StatusCode          int       `json:"status_code,omitempty"`
	Error               string    `json:"error,omitempty"`
	LatencyMS           int64     `json:"latency_ms"`
	ConsecutiveFailures int       `json:"consecutive_failures"`
	Unhealthy           bool      `json:"unhealthy"`
}

type redispatchEvent struct {
	Kind        string    `json:"kind"`
	Round       int       `json:"round"`
	At          time.Time `json:"at"`
	Service     string    `json:"service"`
	WorkPackage string    `json:"work_package"`
	Reason      string    `json:"reason"`
	OK          bool      `json:"ok"`
	StatusCode  int       `json:"status_code,omitempty"`
	Attempts    int       `json:"attempts"`
	Error       string    `json:"error,omitempty"`
}

func (l *Loop) emitProbe(round int, st ServiceState) error {
	return json.NewEncoder(l.out).Encode(probeEvent{
		Kind:                "probe",
		Round:               round,
		At:                  st.CheckedAt,
		Service:             st.Service,
		URL:                 st.HealthURL,
		OK:                  st.OK,
		StatusCode:          st.StatusCode,
		Error:               st.Error,
		LatencyMS:           st.LatencyMS,
		ConsecutiveFailures: st.ConsecutiveFailures,
		Unhealthy:           st.Unhealthy,
	})
}

func (l *Loop) emitRedispatch(round int, service string, rec *RedispatchRecord) error {
	return json.NewEncoder(l.out).Encode(redispatchEvent{
		Kind:        "redispatch",
		Round:       round,
		At:          rec.At,
		Service:     service,
		WorkPackage: rec.WorkPackage,
		Reason:      rec.Reason,
		OK:          rec.OK,
		StatusCode:  rec.StatusCode,
		Attempts:    rec.Attempts,
		Error:       rec.Error,
	})
}

// writeStateAtomic 先写同目录临时文件再 rename，避免读到半个 JSON。
func writeStateAtomic(path string, state State) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("编码状态: %w", err)
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("创建状态目录: %w", err)
		}
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("创建临时状态文件: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("设置状态文件权限: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("写状态文件: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("同步状态文件: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭状态文件: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("替换状态文件: %w", err)
	}
	return nil
}
