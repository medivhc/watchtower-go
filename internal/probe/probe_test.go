package probe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestProbeSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	res := New(2*time.Second).Probe(context.Background(), srv.URL+"/healthz")
	if !res.OK {
		t.Fatalf("expected OK, got %+v", res)
	}
	if res.StatusCode != http.StatusOK {
		t.Errorf("StatusCode = %d, want 200", res.StatusCode)
	}
	if res.Error != "" {
		t.Errorf("Error = %q, want empty", res.Error)
	}
}

func TestProbeUnexpectedStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	res := New(2*time.Second).Probe(context.Background(), srv.URL)
	if res.OK {
		t.Fatalf("expected failure, got %+v", res)
	}
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("StatusCode = %d, want 503", res.StatusCode)
	}
	if res.Error == "" {
		t.Error("expected non-empty error")
	}
}

func TestProbeConnectionError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()

	res := New(200*time.Millisecond).Probe(context.Background(), url)
	if res.OK {
		t.Fatalf("expected failure, got %+v", res)
	}
	if res.StatusCode != 0 {
		t.Errorf("StatusCode = %d, want 0", res.StatusCode)
	}
	if res.Error == "" {
		t.Error("expected non-empty error")
	}
}

func TestProbeTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	res := New(50*time.Millisecond).Probe(context.Background(), srv.URL)
	if res.OK {
		t.Fatalf("expected timeout failure, got %+v", res)
	}
	if res.Error == "" {
		t.Error("expected non-empty error")
	}
}

func TestThresholdConsecutiveFailures(t *testing.T) {
	th := NewThreshold(2)
	if th.Observe(false) {
		t.Fatal("1st failure should not reach threshold")
	}
	if got := th.Failures(); got != 1 {
		t.Fatalf("Failures = %d, want 1", got)
	}
	if !th.Observe(false) {
		t.Fatal("2nd consecutive failure should reach threshold")
	}
	if th.Observe(false) {
		t.Fatal("3rd failure should not re-trigger edge")
	}
	if got := th.Failures(); got != 3 {
		t.Fatalf("Failures = %d, want 3", got)
	}

	th.Observe(true)
	if got := th.Failures(); got != 0 {
		t.Fatalf("Failures after success = %d, want 0", got)
	}
	if th.Observe(false) {
		t.Fatal("failure after reset should not reach threshold")
	}
	if !th.Observe(false) {
		t.Fatal("threshold should trigger again after reset")
	}
}

func TestThresholdClampsLimit(t *testing.T) {
	th := NewThreshold(0)
	if th.Limit() != 1 {
		t.Fatalf("Limit = %d, want 1", th.Limit())
	}
	if !th.Observe(false) {
		t.Fatal("first failure should trigger with limit 1")
	}
}
