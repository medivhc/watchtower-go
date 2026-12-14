package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/medivhc/watchtower-go/internal/platoon"
	"github.com/medivhc/watchtower-go/internal/probe"
	"github.com/medivhc/watchtower-go/internal/registry"
)

type Event struct {
	At              time.Time `json:"at"`
	Round           int       `json:"round"`
	Service         string    `json:"service"`
	BaseURL         string    `json:"base_url"`
	OK              bool      `json:"ok"`
	Status          string    `json:"status,omitempty"`
	Version         string    `json:"version,omitempty"`
	LatencyMS       float64   `json:"latency_ms"`
	Error           string    `json:"error,omitempty"`
	Failures        int       `json:"failures"`
	Redispatched    bool      `json:"redispatched"`
	RedispatchError string    `json:"redispatch_error,omitempty"`
}

type State struct {
	UpdatedAt time.Time `json:"updated_at"`
	Round     int       `json:"round"`
	Events    []Event   `json:"events"`
}

type Loop struct {
	Services      []registry.Service
	Prober        *probe.Prober
	Platoon       *platoon.Client
	Interval      time.Duration
	FailThreshold int
	StatePath     string
	Stdout        bool

	failures map[string]int
	round    int
}

func New(services []registry.Service, prober *probe.Prober, pc *platoon.Client, interval time.Duration, threshold int, statePath string) *Loop {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	if threshold <= 0 {
		threshold = 2
	}
	return &Loop{
		Services: services, Prober: prober, Platoon: pc,
		Interval: interval, FailThreshold: threshold, StatePath: statePath,
		Stdout: true, failures: map[string]int{},
	}
}

// Run executes immediately, then on the configured interval until ctx is done.
func (l *Loop) Run(ctx context.Context) error {
	if _, err := l.RunOnce(ctx); err != nil {
		return err
	}
	t := time.NewTicker(l.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			if _, err := l.RunOnce(ctx); err != nil {
				return err
			}
		}
	}
}

// RunOnce probes every registry service and writes the round state.
func (l *Loop) RunOnce(ctx context.Context) (State, error) {
	l.round++
	events := make([]Event, 0, len(l.Services))
	for _, svc := range l.Services {
		res := l.Prober.Probe(ctx, svc)
		ev := Event{
			At: res.CheckedAt, Round: l.round, Service: res.Name, BaseURL: res.BaseURL,
			OK: res.OK, Status: res.Status, Version: res.Version, LatencyMS: res.LatencyMS, Error: res.Error,
		}
		if res.OK {
			l.failures[svc.Name] = 0
		} else {
			l.failures[svc.Name]++
			ev.Failures = l.failures[svc.Name]
			if ev.Failures >= l.FailThreshold {
				err := l.Platoon.Redispatch(ctx, platoon.RedispatchRequest{
					WorkPackage: "watchtower:" + svc.Name,
					Reason:      "health check failed",
					Service:     svc.Name,
					Detail:      fmt.Sprintf("%s %s (%s)", res.Name, res.Error, res.BaseURL),
				})
				ev.Redispatched = err == nil
				if err != nil {
					ev.RedispatchError = err.Error()
				}
				// Avoid a redispatch storm: wait for a recovery before firing again.
				l.failures[svc.Name] = -1 << 30
			}
		}
		events = append(events, ev)
		if l.Stdout {
			b, _ := json.Marshal(ev)
			fmt.Println(string(b))
		}
	}
	state := State{UpdatedAt: time.Now().UTC(), Round: l.round, Events: events}
	if l.StatePath != "" {
		if err := writeState(l.StatePath, state); err != nil {
			return state, err
		}
	}
	return state, nil
}

func writeState(path string, state State) error {
	body, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".watchtower-state-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(append(body, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}
