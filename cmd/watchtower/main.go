package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/medivhc/watchtower-go/internal/loop"
	"github.com/medivhc/watchtower-go/internal/platoon"
	"github.com/medivhc/watchtower-go/internal/probe"
	"github.com/medivhc/watchtower-go/internal/registry"
)

func main() {
	registryPath := flag.String("registry", env("WATCHTOWER_REGISTRY", "docs/integration-registry.md"), "registry Markdown path")
	interval := flag.Duration("interval", 30*time.Second, "probe interval")
	threshold := flag.Int("fail-threshold", 2, "consecutive failures before redispatch")
	platoonURL := flag.String("platoon-url", env("PLATOON_URL", "http://127.0.0.1:8080"), "platoon base URL")
	token := flag.String("token", os.Getenv("PLATOON_TOKEN"), "platoon bearer token")
	statePath := flag.String("state", "watchtower-state.json", "writeback state JSON path")
	listen := flag.String("listen", "", "optional listen address for /healthz and /metrics")
	once := flag.Bool("once", false, "run exactly one probe round and exit")
	flag.Parse()

	services, err := registry.Load(*registryPath)
	if err != nil {
		log.Fatalf("registry: %v", err)
	}
	pc := platoon.New(*platoonURL, *token, 3*time.Second)
	l := loop.New(services, probe.New(2*time.Second), pc, *interval, *threshold, *statePath)
	l.Stdout = true

	var rounds atomic.Int64
	if *listen != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"status":"ok","version":"i4"}`))
		})
		mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			_, _ = w.Write([]byte("# TYPE watchtower_rounds_total counter\nwatchtower_rounds_total "))
			_, _ = w.Write([]byte(itoa(rounds.Load())))
			_, _ = w.Write([]byte("\n"))
		})
		go func() {
			if err := http.ListenAndServe(*listen, mux); err != nil {
				log.Printf("watchtower http: %v", err)
			}
		}()
	}

	if *once {
		if _, err := l.RunOnce(context.Background()); err != nil {
			log.Fatalf("probe: %v", err)
		}
		rounds.Add(1)
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := l.Run(ctx); err != nil && err != context.Canceled {
		log.Fatal(err)
	}
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
