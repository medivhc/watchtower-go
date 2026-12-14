package probe

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/medivhc/watchtower-go/internal/registry"
)

func TestProbeHealthyAndFailing(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ok":true,"status":"ok","version":"1.0"}`)
	}))
	defer ok.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer bad.Close()

	p := New(time.Second)
	if r := p.Probe(context.Background(), registry.Service{Name: "ok", BaseURL: ok.URL, HealthPath: "/healthz"}); !r.OK || r.Version != "1.0" {
		t.Fatalf("healthy probe: %+v", r)
	}
	if r := p.Probe(context.Background(), registry.Service{Name: "bad", BaseURL: bad.URL, HealthPath: "/healthz"}); r.OK || r.Error == "" {
		t.Fatalf("failing probe: %+v", r)
	}
}
