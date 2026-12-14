package loop

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/medivhc/watchtower-go/internal/platoon"
	"github.com/medivhc/watchtower-go/internal/probe"
	"github.com/medivhc/watchtower-go/internal/registry"
)

func TestFaultInjectionRedispatchAndWriteback(t *testing.T) {
	var healthy atomic.Bool
	healthy.Store(true)
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			http.Error(w, "injected", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"status":"ok"}`)
	}))
	defer svc.Close()

	var dispatched atomic.Int64
	var body atomic.Value
	pl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dispatched.Add(1)
		b, _ := io.ReadAll(r.Body)
		body.Store(string(b))
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"accepted":true}`)
	}))
	defer pl.Close()

	statePath := filepath.Join(t.TempDir(), "state.json")
	lp := New([]registry.Service{{Name: "demo", BaseURL: svc.URL, HealthPath: "/healthz"}},
		probe.New(time.Second), platoon.New(pl.URL, "tok", time.Second), time.Hour, 2, statePath)
	lp.Stdout = false

	for i := 0; i < 2; i++ {
		if _, err := lp.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if dispatched.Load() != 0 {
		t.Fatalf("healthy rounds dispatched")
	}

	healthy.Store(false)
	for i := 0; i < 2; i++ {
		if _, err := lp.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if dispatched.Load() != 1 {
		t.Fatalf("dispatch count = %d", dispatched.Load())
	}
	if s, _ := body.Load().(string); s == "" {
		t.Fatal("empty redispatch payload")
	}

	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var st State
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Events) != 1 || !st.Events[0].Redispatched || st.Events[0].Service != "demo" {
		t.Fatalf("state = %+v", st)
	}
}
